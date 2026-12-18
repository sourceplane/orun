package hostos

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestAlive(t *testing.T) {
	if !Alive(os.Getpid()) {
		t.Fatal("this process is running")
	}
	if Alive(0) || Alive(-1) {
		t.Fatal("0 and -1 name no process")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if Alive(cmd.Process.Pid) {
		t.Fatal("a process that has exited is not running")
	}
}

func TestRenameReplaces(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for p, s := range map[string]string{a: "new", b: "old"} {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Rename(a, b); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadFile(b); err != nil || string(got) != "new" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestSymlinkReadsThrough(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sub, "f")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Symlink("sub", filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(file, filepath.Join(dir, "filelink")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(dir, "dirlink", "f"), filepath.Join(dir, "filelink")} {
		if b, err := os.ReadFile(p); err != nil || string(b) != "x" {
			t.Fatalf("%s: %q, %v", p, b, err)
		}
	}
	info, err := os.Lstat(filepath.Join(dir, "dirlink"))
	if err != nil || !IsLink(filepath.Join(dir, "dirlink"), info.Mode()) {
		t.Fatalf("a linked directory is a link (%v, %v)", info, err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("removing the link removed what it points at")
	}
}
