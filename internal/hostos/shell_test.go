package hostos

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func search(t *testing.T, name string, path []string, env map[string]string, files ...string) (string, error) {
	t.Helper()
	have := map[string]bool{}
	for _, f := range files {
		have[filepath.FromSlash(f)] = true
	}
	for i := range path {
		path[i] = filepath.FromSlash(path[i])
	}
	return findWindowsShell(name, strings.Join(path, string(os.PathListSeparator)),
		func(k string) string { return filepath.FromSlash(env[k]) },
		func(p string) bool { return have[p] })
}

func TestFindWindowsShell(t *testing.T) {
	env := map[string]string{"SystemRoot": "/Windows", "ProgramFiles": "/Program Files", "LOCALAPPDATA": "/u/AppData/Local"}
	for _, tc := range []struct {
		what, shell string
		path        []string
		files       []string
		want        string
	}{
		{"on PATH", "sh", []string{"/msys/usr/bin"}, []string{"/msys/usr/bin/sh.exe", "/Program Files/Git/bin/sh.exe"}, "/msys/usr/bin/sh.exe"},
		{"the WSL launcher is never used", "bash", []string{"/windows/System32", "/u/AppData/Local/Microsoft/WindowsApps"},
			[]string{"/windows/System32/bash.exe", "/u/AppData/Local/Microsoft/WindowsApps/bash.exe", "/Program Files/Git/bin/bash.exe"}, "/Program Files/Git/bin/bash.exe"},
		{"beside the git on PATH", "sh", []string{"/d/Git/cmd"}, []string{"/d/Git/cmd/git.exe", "/d/Git/bin/sh.exe"}, "/d/Git/bin/sh.exe"},
		{"beside a mingw git", "sh", []string{"/d/Git/mingw64/bin"}, []string{"/d/Git/mingw64/bin/git.exe", "/d/Git/bin/sh.exe"}, "/d/Git/bin/sh.exe"},
		{"a per-user install", "bash", nil, []string{"/u/AppData/Local/Programs/Git/bin/bash.exe"}, "/u/AppData/Local/Programs/Git/bin/bash.exe"},
		{"MinGit has only usr/bin", "sh", nil, []string{"/Program Files/Git/usr/bin/sh.exe"}, "/Program Files/Git/usr/bin/sh.exe"},
	} {
		got, err := search(t, tc.shell, tc.path, env, tc.files...)
		if err != nil || got != filepath.FromSlash(tc.want) {
			t.Errorf("%s: got %q, %v; want %q", tc.what, got, err, tc.want)
		}
	}
}

func TestFindWindowsShell_NoneSaysWhatToInstall(t *testing.T) {
	_, err := search(t, "sh", []string{"/Windows/System32"}, map[string]string{"SystemRoot": "/Windows"}, "/Windows/System32/sh.exe")
	if !errors.Is(err, ErrNoShell) || !strings.Contains(err.Error(), "Git for Windows") {
		t.Fatalf("got %v", err)
	}
}

func TestResolveArgv(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return filepath.ToSlash(p)
	}
	bashScript := write("hook", "#!/usr/bin/env bash\necho hi\n")
	crlf := write("crlf", "#!/bin/sh\r\necho hi\r\n")
	node := write("tool.mjs", "#!/usr/bin/env node\n")
	plain := write("plain.sh", "echo hi\n")
	write("tool.exe", "MZ\x90")
	shell := func(name string) (string, error) { return "GIT/" + name, nil }

	for _, tc := range []struct{ in, want []string }{
		{[]string{"sh", "-c", "a b"}, []string{"GIT/sh", "-c", "a b"}},
		{[]string{"/bin/bash", "-lc", "x"}, []string{"GIT/bash", "-lc", "x"}},
		{[]string{"./hook", "one"}, []string{"GIT/bash", bashScript, "one"}},
		{[]string{"./crlf"}, []string{"GIT/sh", crlf}},
		{[]string{"./tool.mjs", "-v"}, []string{"node", node, "-v"}},
		{[]string{"./plain.sh"}, []string{"GIT/sh", plain}},
		{[]string{"./tool.exe"}, []string{"./tool.exe"}},
		{[]string{"./missing.sh"}, []string{"./missing.sh"}},
		{[]string{"pnpm", "install"}, []string{"pnpm", "install"}},
	} {
		got, err := resolveArgv(tc.in, dir, shell)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%v: got %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}

	none := func(string) (string, error) { return "", ErrNoShell }
	for _, argv := range [][]string{{"sh", "-c", "x"}, {"./hook"}, {"./plain.sh"}} {
		if _, err := resolveArgv(argv, dir, none); !errors.Is(err, ErrNoShell) {
			t.Errorf("%v without a shell: got %v", argv, err)
		}
	}
}
