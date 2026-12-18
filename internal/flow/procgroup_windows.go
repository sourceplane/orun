//go:build windows

package flow

import (
	"os/exec"

	"github.com/sourceplane/orun/internal/hostos"
)

// setProcGroup makes a timeout end the step's whole process tree, as the
// Unix process group does; WaitDelay (set at the call site) unblocks the
// pipe reads if anything outlives it.
func setProcGroup(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return hostos.KillTree(cmd.Process.Pid)
	}
}
