// Package hostos is the one place orun asks "how does this machine do it":
// finding a POSIX shell, ending a process tree, replacing a file another
// process may have open, making a link without special rights. On macOS and
// Linux each helper is the plain os call; the differences are all Windows
// ones (no /bin/sh, no process groups, mandatory sharing on open files,
// symlinks behind a privilege).
package hostos

import "os"

// Username is the signed-in user's name, or "" when the environment does not
// say: USER on Unix, USERNAME on Windows.
func Username() string {
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	return os.Getenv("USERNAME")
}
