package ghlite

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type call struct {
	method, path, auth string
	body               map[string]any
}

// github is a small GitHub: answers by "METHOD path?query" (or without the
// query), and a record of what was asked.
type github struct {
	t       *testing.T
	srv     *httptest.Server
	answers map[string]any
	calls   []call
	slept   int
	git     []string
	onSleep func()
}

type status struct {
	code int
	body any
}

func newGithub(t *testing.T, answers map[string]any) *github {
	g := &github{t: t, answers: answers}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := call{method: r.Method, path: r.URL.RequestURI(), auth: r.Header.Get("Authorization")}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &c.body)
		g.calls = append(g.calls, c)
		a, ok := g.answers[r.Method+" "+r.URL.RequestURI()]
		if !ok {
			a, ok = g.answers[r.Method+" "+r.URL.Path]
		}
		if !ok {
			a = status{404, map[string]any{"message": "Not Found"}}
		}
		if s, is := a.(status); is {
			w.WriteHeader(s.code)
			a = s.body
		}
		if text, is := a.(string); is {
			_, _ = io.WriteString(w, text)
			return
		}
		if f, is := a.(func(http.ResponseWriter)); is {
			f(w)
			return
		}
		_ = json.NewEncoder(w).Encode(a)
	}))
	t.Cleanup(g.srv.Close)
	t.Setenv("ORUN_GITHUB_API_URL", g.srv.URL+"/github")
	t.Setenv("ORUN_TOKEN_FILE", "")
	t.Setenv("ORUN_SESSION_TOKEN", "obp_pass")
	return g
}

func (g *github) run(stdin string, args ...string) (int, string, string) {
	g.t.Helper()
	var out, errs bytes.Buffer
	code := Run(context.Background(), args, Deps{
		Stdin: strings.NewReader(stdin), Stdout: &out, Stderr: &errs,
		Getenv: func(k string) string { return map[string]string{"ORUN_REPO_FULL_NAME": "acme/shop"}[k] },
		Token:  func(context.Context) string { return "obp_pass" },
		Git: func(_ context.Context, args ...string) (string, error) {
			switch strings.Join(args, " ") {
			case "rev-parse --abbrev-ref HEAD":
				return "orun/T-1-cart", nil
			case "log -1 --format=%s orun/T-1-cart":
				return "Add the cart", nil
			case "log -1 --format=%b orun/T-1-cart":
				return "With a total.", nil
			}
			g.git = append(g.git, strings.Join(args, " "))
			if args[0] == "config" {
				return "", fmt.Errorf("no origin")
			}
			return "", nil
		},
		Sleep: func(context.Context, time.Duration) error {
			g.slept++
			if g.onSleep != nil {
				g.onSleep()
			}
			if g.slept > 5 {
				return fmt.Errorf("slept too often")
			}
			return nil
		},
	})
	return code, out.String(), errs.String()
}

func (g *github) wrote() []call {
	var out []call
	for _, c := range g.calls {
		if c.method != "GET" {
			out = append(out, c)
		}
	}
	return out
}

const at = "/github/repos/acme/shop"

func thePull(over map[string]any) map[string]any {
	p := map[string]any{
		"number": 7, "title": "Add the cart", "body": "With a total.", "state": "open", "draft": false, "html_url": "https://github.com/acme/shop/pull/7",
		"user": map[string]any{"login": "orunbase[bot]"}, "mergeable": true, "mergeable_state": "clean", "additions": 12, "deletions": 3, "changed_files": 2,
		"head": map[string]any{"ref": "orun/T-1-cart", "sha": "abc"}, "base": map[string]any{"ref": "main", "sha": "def"},
		"labels": []any{map[string]any{"name": "feature"}}, "merged_at": nil,
	}
	for k, v := range over {
		p[k] = v
	}
	return p
}

func withPull(over map[string]any, more map[string]any) map[string]any {
	out := map[string]any{
		"GET " + at + "/pulls":   []any{thePull(nil)},
		"GET " + at + "/pulls/7": thePull(over),
		"GET " + at:              map[string]any{"default_branch": "main", "full_name": "acme/shop", "private": true},
	}
	for k, v := range more {
		out[k] = v
	}
	return out
}

