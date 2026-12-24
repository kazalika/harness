//go:build windows

package adapter

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {}

func configureCommandContextGroup(cmd *exec.Cmd) {
	cmd.WaitDelay = 2 * time.Second
}

// attachControlPipe is a no-op on Windows because os/exec rejects ExtraFiles
// on Windows with "exec: ExtraFiles not supported on Windows".
func attachControlPipe(_ *exec.Cmd) (ctrlRead, ctrlWrite *os.File) {
	return nil, nil
}

func fallbackBinaryCandidates(home, defaultName string) []string {
	if defaultName == "" {
		return nil
	}
	var cands []string
	if home != "" {
		localBin := filepath.Join(home, ".local", "bin")
		cands = append(cands,
			filepath.Join(localBin, defaultName+".exe"),
			filepath.Join(localBin, defaultName+".cmd"),
			filepath.Join(localBin, defaultName+".bat"),
		)
	}
	if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
		npmBin := filepath.Join(appData, "npm")
		cands = append(cands,
			filepath.Join(npmBin, defaultName+".cmd"),
			filepath.Join(npmBin, defaultName+".exe"),
		)
	}
	return cands
}

// isExecutableFile checks regular-file presence on Windows (where POSIX 0o111
// mode bits are not populated by os.Stat).
func isExecutableFile(fi os.FileInfo) bool {
	return fi != nil && !fi.IsDir()
}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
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
	_ = cmd.Process.Kill()
	if grace <= 0 {
		grace = 3 * time.Second
	}
	select {
	case <-waitDone:
	case <-time.After(grace):
	}
}
