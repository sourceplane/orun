package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sourceplane/orun/internal/cliauth"
)

// linkServer resolves the remote to one link with this proof, and answers a
// request to link it again with create.
func linkServer(t *testing.T, proof string, create http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/cli/links/resolve":
			linkData(w, 200, cliauth.ResolveLinksResponse{Links: []cliauth.WorkspaceLink{
				{ID: "wsl_1", OrgID: "org_a", OrgSlug: "acme", ProjectID: "prj_1", ProjectSlug: "platform", RemoteURL: "github.com/acme/platform", Proof: proof},
			}})
		case r.URL.Path == "/v1/organizations/org_a/cli/links" && r.Method == http.MethodPost:
			create(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestConfirmLink(t *testing.T) {
	answer := func(link cliauth.WorkspaceLink) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			linkData(w, 200, map[string]interface{}{"link": link})
		}
	}
	for _, tc := range []struct {
		name, proof, want string
		asks              int
		refused           string
		create            http.HandlerFunc
	}{
		{"confirmed since", "unproven", "github_app", 1, "", answer(cliauth.WorkspaceLink{OrgID: "org_a", ProjectID: "prj_1", Proof: "github_app"})},
		{"an answer about another project", "unproven", "unproven", 1, "", answer(cliauth.WorkspaceLink{OrgID: "org_a", ProjectID: "prj_old", Proof: "github_app"})},
		{"refused: the link that is there still works", "unproven", "unproven", 1, "another workspace", func(w http.ResponseWriter, _ *http.Request) {
			linkErr(w, 409, "conflict", "taken", map[string]interface{}{"reason": "repository_linked_to_another_workspace"})
		}},
		{"confirmed already", "github_app", "github_app", 0, "", nil},
		{"from before the server asked", "", "", 0, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asks := 0
			srv := linkServer(t, tc.proof, func(w http.ResponseWriter, r *http.Request) {
				asks++
				tc.create(w, r)
			})
			link := &cliauth.WorkspaceLink{OrgID: "org_a", ProjectID: "prj_1", ProjectSlug: "platform", Proof: tc.proof}
			got, refused := confirmLink(context.Background(), cliauth.NewBackendClient(srv.URL, "test"), "tok", remoteForTest, link)
			if got.Proof != tc.want || got.ProjectID != "prj_1" || asks != tc.asks {
				t.Errorf("got %+v after %d asks, want proof %q after %d", got, asks, tc.want, tc.asks)
			}
			if (refused != nil) != (tc.refused != "") || (refused != nil && !strings.Contains(refused.Error(), tc.refused)) {
				t.Errorf("refused = %v, want %q in it", refused, tc.refused)
			}
		})
	}
}

// Signing in or running in a fresh clone only uses the link that is there:
// asking again would also bring an archived project back.
func TestResolveOrCreateLink_LeavesAnUnconfirmedLinkAlone(t *testing.T) {
	resetLinkFlags(t)
	srv := linkServer(t, "unproven", func(http.ResponseWriter, *http.Request) { t.Error("asked again") })
	link, err := resolveOrCreateLinkFor(context.Background(), cliauth.NewBackendClient(srv.URL, "test"), "tok", remoteForTest, "", "")
	if err != nil || !link.Unconfirmed() {
		t.Fatalf("link = %+v, err = %v", link, err)
	}
}

func TestLinkUnconfirmedNow(t *testing.T) {
	t.Setenv("ORUN_TOKEN_FILE", "")
	t.Setenv("ORUN_TOKEN", "tok")
	cached := &cliauth.RepoLink{OrgID: "org_a", ProjectID: "prj_1", Unconfirmed: true}
	if linkUnconfirmedNow(linkServer(t, "ci", nil).URL, remoteForTest, cached) {
		t.Error("the server says it is confirmed, so the cached answer must not stand")
	}
	if !linkUnconfirmedNow(linkServer(t, "unproven", nil).URL, remoteForTest, &cliauth.RepoLink{OrgID: "org_a", ProjectID: "prj_1"}) {
		t.Error("the server says it is not confirmed")
	}
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	if !linkUnconfirmedNow(down.URL, remoteForTest, cached) {
		t.Error("with no answer, what the server said last stands")
	}
}

func TestTranslateLinkAPIError_NamesWhatIsInTheWay(t *testing.T) {
	for reason, want := range map[string]string{
		"repository_linked_to_another_workspace": "already linked to another workspace",
		"repository_not_available":               "isn't available to link",
		"name_linked_to_another_repository":      "another repository that was called",
		"project_has_another_repository":         "--project <slug>",
		"":                                       "orun cloud unlink",
	} {
		err := translateLinkAPIError(&cliauth.APIError{Status: 409, Details: []byte(`{"reason":"` + reason + `"}`)}, remoteForTest)
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q in it", reason, err, want)
		}
	}
}