func checkRuns(pairs ...string) map[string]any {
	list := []any{}
	for i := 0; i < len(pairs); i += 2 {
		status, conclusion := "completed", any(pairs[i+1])
		if pairs[i+1] == "" {
			status, conclusion = "in_progress", nil
		}
		list = append(list, map[string]any{"name": pairs[i], "status": status, "conclusion": conclusion, "details_url": "https://github.com/x"})
	}
	return map[string]any{"total_count": len(list), "check_runs": list}
}

func TestPrView(t *testing.T) {
	g := newGithub(t, withPull(nil, nil))
	code, out, errs := g.run("", "pr", "view", "--json", "number,state,mergeable,mergeStateStatus,headRefName,url,labels,mergeCommit")
	if code != 0 {
		t.Fatal(errs)
	}
	want := `{"headRefName":"orun/T-1-cart","labels":[{"color":"","description":"","name":"feature"}],"mergeCommit":null,"mergeStateStatus":"CLEAN","mergeable":"MERGEABLE","number":7,"state":"OPEN","url":"https://github.com/acme/shop/pull/7"}`
	if strings.TrimSpace(out) != want {
		t.Fatalf("got %s", out)
	}
	if !strings.Contains(g.calls[0].path, "head=acme%3Aorun%2FT-1-cart") || g.calls[0].auth != "Bearer obp_pass" {
		t.Fatalf("asked %+v", g.calls[0])
	}

	code, _, errs = g.run("", "pr", "view", "7", "--json", "nope")
	if code != 1 || !strings.Contains(errs, `unknown JSON field: "nope"`) || !strings.Contains(errs, "statusCheckRollup") {
		t.Fatalf("%d %s", code, errs)
	}
	if code, out, _ = g.run("", "pr", "view", "https://github.com/acme/shop/pull/7"); code != 0 || !strings.Contains(out, "state:\tOPEN") {
		t.Fatalf("%d %s", code, out)
	}
}

func TestPrViewJq(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("no jq here")
	}
	g := newGithub(t, withPull(nil, nil))
	if code, out, errs := g.run("", "pr", "view", "7", "--json", "url", "--jq", ".url"); code != 0 || strings.TrimSpace(out) != "https://github.com/acme/shop/pull/7" {
		t.Fatalf("%d %q %s", code, out, errs)
	}
	// null is an empty line and an object is one line, so `[ -n "$(…)" ]` and
	// `while read` work.
	for expr, want := range map[string]string{".mergedAt": "", ".author": `{"login":"orunbase[bot]"}`, ".labels[].name": "feature", ".isDraft": "false", ".title # a remark": "Add the cart"} {
		if code, out, errs := g.run("", "pr", "view", "7", "--json", "mergedAt,author,labels,isDraft,title", "--jq", expr); code != 0 || strings.TrimSpace(out) != want || strings.Count(out, "\n") != 1 {
			t.Fatalf("%s: %d %q %s", expr, code, out, errs)
		}
	}
	// An expression is never an option of jq's.
	if code, out, _ := g.run("", "pr", "view", "7", "--json", "url", "--jq=--version"); code == 0 {
		t.Fatalf("ran as an option: %q", out)
	}
}

func TestPrViewAnotherRepository(t *testing.T) {
	g := newGithub(t, map[string]any{"GET /github/repos/acme/docs/pulls/3": thePull(map[string]any{"number": 3})})
	for _, args := range [][]string{{"pr", "view", "https://github.com/acme/docs/pull/3"}, {"pr", "view", "3", "-R", "acme/docs"}, {"-R", "github.com/acme/docs", "pr", "view", "#3"}} {
		if code, _, errs := g.run("", args...); code != 0 {
			t.Fatalf("%v: %s", args, errs)
		}
	}
	if code, _, errs := g.run("", "pr", "view", "3", "-R", "acme/docs/../../orgs"); code != 1 || !strings.Contains(errs, "OWNER/REPO") {
		t.Fatalf("%d %s", code, errs)
	}
}

