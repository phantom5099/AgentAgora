//go:build !windows

// Package proc 的 Unix 平台进程脱离属性实现。
package proc

import (
	"os/exec"
	"syscall"
)

// ConfigureBackground 在 Unix 平台上无需隐藏控制台窗口，此方法为空操作。
func ConfigureBackground(_ *exec.Cmd) {}

// ConfigureDetached 将子进程置于全新会话（Setsid），确保其在父终端退出后持续存活。
func ConfigureDetached(cmd *exec.Cmd, _ bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
}
