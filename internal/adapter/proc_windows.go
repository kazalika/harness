//go:build windows

package adapter

import (
	"os/exec"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {}

func terminateProcessGroup(cmd *exec.Cmd, waitDone <-chan struct{}, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	select {
	case <-waitDone:
		return
	default:
	}
	_ = cmd.Process.Kill()
	if grace <= 0 {
		grace = 3 * time.Second
	}
	select {
	case <-waitDone:
	case <-time.After(grace):
	}
}
