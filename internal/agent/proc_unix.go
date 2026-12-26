//go:build !windows

package agent

import (
	"os/exec"
	"syscall"
)

// setProcAttr puts the child into its own process group so the whole tree
// (sh + compiler + children) can be killed on timeout.
func setProcAttr(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func killTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
