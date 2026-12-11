// Package proc 提供跨平台的无窗口后台命令与脱离父会话/作业对象的守护进程启动原语。
// 独占设计秘密：脱离父 Job Object 失败自动回退、只读沙盒日志降级以及各平台底层进程创建标志。
package proc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

// WatchParent 派生在父进程退出时自动取消的子上下文，用于防止脱离终端的 sidecar 沦为孤儿进程；
// 调用方结束时必须调用返回的清理函数以释放底层句柄与监听协程。
func WatchParent(ctx context.Context) (context.Context, context.CancelFunc) {
	return watchParent(ctx, os.Getppid())
}

// StartDetached 启动脱离父会话或作业对象生命周期的长驻后台进程，并返回其 PID。
// 若 logPath 无法打开（例如处于只读沙盒环境），标准输出与错误流会优雅降级为空设备。
func StartDetached(exe string, args []string, logPath string) (int, error) {
	startOnce := func(breakaway bool) (*exec.Cmd, error) {
		var logFile *os.File
		if logPath != "" {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
				logFile = f
				defer func() { _ = logFile.Close() }()
			}
		}

		cmd := exec.Command(exe, args...)
		if logFile != nil {
			cmd.Stdout = logFile
			cmd.Stderr = logFile
		}
		cmd.Stdin = nil
		configureDetached(cmd, breakaway)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return cmd, nil
	}

	// 优先尝试脱离父 Windows Job Object；若受父作业策略限制失败，则回退为普通独立进程组启动。
	cmd, err := startOnce(true)
	if err != nil {
		cmd, err = startOnce(false)
		if err != nil {
			return 0, fmt.Errorf("start detached %s: %w", exe, err)
		}
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}
