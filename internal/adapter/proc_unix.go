//go:build !windows

package adapter

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func registerStartedProcess(_ *exec.Cmd) {}

func releaseStartedProcess(_ *exec.Cmd) {}

func configureCommandContextGroup(cmd *exec.Cmd) {
	configureProcessGroup(cmd)
	cmd.Cancel = func() error {
		return killProcessGroup(cmd)
	}
	cmd.WaitDelay = 2 * time.Second
}

// attachControlPipe attaches an inherited read-end pipe via cmd.ExtraFiles so
// child wrappers on POSIX systems can detect sudden parent exit via FD EOF.
func attachControlPipe(cmd *exec.Cmd) (ctrlRead, ctrlWrite *os.File) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil
	}
	cmd.ExtraFiles = []*os.File{r}
	return r, w
}

func fallbackBinaryCandidates(home, defaultName string) []string {
	if home == "" || defaultName == "" {
		return nil
	}
	return []string{filepath.Join(home, ".local", "bin", defaultName)}
}

func isExecutableFile(fi os.FileInfo) bool {
	return fi != nil && !fi.IsDir() && fi.Mode()&0o111 != 0
}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if pid := cmd.Process.Pid; pid > 0 {
		if err := syscall.Kill(-pid, syscall.SIGKILL); err == nil {
			return nil
		}
	}
	return cmd.Process.Kill()
}

func terminateProcessGroup(cmd *exec.Cmd, waitDone <-chan struct{}, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	select {
	case <-waitDone:
		return
	default:
	}

	pid := cmd.Process.Pid
	if pid > 0 {
		// Negative PID sends SIGTERM to the entire process group (-pgid).
		if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
	}

	if grace <= 0 {
		grace = 3 * time.Second
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-waitDone:
		return
	case <-timer.C:
	}

	if pid > 0 {
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
			_ = cmd.Process.Kill()
		}
	}
	select {
	case <-waitDone:
	case <-time.After(time.Second):
	}
}
