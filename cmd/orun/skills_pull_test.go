package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `skills pull --client` writes the registry into the client's own directory
// under the user's home, bundle files included, on every OS.
func TestSkillsPullWritesIntoTheClientsDirectory(t *testing.T) {
	rev := "sha256:" + strings.Repeat("ab", 32)
	skill := map[string]any{"name": "orunbase", "rev": rev, "description": "start here"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/organizations/org_x/skills":
			envelope(t, w, 200, map[string]any{"skills": []any{skill}})
		default:
			envelope(t, w, 200, map[string]any{"name": "orunbase", "rev": rev, "description": "start here",
				"body": "# Orunbase\n", "files": []map[string]any{{"path": "references/cli.md", "body": "cli\n"}}})
		}
	}))
	defer srv.Close()

	for client, dir := range map[string]string{
		"claude-code": ".claude/skills", "codex": ".codex/skills", "cursor": ".cursor/skills", "vscode": ".copilot/skills",
	} {
		writeTestDoc(t) // a checkout to run in
		out, err := runTaskCmd(t, newSkillsPullCommand(), srv.URL, "--client", client)
		if err != nil {
			t.Fatalf("%s: %v\n%s", client, err, out)
		}
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(home, filepath.FromSlash(dir), "orunbase")
		md, err := os.ReadFile(filepath.Join(root, "SKILL.md"))
		if err != nil || !strings.Contains(string(md), "orun-rev: "+rev) {
			t.Errorf("%s: SKILL.md = %q, %v", client, md, err)
		}
		if b, err := os.ReadFile(filepath.Join(root, "references", "cli.md")); err != nil || string(b) != "cli\n" {
			t.Errorf("%s: references/cli.md = %q, %v", client, b, err)
		}
	}
}
