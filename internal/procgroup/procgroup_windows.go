//go:build windows

package procgroup

import (
	"os/exec"

	"github.com/sourceplane/orun/internal/hostos"
)

func configure(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// The shell and every process it started.
		return hostos.KillTree(cmd.Process.Pid)
	}
}
