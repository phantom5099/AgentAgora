//go:build !windows

package driver

import "os/exec"

func configureBackgroundCmd(_ *exec.Cmd) {}
