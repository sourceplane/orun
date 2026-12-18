// Package homefx points a test at a home directory of its own. os.UserHomeDir
// reads HOME on Unix and USERPROFILE on Windows, so a test that sets only
// HOME would, on Windows, read and write the real one.
package homefx

import (
	"os"
	"testing"
)

// Set makes dir the home directory for the rest of the test.
func Set(t testing.TB, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

// SetProcess makes dir the home directory for the whole test binary; call it
// from TestMain.
func SetProcess(dir string) {
	os.Setenv("HOME", dir)
	os.Setenv("USERPROFILE", dir)
}
