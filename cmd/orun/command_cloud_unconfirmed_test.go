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
				{ID: "wsl_1", OrgID: "org_a", OrgSlug: "acme", ProjectSlug: "platform", RemoteURL: "github.com/acme/platform", Proof: proof},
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

func TestResolveOrCreateLink_AsksAgainForAnUnconfirmedLink(t *testing.T) {
	for _, tc := range []struct {
		name, proof, org, want string
		asks                   int
		create                 http.HandlerFunc
	}{
		{"confirmed since", "unproven", "", "github_app", 1, func(w http.ResponseWriter, _ *http.Request) {
			linkData(w, 200, map[string]interface{}{"link": cliauth.WorkspaceLink{OrgID: "org_a", OrgSlug: "acme", Proof: "github_app"}})
		}},
		{"confirmed since, workspace named", "unproven", "acme", "github_app", 1, func(w http.ResponseWriter, _ *http.Request) {
			linkData(w, 200, map[string]interface{}{"link": cliauth.WorkspaceLink{OrgID: "org_a", OrgSlug: "acme", Proof: "github_app"}})
		}},
		{"refused: the link that is there still works", "unproven", "", "unproven", 1, func(w http.ResponseWriter, _ *http.Request) {
			linkErr(w, 409, "conflict", "taken", map[string]interface{}{"reason": "repository_linked_to_another_workspace"})
		}},
		{"confirmed already", "github_app", "", "github_app", 0, nil},
		{"from before the server asked", "", "", "", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetLinkFlags(t)
			asks := 0
			srv := linkServer(t, tc.proof, func(w http.ResponseWriter, r *http.Request) {
				asks++
				tc.create(w, r)
			})
			link, err := resolveOrCreateLinkFor(context.Background(), cliauth.NewBackendClient(srv.URL, "test"), "tok", remoteForTest, tc.org, "")
			if err != nil {
				t.Fatal(err)
			}
			if link.Proof != tc.want || asks != tc.asks {
				t.Errorf("proof = %q after %d asks, want %q after %d", link.Proof, asks, tc.want, tc.asks)
			}
		})
	}
}

func TestLinkUnconfirmedNow(t *testing.T) {
	t.Setenv("ORUN_TOKEN_FILE", "")
	t.Setenv("ORUN_TOKEN", "tok")
	cached := &cliauth.RepoLink{OrgID: "org_a", Unconfirmed: true}
	if linkUnconfirmedNow(linkServer(t, "ci", nil).URL, remoteForTest, cached) {
		t.Error("the server says it is confirmed, so the cached answer must not stand")
	}
	if !linkUnconfirmedNow(linkServer(t, "unproven", nil).URL, remoteForTest, &cliauth.RepoLink{OrgID: "org_a"}) {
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
