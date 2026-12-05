//go:build windows

package daemon

import (
	"os/exec"
	"syscall"
)

const (
	createNoWindow          = 0x08000000
	createBreakawayFromJob  = 0x01000000
)

func configureDetachedProcess(cmd *exec.Cmd, breakaway bool) {
	flags := uint32(syscall.CREATE_NEW_PROCESS_GROUP | createNoWindow)
	if breakaway {
		flags |= createBreakawayFromJob
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: flags,
		HideWindow:    true,
	}
}
