//go:build windows

package preview

import (
	"os/exec"

	"github.com/sourceplane/orun/internal/hostos"
)

func detach(cmd *exec.Cmd) { hostos.Detach(cmd) }

func alive(pid int) bool { return hostos.Alive(pid) }

// groupAlive is whether the leader is left: Windows keeps no group to ask.
func groupAlive(pid int) bool { return alive(pid) }

// signalGroup ends pid and what it started. There is no polite signal to send
// a process without a console, so the first call already ends them.
func signalGroup(pid int, _ bool) { _ = hostos.KillTree(pid) }
