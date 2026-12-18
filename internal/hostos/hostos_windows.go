//go:build windows

package hostos

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// contendedFor is how long a file operation is retried while another process
// (a concurrent orun, a virus scanner) has the file open.
const contendedFor = 2 * time.Second

// IsContended reports whether err means another process holds the file for a
// moment. Windows refuses to replace, or to re-create, a file that is open
// elsewhere, where Unix just swaps the directory entry.
func IsContended(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

func retryContended(op func() error) error {
	deadline := time.Now().Add(contendedFor)
	for wait := time.Millisecond; ; wait = min(wait*2, 50*time.Millisecond) {
		err := op()
		if err == nil || !IsContended(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(wait)
	}
}

// Rename replaces newpath with oldpath, waiting out a reader that has newpath
// open. An existing directory is never replaced, so that fails at once.
func Rename(oldpath, newpath string) error {
	if info, err := os.Stat(newpath); err == nil && info.IsDir() {
		return os.Rename(oldpath, newpath)
	}
	return retryContended(func() error { return os.Rename(oldpath, newpath) })
}

// ReadFile reads path, waiting out a writer that is replacing it.
func ReadFile(path string) ([]byte, error) {
	var b []byte
	err := retryContended(func() (err error) {
		b, err = os.ReadFile(path)
		return err
	})
	return b, err
}

// Symlink makes link point at target. Windows gives symlinks only to an
// administrator or with Developer Mode on. Without that right a directory
// becomes a junction and a file a hard link (a copy across volumes), which
// need no right and read the same.
func Symlink(target, link string) error {
	err := os.Symlink(target, link)
	if err == nil || !errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
		return err
	}
	abs := target
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(filepath.Dir(link), abs)
	}
	if abs, err = filepath.Abs(abs); err != nil {
		return err
	}
	info, statErr := os.Stat(abs)
	if statErr != nil {
		return fmt.Errorf("link %s: its target %s is missing, and a link to a missing target needs Developer Mode (Settings > System > For developers): %w", link, abs, statErr)
	}
	if info.IsDir() {
		return junction(abs, link)
	}
	if os.Link(abs, link) == nil {
		return nil
	}
	return copyFile(abs, link)
}

// junction makes link a directory junction to the absolute path target. It
// goes through cmd's mklink, whose command line is written out here because
// cmd does not read the quoting os/exec produces.
func junction(target, link string) error {
	if strings.ContainsAny(target+link, "\"%") {
		return fmt.Errorf("link %s -> %s: a path holding %% or a quote cannot be linked without Developer Mode", link, target)
	}
	cmd := exec.Command(system32("cmd.exe"))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:    fmt.Sprintf(`cmd.exe /D /S /C "mklink /J "%s" "%s""`, filepath.FromSlash(link), filepath.FromSlash(target)),
		HideWindow: true,
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("link %s -> %s: %w: %s", link, target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// IsLink reports whether a path with this Lstat mode is a link os.Readlink
// can read: a symlink, or a junction, which Go reports as irregular and which
// pnpm fills node_modules with.
func IsLink(path string, mode fs.FileMode) bool {
	if mode&fs.ModeSymlink != 0 {
		return true
	}
	if mode&fs.ModeIrregular == 0 {
		return false
	}
	_, err := os.Readlink(path)
	return err == nil
}

// PrivateModes reports whether permission bits say who can read a file. On
// Windows they do not: every file reads as 0666 or 0444, and access follows
// the user profile's ACL.
const PrivateModes = false

// NormalizeEnvName is the spelling a variable is kept under in a map. Windows
// names are case-insensitive and the search path is usually "Path"; a map
// holding both that and the "PATH" orun sets would start children with the
// wrong one.
func NormalizeEnvName(name string) string {
	if strings.EqualFold(name, "PATH") {
		return "PATH"
	}
	return name
}

// BaseEnvNames are the variables a child process needs to run at all. Without
// SystemRoot a program cannot open a socket, and without PATHEXT it cannot
// find another program.
func BaseEnvNames() []string {
	return []string{
		"PATH", "HOME", "TMPDIR", "TEMP", "TMP",
		"SystemRoot", "SystemDrive", "windir", "ComSpec", "PATHEXT",
		"USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA",
		"ProgramData", "ProgramFiles", "ProgramFiles(x86)", "ProgramW6432",
		"PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS",
	}
}

// HostOnlyEnv reports whether a variable describes this machine and means
// nothing, or harm, inside a Linux container: a Windows PATH there would hide
// the container's own sh.
func HostOnlyEnv(name string) bool {
	if name == "" { // the per-drive "=C:" entries
		return true
	}
	for _, base := range BaseEnvNames() {
		if strings.EqualFold(name, base) {
			return true
		}
	}
	return false
}

// ResolveArgv returns argv as this machine can start it, run from dir: a
// POSIX shell or a script with a #! line runs through Git Bash or the named
// interpreter, which Windows does not do by itself.
func ResolveArgv(argv []string, dir string) ([]string, error) {
	return resolveArgv(argv, dir, func(name string) (string, error) { return POSIXShell(name, os.Getenv("PATH")) })
}

// EnableTerminalColors makes the console interpret ANSI sequences, which an
// older console host does only when asked. False means it cannot.
func EnableTerminalColors(f *os.File) bool {
	h := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return true // not a console: nothing to switch on
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true
	}
	return windows.SetConsoleMode(h, mode|windows.ENABLE_PROCESSED_OUTPUT|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}

// Detach makes cmd outlive this process and its console. It gets a hidden
// console of its own rather than none, or each console program it starts
// would open a window.
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
		HideWindow:    true,
	}
}

// stillActive is the exit code Windows reports for a process that has none.
const stillActive = 259

// Alive reports whether pid names a running process.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// Denied means it exists but is not ours.
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(h)
	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code == stillActive
}

// KillTree ends pid and every process it started.
func KillTree(pid int) error {
	if pid <= 1 || pid == os.Getpid() {
		return fmt.Errorf("refusing to end process %d", pid)
	}
	cmd := exec.Command(system32("taskkill.exe"), "/T", "/F", "/PID", strconv.Itoa(pid))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if cmd.Run() == nil {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer p.Release()
	return p.Kill()
}

// system32 names a Windows program by its full path, so a file of the same
// name in the working directory or on PATH is never run in its place.
func system32(name string) string {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return name
	}
	return filepath.Join(dir, name)
}
