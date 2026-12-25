package affected

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sourceplane/orun/internal/git"
)

// TestGitChangeSource_Untracked exercises ChangedPaths against a real git repo
// using only untracked files — no commit, so it is hermetic against the
// environment's commit-signing setup.
func TestGitChangeSource_Untracked(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil {
		t.Skipf("git init unavailable: %v (%s)", err, out)
	}
	mustWrite(t, dir, "intent.yaml", "components: []\n")
	mustWrite(t, dir, "apps/api/main.go", "package main\n")

	t.Chdir(dir) // git helpers run in CWD

	src := GitChangeSource{Options: git.ChangeOptions{Untracked: true}, IntentPath: "intent.yaml"}
	files, ic, err := src.ChangedPaths(context.Background())
	if err != nil {
		t.Fatalf("ChangedPaths: %v", err)
	}
	if !containsPath(files, "intent.yaml") || !containsPath(files, "apps/api/main.go") {
		t.Fatalf("untracked files not reported: %v", files)
	}
	if !ic.Changed {
		t.Fatalf("intent change not detected")
	}
	// No commits exist, so base/head reads fail → bytes nil (the undiffable path).
	if ic.Base != nil || ic.Head != nil {
		t.Errorf("expected nil base/head bytes with no commits, got %v / %v", ic.Base, ic.Head)
	}
}

func mustWrite(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func containsPath(files []string, want string) bool {
	for _, f := range files {
		if normPath(f) == want {
			return true
		}
	}
	return false
}

// change.inputs globs are relative to the repository's root. With the intent in
// a subfolder, a root lockfile is outside the folder git is asked about, so a
// change to it alone selected nothing and the component's deploy was skipped.
func TestGitChangeSource_InputsOutsideTheIntentsFolder(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init").CombinedOutput(); err != nil {
		t.Skipf("git init unavailable: %v (%s)", err, out)
	}
	mustWrite(t, root, "pnpm-lock.yaml", "lockfileVersion: 9\n")
	mustWrite(t, root, "platform/README.md", "not an input\n")
	dir := filepath.Join(root, "platform")

	for _, cwd := range []string{root, dir} {
		t.Chdir(cwd)
		src := GitChangeSource{Options: git.ChangeOptions{Untracked: true, Dir: dir}, IntentPath: "intent.yaml"}
		files, _, err := src.ChangedPaths(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if containsPath(files, "pnpm-lock.yaml") {
			t.Fatalf("from %s: ownership paths must stay inside the intent's folder: %v", cwd, files)
		}
		r := detect(t, inputsCatalog(), IntentImpactWatch, src)
		if !slices.Contains(r.DirectlyChanged, "ns/repo/web") {
			t.Errorf("from %s: a root lockfile declared in change.inputs selected %v", cwd, r.DirectlyChanged)
		}
		if slices.Contains(r.DirectlyChanged, "ns/repo/api") {
			t.Errorf("from %s: a component that doesn't name the lockfile was selected", cwd)
		}
	}

	// Named files are taken as given: nothing is read from git.
	named, err := GitChangeSource{Options: git.ChangeOptions{Files: []string{"apps/api/main.go"}, Dir: dir}}.RepositoryPaths(context.Background())
	if err != nil || len(named) != 0 {
		t.Errorf("--files: RepositoryPaths = %v, %v; want none", named, err)
	}
}
