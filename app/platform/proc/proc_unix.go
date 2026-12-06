//go:build !windows

package proc

import (
	"os/exec"
	"syscall"
)

// ConfigureBackground is a no-op on Unix platforms.
func ConfigureBackground(_ *exec.Cmd) {}

// ConfigureDetached starts the process in a new session so it outlives parent shell exit.
func ConfigureDetached(cmd *exec.Cmd, _ bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
}
