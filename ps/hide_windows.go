//go:build windows

package ps

import (
	"os/exec"
	"syscall"
)

// hideWindow keeps a console from flashing up when the agent runs
// interactively (lattice-host run / collect).
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}
