//go:build windows

// Package proc 的 Windows 平台无窗口、脱离作业对象与父进程内核句柄存活监听实现。
package proc

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/phantom5099/AgentAgora/app/platform/lockscope"
)

// ConfigureBackground 为短生命周期无头 CLI 子进程设置隐藏窗口标志，避免 Windows 弹出控制台窗口。
func ConfigureBackground(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}
}

// configureDetached 将长驻后台进程隔离至独立无窗口进程组，并按需附加脱离父作业对象标志。
func configureDetached(cmd *exec.Cmd, breakaway bool) {
	flags := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW)
	if breakaway {
		flags |= windows.CREATE_BREAKAWAY_FROM_JOB
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: flags,
	}
}

// watchParent 通过 Windows 进程内核句柄与手动复位事件零轮询监听指定父进程退出，
// 在父进程终止或外层上下文取消时立即收敛并释放全部内核句柄。
func watchParent(ctx context.Context, ppid int) (context.Context, context.CancelFunc) {
	childCtx, cancel := context.WithCancel(ctx)
	if ppid <= 0 || childCtx.Err() != nil {
		return childCtx, cancel
	}

	parentHandle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(ppid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			// 父 PID 已不存在，说明父进程在监听建立前已退出。
			cancel()
		}
		return childCtx, cancel
	}

	stopEvent, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(parentHandle)
		return childCtx, cancel
	}

	var (
		eventMu     sync.Mutex
		eventClosed bool
		waitDone    = make(chan struct{})
	)
	stopAfter := context.AfterFunc(childCtx, func() {
		lockscope.Do(&eventMu, func() {
			if !eventClosed {
				_ = windows.SetEvent(stopEvent)
			}
		})
	})

	go func() {
		defer close(waitDone)
		defer func() {
			stopAfter()
			lockscope.Do(&eventMu, func() {
				eventClosed = true
				_ = windows.CloseHandle(stopEvent)
			})
			_ = windows.CloseHandle(parentHandle)
		}()

		ev, werr := windows.WaitForMultipleObjects([]windows.Handle{parentHandle, stopEvent}, false, windows.INFINITE)
		if werr == nil && ev == windows.WAIT_OBJECT_0 {
			cancel()
		}
	}()

	return childCtx, func() {
		cancel()
		<-waitDone
	}
}