func TestPrCreate(t *testing.T) {
	g := newGithub(t, withPull(nil, map[string]any{"POST " + at + "/pulls": status{201, thePull(nil)}, "POST " + at + "/issues/7/labels": []any{}}))
	code, out, errs := g.run("the body\n", "pr", "create", "--title", "T", "--body-file", "-", "--label", "a,b")
	if code != 0 || out != "https://github.com/acme/shop/pull/7\n" {
		t.Fatalf("%d %q %s", code, out, errs)
	}
	w := g.wrote()
	if b := w[0].body; b["title"] != "T" || b["body"] != "the body\n" || b["head"] != "orun/T-1-cart" || b["base"] != "main" || b["draft"] != false {
		t.Fatalf("sent %v", b)
	}
	if len(w) != 2 || len(w[1].body["labels"].([]any)) != 2 {
		t.Fatalf("labels: %+v", w)
	}

	g.calls = nil
	if code, _, errs = g.run("", "pr", "create", "--fill", "--base", "dev"); code != 0 {
		t.Fatal(errs)
	}
	if b := g.wrote()[0].body; b["title"] != "Add the cart" || b["body"] != "With a total." || b["base"] != "dev" {
		t.Fatalf("sent %v", b)
	}
	if code, _, errs = g.run("", "pr", "create"); code != 1 || !strings.Contains(errs, "--title") {
		t.Fatalf("%d %s", code, errs)
	}

	g.answers["POST "+at+"/pulls"] = status{422, map[string]any{"message": "Validation Failed", "errors": []any{map[string]any{"message": "No commits between main and orun/T-1-cart"}}}}
	if code, _, errs = g.run("", "pr", "create", "-t", "T", "-b", ""); code != 1 || !strings.Contains(errs, "No commits between") || !strings.Contains(errs, "pushed") {
		t.Fatalf("%d %s", code, errs)
	}
}

func TestPrChecks(t *testing.T) {
	path := "GET " + at + "/commits/abc/check-runs"
	for _, tc := range []struct {
		name   string
		checks map[string]any
		code   int
		says   string
	}{
		{"passed", checkRuns("build", "success", "docs", "skipped"), 0, "build\tpass"},
		{"failed", checkRuns("build", "success", "test", "failure"), 1, "test\tfail"},
		{"running", checkRuns("build", "success", "test", ""), 8, "test\tpending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGithub(t, withPull(nil, map[string]any{path: tc.checks}))
			if code, out, errs := g.run("", "pr", "checks"); code != tc.code || !strings.Contains(out, tc.says) {
				t.Fatalf("%d %s %s", code, out, errs)
			}
		})
	}

	g := newGithub(t, withPull(nil, map[string]any{path: checkRuns()}))
	if code, _, errs := g.run("", "pr", "checks"); code != 1 || !strings.Contains(errs, "no checks reported on the") {
		t.Fatalf("%d %s", code, errs)
	}

	// An older kind of status counts too.
	g = newGithub(t, withPull(nil, map[string]any{path: checkRuns("build", "success"), "GET " + at + "/commits/abc/status": map[string]any{"statuses": []any{map[string]any{"context": "deploy", "state": "failure"}}}}))
	if code, out, _ := g.run("", "pr", "checks", "--json", "name,bucket"); code != 0 || !strings.Contains(out, `{"bucket":"fail","name":"deploy"}`) {
		t.Fatalf("%d %s", code, out)
	}

	// A cancelled run that a newer one replaced is not shown, and neither is a
	// failure that was run again. Another workflow's job of the same name is.
	run := func(suite int, conclusion, started string) any {
		return map[string]any{"name": "build", "status": "completed", "conclusion": conclusion, "started_at": started, "check_suite": map[string]any{"id": suite}}
	}
	workflows := func(names ...string) any {
		list := []any{}
		for i, n := range names {
			list = append(list, map[string]any{"name": n, "event": "push", "check_suite_id": i + 1})
		}
		return map[string]any{"workflow_runs": list}
	}
	for _, tc := range []struct {
		name string
		runs any
		of   any
		code int
		rows int
	}{
		{"cancelled for a newer one", []any{run(1, "cancelled", "2026-01-01"), run(2, "success", "2026-01-02")}, workflows("CI", "CI"), 0, 1},
		{"failed, then run again", []any{run(1, "failure", "2026-01-01"), run(2, "success", "2026-01-02")}, workflows("CI", "CI"), 0, 1},
		{"two workflows", []any{run(1, "failure", "2026-01-01"), run(2, "success", "2026-01-02")}, workflows("CI", "Release"), 1, 2},
		{"workflows not readable", []any{run(1, "failure", "2026-01-01"), run(2, "success", "2026-01-02")}, status{403, nil}, 1, 2},
	} {
		g = newGithub(t, withPull(nil, map[string]any{path: map[string]any{"check_runs": tc.runs}, "GET " + at + "/actions/runs": tc.of}))
		if code, out, errs := g.run("", "pr", "checks"); code != tc.code || strings.Count(out, "\n") != tc.rows {
			t.Fatalf("%s: %d %q %s", tc.name, code, out, errs)
		}
	}
	// Checks a token may not read: the runs behind them are asked instead.
	g = newGithub(t, withPull(nil, map[string]any{path: status{403, map[string]any{"message": "Resource not accessible by integration"}}, "GET " + at + "/actions/runs": map[string]any{"workflow_runs": []any{map[string]any{"name": "CI", "status": "completed", "conclusion": "failure"}}}}))
	if code, out, errs := g.run("", "pr", "checks"); code != 1 || !strings.Contains(out, "CI\tfail") {
		t.Fatalf("%d %q %s", code, out, errs)
	}

	g = newGithub(t, withPull(nil, map[string]any{path: checkRuns("test", "")}))
	g.onSleep = func() { g.answers[path] = checkRuns("test", "success") }
	if code, out, errs := g.run("", "pr", "checks", "--watch"); code != 0 || g.slept != 1 || !strings.Contains(out, "test\tpass") {
		t.Fatalf("%d %d %s %s", code, g.slept, out, errs)
	}
}

