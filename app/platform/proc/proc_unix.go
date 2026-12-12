//go:build !windows

// Package proc 的 Unix 平台进程脱离属性与父进程退出监听实现。
package proc

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// ConfigureBackground 在 Unix 平台上无需隐藏控制台窗口，此方法为空操作。
func ConfigureBackground(_ *exec.Cmd) {}

// configureDetached 将子进程置于全新会话（Setsid），确保其在父终端退出后持续存活。
func configureDetached(cmd *exec.Cmd, _ bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
}

// watchParent 在 Unix 平台上通过检测进程是否被重新托管（os.Getppid 变更）感知父进程退出并取消上下文。
func watchParent(ctx context.Context, ppid int) (context.Context, context.CancelFunc) {
	childCtx, cancel := context.WithCancel(ctx)
	if ppid <= 1 || childCtx.Err() != nil {
		return childCtx, cancel
	}
	if os.Getppid() != ppid {
		cancel()
		return childCtx, cancel
	}

	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-childCtx.Done():
				return
			case <-ticker.C:
				if os.Getppid() != ppid {
					cancel()
					return
				}
			}
		}
	}()

	return childCtx, func() {
		cancel()
		<-waitDone
	}
}
