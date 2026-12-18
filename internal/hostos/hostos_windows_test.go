package hostos

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestRenameWaitsForAReader(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte(filepath.Base(p)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reader, err := os.Open(b)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		reader.Close()
	}()
	if err := Rename(a, b); err != nil {
		t.Fatalf("the reader closed the file in time: %v", err)
	}
	if got, _ := os.ReadFile(b); string(got) != "a" {
		t.Fatalf("got %q", got)
	}
}

func TestJunctionReadsThroughAndIsALink(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "a target"), filepath.Join(dir, "a link")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := junction(target, link); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(link, "f")); err != nil || string(got) != "x" {
		t.Fatalf("got %q, %v", got, err)
	}
	info, err := os.Lstat(link)
	if err != nil || !IsLink(link, info.Mode()) {
		t.Fatalf("a junction is a link (%v, %v)", info, err)
	}
	if err := os.RemoveAll(link); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "f")); err != nil {
		t.Fatal("removing the junction removed what it points at")
	}
}

func TestKillTreeEndsTheChildren(t *testing.T) {
	// cmd waits on ping: ending cmd alone would leave ping running.
	cmd := exec.Command(system32("cmd.exe"), "/C", "ping -n 60 127.0.0.1 >NUL")
	Detach(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if !Alive(pid) {
		t.Fatal("the process was started")
	}
	time.Sleep(300 * time.Millisecond)
	if err := KillTree(pid); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if Alive(pid) {
		t.Fatal("the process is still running")
	}
}

func TestPathIsOneVariable(t *testing.T) {
	if NormalizeEnvName("Path") != "PATH" || NormalizeEnvName("Pathext") != "Pathext" {
		t.Fatal("only the search path is respelled")
	}
	if !HostOnlyEnv("Path") || HostOnlyEnv("MY_VAR") {
		t.Fatal("a container must not see this machine's PATH, and must see the job's variables")
	}
}
