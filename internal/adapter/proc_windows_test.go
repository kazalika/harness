//go:build windows

package adapter

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsJobObjectHelperProcess(t *testing.T) {
	mode := os.Getenv("GO_WANT_WIN_JOB_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "parent":
		pidFile := os.Getenv("WIN_JOB_GRANDCHILD_PID_FILE")
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		child := exec.Command(exe, "-test.run=^TestWindowsJobObjectHelperProcess$")
		child.Env = append(os.Environ(), "GO_WANT_WIN_JOB_HELPER=grandchild")
		if err := child.Start(); err != nil {
			os.Exit(3)
		}
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		time.Sleep(30 * time.Second)
	case "grandchild":
		time.Sleep(30 * time.Second)
	}
	os.Exit(0)
}

func TestWindowsJobObjectKillsDescendantTree(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := exec.Command(exe, "-test.run=^TestWindowsJobObjectHelperProcess$")
	configureProcessGroup(cmd)
	cmd.Env = append(os.Environ(),
		"GO_WANT_WIN_JOB_HELPER=parent",
		"WIN_JOB_GRANDCHILD_PID_FILE="+pidFile,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start parent helper: %v", err)
	}
	registerStartedProcess(cmd)

	waitDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		releaseStartedProcess(cmd)
		close(waitDone)
	}()

	var grandchildPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(pidFile)
		if err == nil {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 0 {
				grandchildPID = pid
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if grandchildPID == 0 {
		terminateProcessGroup(cmd, waitDone, time.Second)
		t.Fatal("timed out waiting for grandchild PID")
	}

	terminateProcessGroup(cmd, waitDone, 2*time.Second)

	// Confirm grandchild process also exited via Job Object termination.
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(grandchildPID))
	if err != nil {
		return // process is already gone
	}
	defer windows.CloseHandle(h)
	event, err := windows.WaitForSingleObject(h, 2000)
	if err != nil || event != windows.WAIT_OBJECT_0 {
		t.Fatalf("grandchild pid %d survived Job Object termination (event=%d err=%v)", grandchildPID, event, err)
	}
}