func TestPrMerge(t *testing.T) {
	g := newGithub(t, withPull(nil, map[string]any{
		"PUT " + at + "/pulls/7/merge":                   map[string]any{"merged": true},
		"DELETE " + at + "/git/refs/heads/orun/T-1-cart": status{204, ""},
	}))
	code, _, errs := g.run("", "pr", "merge", "--squash", "--delete-branch")
	if code != 0 {
		t.Fatal(errs)
	}
	w := g.wrote()
	if len(w) != 2 || w[0].body["merge_method"] != "squash" || w[1].method != "DELETE" {
		t.Fatalf("%+v", w)
	}
	if got := strings.Join(g.git, "\n"); !strings.Contains(got, "checkout --quiet main\npull --quiet --ff-only origin main\nbranch --quiet -D -- orun/T-1-cart") {
		t.Fatalf("git was asked:\n%s", got)
	}

	for want, args := range map[string][]string{
		"required when not running": {"pr", "merge", "7"},
		"only one of":               {"pr", "merge", "7", "--squash", "--rebase"},
		"--watch":                   {"pr", "merge", "7", "--squash", "--auto"},
		"--admin":                   {"pr", "merge", "7", "--squash", "--admin"},
	} {
		g.calls = nil
		if code, _, errs := g.run("", args...); code != 1 || !strings.Contains(errs, want) || len(g.wrote()) != 0 {
			t.Fatalf("%v: %d %s", args, code, errs)
		}
	}

	// The gateway's refusal reaches the agent in its own words, and the branch
	// stays.
	g.calls = nil
	g.answers["PUT "+at+"/pulls/7/merge"] = status{403, map[string]any{"message": "Orunbase: the pull request's checks are still running"}}
	if code, _, errs := g.run("", "pr", "merge", "-sd"); code != 1 || !strings.Contains(errs, "checks are still running (HTTP 403)") || len(g.wrote()) != 1 {
		t.Fatalf("%d %s %+v", code, errs, g.wrote())
	}

	// Merged already: only its branch is left, and gone already is fine.
	g = newGithub(t, withPull(map[string]any{"state": "closed", "merged_at": "2026-12-25T00:00:00Z"}, map[string]any{"DELETE " + at + "/git/refs/heads/orun/T-1-cart": status{422, map[string]any{"message": "Reference does not exist"}}}))
	if code, _, errs := g.run("", "pr", "merge", "7", "-s", "-d"); code != 0 || len(g.wrote()) != 1 {
		t.Fatalf("%d %s", code, errs)
	}
}

