package hostos

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// ErrNoShell is a Windows machine without a POSIX shell.
var ErrNoShell = errors.New("this needs a POSIX shell, and no Git Bash was found: install Git for Windows (winget install --id Git.Git -e, or https://git-scm.com/download/win), open a new terminal and run the command again")

// POSIXShell finds the shell name ("sh" or "bash") on the search path
// pathList. On Windows it also looks where Git for Windows keeps Git Bash,
// which its installer leaves off PATH, and skips the bash.exe in System32:
// that one starts WSL, where the files and tools are not this machine's.
func POSIXShell(name, pathList string) (string, error) {
	if runtime.GOOS != "windows" {
		return exec.LookPath(name)
	}
	return findWindowsShell(name, pathList, os.Getenv, isFile)
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// findWindowsShell is POSIXShell's Windows search, apart from the machine so
// it is tested everywhere.
func findWindowsShell(name, pathList string, getenv func(string) string, exists func(string) bool) (string, error) {
	exe := name + ".exe"
	dirs := filepath.SplitList(pathList)
	for _, dir := range dirs {
		if dir == "" || isWSLLauncherDir(dir, getenv("SystemRoot")) {
			continue
		}
		if p := filepath.Join(dir, exe); exists(p) {
			return p, nil
		}
	}

	var roots []string
	for _, dir := range dirs {
		if dir == "" || !exists(filepath.Join(dir, "git.exe")) {
			continue
		}
		// git.exe is in <root>\cmd, <root>\bin or <root>\mingw64\bin.
		roots = append(roots, filepath.Dir(dir), filepath.Dir(filepath.Dir(dir)))
	}
	for _, at := range []struct {
		env  string
		rest []string
	}{
		{"ProgramW6432", []string{"Git"}},
		{"ProgramFiles", []string{"Git"}},
		{"ProgramFiles(x86)", []string{"Git"}},
		{"LOCALAPPDATA", []string{"Programs", "Git"}},
		{"USERPROFILE", []string{"scoop", "apps", "git", "current"}},
	} {
		if base := getenv(at.env); base != "" {
			roots = append(roots, filepath.Join(append([]string{base}, at.rest...)...))
		}
	}
	for _, root := range roots {
		// bin\ holds the wrapper that puts Git's own tools (sed, grep, …) on
		// the shell's PATH; usr\bin\ holds the bare shell.
		for _, sub := range []string{"bin", filepath.Join("usr", "bin")} {
			if p := filepath.Join(root, sub, exe); exists(p) {
				return p, nil
			}
		}
	}
	return "", ErrNoShell
}

// isWSLLauncherDir reports whether a bash.exe in dir is the WSL launcher.
func isWSLLauncherDir(dir, systemRoot string) bool {
	d := strings.ToLower(filepath.ToSlash(filepath.Clean(dir)))
	if strings.HasSuffix(d, "/microsoft/windowsapps") {
		return true
	}
	if systemRoot == "" {
		return false
	}
	root := strings.ToLower(filepath.ToSlash(filepath.Clean(systemRoot)))
	return d == root || strings.HasPrefix(d, root+"/")
}

// shellName is the POSIX shell argv0 asks for, by name or by its Unix path,
// or "".
func shellName(argv0 string) string {
	switch argv0 {
	case "sh", "/bin/sh", "/usr/bin/sh":
		return "sh"
	case "bash", "/bin/bash", "/usr/bin/bash", "/usr/local/bin/bash":
		return "bash"
	}
	return ""
}

// resolveArgv is ResolveArgv's Windows behaviour, apart from the machine so
// it is tested everywhere.
func resolveArgv(argv []string, dir string, shell func(string) (string, error)) ([]string, error) {
	if len(argv) == 0 {
		return argv, nil
	}
	if name := shellName(argv[0]); name != "" {
		path, err := shell(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", argv[0], err)
		}
		return append([]string{path}, argv[1:]...), nil
	}
	// A script is named by path; a bare name is found on PATH as usual.
	if !strings.ContainsAny(argv[0], `/\`) {
		return argv, nil
	}
	script := argv[0]
	if !filepath.IsAbs(script) {
		script = filepath.Join(dir, script)
	}
	interp := shebang(script)
	if len(interp) == 0 {
		if !strings.EqualFold(filepath.Ext(script), ".sh") || !isFile(script) {
			return argv, nil
		}
		interp = []string{"sh"}
	}
	if name := shellName(interp[0]); name != "" {
		path, err := shell(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", argv[0], err)
		}
		interp[0] = path
	} else if i := strings.LastIndex(interp[0], "/"); i >= 0 {
		interp[0] = interp[0][i+1:] // /usr/bin/python3 is python3 on PATH here
	}
	// Forward slashes: a POSIX shell reads a backslash as an escape.
	out := append(interp, filepath.ToSlash(script))
	return append(out, argv[1:]...), nil
}

// shebang is the interpreter line of the script at path, split, with a
// leading env dropped; nil when the file has none.
func shebang(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	line, err := bufio.NewReader(io.LimitReader(f, 256)).ReadString('\n')
	if err != nil && err != io.EOF {
		return nil
	}
	rest, ok := strings.CutPrefix(line, "#!")
	if !ok {
		return nil
	}
	fields := strings.Fields(rest)
	if len(fields) > 0 && (fields[0] == "/usr/bin/env" || fields[0] == "/bin/env") {
		fields = fields[1:]
		if len(fields) > 0 && fields[0] == "-S" {
			fields = fields[1:]
		}
	}
	return fields
}
