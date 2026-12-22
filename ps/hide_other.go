//go:build !windows

package ps

import "os/exec"

func hideWindow(*exec.Cmd) {}
