//go:build !windows

package hostos

import (
	"io/fs"
	"os"
)

// Rename replaces newpath with oldpath atomically.
func Rename(oldpath, newpath string) error { return os.Rename(oldpath, newpath) }

// ReadFile is os.ReadFile.
func ReadFile(path string) ([]byte, error) { return os.ReadFile(path) }

// Symlink makes link point at target.
func Symlink(target, link string) error { return os.Symlink(target, link) }

// IsLink reports whether a path with this Lstat mode is a link os.Readlink
// can read.
func IsLink(_ string, mode fs.FileMode) bool { return mode&fs.ModeSymlink != 0 }

// IsContended reports whether err means another process holds the file for a
// moment, so that trying again is the right answer. Never on Unix.
func IsContended(error) bool { return false }

// PrivateModes reports whether permission bits say who can read a file. On
// Windows they do not: access follows the user profile's ACL.
const PrivateModes = true

// NormalizeEnvName is the spelling a variable is kept under in a map.
func NormalizeEnvName(name string) string { return name }

// BaseEnvNames are the variables a child process needs to run at all.
func BaseEnvNames() []string { return []string{"PATH", "HOME", "TMPDIR"} }

// HostOnlyEnv reports whether a variable describes this machine and means
// nothing, or harm, inside a Linux container.
func HostOnlyEnv(string) bool { return false }

// ResolveArgv returns argv as this machine can start it, run from dir.
func ResolveArgv(argv []string, _ string) ([]string, error) { return argv, nil }

// EnableTerminalColors makes the console interpret ANSI sequences.
func EnableTerminalColors(*os.File) bool { return true }