func TestPrListEditCommentDiff(t *testing.T) {
	merged := thePull(map[string]any{"number": 6, "state": "closed", "merged_at": "2026-12-25T00:00:00Z"})
	closed := thePull(map[string]any{"number": 5, "state": "closed"})
	file := filepath.Join(t.TempDir(), "body.md")
	if err := os.WriteFile(file, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := newGithub(t, withPull(nil, map[string]any{
		"GET " + at + "/pulls?per_page=100&state=closed": []any{merged, closed},
		"PATCH " + at + "/pulls/7":                       thePull(nil),
		"POST " + at + "/issues/7/comments":              map[string]any{"html_url": "https://github.com/acme/shop/pull/7#c1"},
	}))
	g.answers["GET "+at+"/pulls?state=closed&per_page=100"] = []any{merged, closed}
	if code, out, errs := g.run("", "pr", "list", "--state", "merged", "--json", "number,state"); code != 0 || strings.TrimSpace(out) != `[{"number":6,"state":"MERGED"}]` {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	if code, _, errs := g.run("", "pr", "edit", "7", "--body-file", file); code != 0 || g.wrote()[0].body["body"] != "new" || len(g.wrote()[0].body) != 1 {
		t.Fatalf("%d %s", code, errs)
	}
	if code, out, errs := g.run("", "pr", "comment", "7", "-b", "hi"); code != 0 || !strings.Contains(out, "#c1") {
		t.Fatalf("%d %s", code, errs)
	}
	if code, _, _ := g.run("", "pr", "comment", "7"); code != 1 {
		t.Fatal("an empty comment went out")
	}
	g.answers["GET "+at+"/pulls/7"] = func(w http.ResponseWriter) { _ = json.NewEncoder(w).Encode(thePull(nil)) }
	if code, out, _ := g.run("", "pr", "diff", "7"); code != 0 || out == "" {
		t.Fatalf("%d", code)
	}
	if code, _, errs := g.run("", "pr", "ready", "7", "--undo"); code != 1 || !strings.Contains(errs, "GraphQL") {
		t.Fatalf("%d %s", code, errs)
	}
}

func TestRuns(t *testing.T) {
	run := map[string]any{"id": 5000000001, "name": "CI", "display_title": "Add the cart", "status": "completed", "conclusion": "failure", "head_branch": "orun/T-1-cart", "event": "push"}
	g := newGithub(t, map[string]any{
		"GET " + at + "/actions/runs":                               map[string]any{"workflow_runs": []any{run}},
		"GET " + at + "/actions/workflows":                          map[string]any{"workflows": []any{map[string]any{"id": 9, "name": "CI"}}},
		"GET " + at + "/actions/workflows/9/runs":                   map[string]any{"workflow_runs": []any{run}},
		"GET " + at + "/actions/runs/5000000001":                    run,
		"GET " + at + "/actions/runs/5000000001/jobs":               map[string]any{"jobs": []any{map[string]any{"id": 1, "name": "lint", "conclusion": "success"}, map[string]any{"id": 2, "name": "test", "conclusion": "failure"}}},
		"GET " + at + "/actions/jobs/2":                             map[string]any{"id": 2, "name": "test"},
		"GET " + at + "/actions/jobs/2/logs":                        "one\r\ntwo\n",
		"POST " + at + "/actions/runs/5000000001/rerun-failed-jobs": status{201, map[string]any{}},
	})
	if code, out, errs := g.run("", "run", "list", "-w", "ci", "--json", "databaseId,conclusion"); code != 0 || strings.TrimSpace(out) != `[{"conclusion":"failure","databaseId":5000000001}]` {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	for _, args := range [][]string{{"run", "view", "5000000001", "--log-failed"}, {"run", "view", "--job", "2", "--log"}} {
		if code, out, errs := g.run("", args...); code != 0 || out != "test\tone\ntest\ttwo\n" {
			t.Fatalf("%v: %d %q %s", args, code, out, errs)
		}
	}
	if code, _, _ := g.run("", "run", "watch", "5000000001", "--exit-status"); code != 1 {
		t.Fatalf("%d", code)
	}
	if code, _, errs := g.run("", "run", "rerun", "--failed", "5000000001"); code != 0 || len(g.wrote()) != 1 {
		t.Fatalf("%d %s", code, errs)
	}
	if code, _, errs := g.run("", "run", "view", "../../user"); code != 1 || !strings.Contains(errs, "a number") {
		t.Fatalf("%d %s", code, errs)
	}
}

func TestApi(t *testing.T) {
	g := newGithub(t, map[string]any{
		"GET " + at + "/branches/main":    map[string]any{"name": "main"},
		"POST " + at + "/issues/7/labels": []any{},
	})
	g.answers["GET "+at+"/tags"] = func(w http.ResponseWriter) {
		w.Header().Set("Link", fmt.Sprintf(`<%s%s/tags?page=2>; rel="next"`, g.srv.URL, at))
		_, _ = io.WriteString(w, `[{"name":"v1"}]`)
	}
	g.answers["GET "+at+"/tags?page=2"] = []any{map[string]any{"name": "v2"}}
	if code, out, errs := g.run("", "api", "repos/{owner}/{repo}/branches/main"); code != 0 || !strings.Contains(out, `"main"`) {
		t.Fatalf("%d %s", code, errs)
	}
	if code, out, _ := g.run("", "api", "/repos/acme/shop/tags", "--paginate"); code != 0 || strings.TrimSpace(out) != `[{"name":"v1"},{"name":"v2"}]` {
		t.Fatalf("%d %s", code, out)
	}
	if code, _, errs := g.run("", "api", "repos/acme/shop/issues/7/labels", "-f", "labels[]=a", "-F", "n=3", "-F", "o[on]=true"); code != 0 {
		t.Fatal(errs)
	}
	sent, _ := json.Marshal(g.wrote()[0].body)
	if string(sent) != `{"labels":["a"],"n":3,"o":{"on":true}}` {
		t.Fatalf("sent %s", sent)
	}
	if code, out, errs := g.run("", "api", "https://api.github.com/repos/acme/shop/branches/main"); code != 0 || !strings.Contains(out, `"main"`) {
		t.Fatalf("%d %s", code, errs)
	}
	before := len(g.calls)
	for want, args := range map[string][]string{
		"GraphQL":       {"api", "graphql", "-f", "query={viewer{login}}"},
		"isn't under":   {"api", "https://evil.example/steal"},
		"Authorization": {"api", "user", "-H", "authorization: Bearer x"},
	} {
		if code, _, errs := g.run("", args...); code != 1 || !strings.Contains(errs, want) {
			t.Fatalf("%v: %d %s", args, code, errs)
		}
	}
	if len(g.calls) != before {
		t.Fatalf("something was sent: %+v", g.calls[before:])
	}
	if code, out, errs := g.run("", "api", "repos/acme/none"); code != 1 || !strings.Contains(out, "Not Found") || !strings.Contains(errs, "HTTP 404") {
		t.Fatalf("%d %s %s", code, out, errs)
	}
}

func TestOthers(t *testing.T) {
	g := newGithub(t, withPull(nil, nil))
	if code, out, _ := g.run("", "repo", "view", "--json", "nameWithOwner,defaultBranchRef"); code != 0 || strings.TrimSpace(out) != `{"defaultBranchRef":{"name":"main"},"nameWithOwner":"acme/shop"}` {
		t.Fatalf("%s", out)
	}
	if code, out, _ := g.run("", "auth", "status"); code != 0 || !strings.Contains(out, "holds no token") {
		t.Fatalf("%s", out)
	}
	for _, args := range [][]string{{"auth", "token"}, {"secret", "list"}, {"workflow", "run", "x.yml"}, {"issue", "list", "--json", "x"}, {"nope"}, {"pr", "frobnicate", "7", "--now"}, {"run", "download", "9"}, {"repo", "list"}, {"repo", "sync"}, {"auth", "git-credential", "get"}} {
		if code, out, errs := g.run("", args...); code != 1 || out != "" || errs == "" {
			t.Fatalf("%v: %d %q %q", args, code, out, errs)
		}
	}
}

func TestPrCheckout(t *testing.T) {
	here := map[string]any{"full_name": "acme/shop"}
	head := map[string]any{"ref": "orun/T-1-cart", "sha": "abc", "repo": here}
	g := newGithub(t, withPull(map[string]any{"head": head, "base": map[string]any{"ref": "main", "repo": here}}, nil))
	if code, _, errs := g.run("", "pr", "checkout", "7"); code != 0 || !strings.Contains(strings.Join(g.git, "\n"), "checkout --quiet orun/T-1-cart") {
		t.Fatalf("%d %s %v", code, errs, g.git)
	}
	head["repo"] = map[string]any{"full_name": "someone/shop"}
	g.git = nil
	if code, _, errs := g.run("", "pr", "checkout", "7"); code != 1 || !strings.Contains(errs, "another repository") || strings.Contains(strings.Join(g.git, "\n"), "checkout") {
		t.Fatalf("%d %s %v", code, errs, g.git)
	}
}
