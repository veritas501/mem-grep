//go:build !windows

package distill

import (
	"os/exec"
	"syscall"
)

// detach gives a command a session of its own: no controlling terminal, no signal meant for the
// shell or the agent that ran mg (Ctrl-C, a hang-up when the terminal closes) reaches it.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
