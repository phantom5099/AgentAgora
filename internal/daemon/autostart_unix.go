//go:build !windows

package daemon

import (
	"os/exec"
	"syscall"
)

func configureDetachedProcess(cmd *exec.Cmd, _ bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
}
