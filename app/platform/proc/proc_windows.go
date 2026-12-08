//go:build windows

// Package proc 的 Windows 平台无窗口与脱离作业对象实现。
package proc

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// ConfigureBackground 为短生命周期无头 CLI 子进程设置隐藏窗口标志，避免 Windows 弹出控制台窗口。
func ConfigureBackground(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}
}

// ConfigureDetached 将长驻后台进程隔离至独立无窗口进程组，并按需附加脱离父作业对象标志。
func ConfigureDetached(cmd *exec.Cmd, breakaway bool) {
	flags := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW)
	if breakaway {
		flags |= windows.CREATE_BREAKAWAY_FROM_JOB
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: flags,
	}
}
