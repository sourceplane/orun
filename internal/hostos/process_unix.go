//go:build unix

package hostos

import (
	"errors"
	"os/exec"
	"syscall"
)

// Detach makes cmd outlive this process: a session of its own.
func Detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// Alive reports whether pid names a running process.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	// EPERM means it exists but is not ours.
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
