// Package proc provides cross-platform background and detached child process primitives.
package proc

import (
	"fmt"
	"os"
	"os/exec"
)

// StartDetached spawns a long-lived background process detached from parent job/session teardown.
// If logPath cannot be opened (e.g. inside a read-only sandbox), stdio degrades cleanly to null.
func StartDetached(exe string, args []string, workDir string, env []string, logPath string) (int, error) {
	startOnce := func(breakaway bool) (*exec.Cmd, error) {
		var logFile *os.File
		if logPath != "" {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
				logFile = f
				defer func() { _ = logFile.Close() }()
			}
		}

		cmd := exec.Command(exe, args...)
		if workDir != "" {
			if info, err := os.Stat(workDir); err == nil && info.IsDir() {
				cmd.Dir = workDir
			}
		}
		if len(env) > 0 {
			cmd.Env = env
		}
		if logFile != nil {
			cmd.Stdout = logFile
			cmd.Stderr = logFile
		}
		cmd.Stdin = nil
		ConfigureDetached(cmd, breakaway)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return cmd, nil
	}

	// Try breaking away from parent Windows Job Object first; fall back if disallowed by parent job.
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
