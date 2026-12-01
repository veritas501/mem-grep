//go:build windows

package distill

import (
	"os/exec"
	"syscall"
)

// detach starts a command without a console and in a process group of its own, so that closing
// the console mg ran in, or Ctrl-C there, does not end it.
func detach(cmd *exec.Cmd) {
	const detachedProcess = 0x00000008
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess | syscall.CREATE_NEW_PROCESS_GROUP, HideWindow: true}
}
