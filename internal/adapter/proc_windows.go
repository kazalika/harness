//go:build windows

package adapter

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	winJobMu sync.Mutex
	winJobs  = make(map[*exec.Cmd]windows.Handle)
)

func configureProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}
}

func configureCommandContextGroup(cmd *exec.Cmd) {
	configureProcessGroup(cmd)
	cmd.Cancel = func() error {
		return killProcessGroup(cmd)
	}
	cmd.WaitDelay = 2 * time.Second
}

// registerStartedProcess attaches a freshly started child process to a dedicated
// Win32 Job Object configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so that
// terminating or releasing the process kills its entire descendant tree.
// If the host environment disallows nested Job assignment (e.g. legacy Windows
// returning ERROR_ACCESS_DENIED), it closes the Job handle and falls back
// gracefully to direct Process.Kill().
func registerStartedProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}

	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return
	}

	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false,
		uint32(cmd.Process.Pid),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	defer windows.CloseHandle(procHandle)

	if err := windows.AssignProcessToJobObject(job, procHandle); err != nil {
		// Graceful fallback when nested jobs are disallowed or the process already exited.
		_ = windows.CloseHandle(job)
		return
	}

	winJobMu.Lock()
	if prev, ok := winJobs[cmd]; ok && prev != 0 {
		_ = windows.CloseHandle(prev)
	}
	winJobs[cmd] = job
	winJobMu.Unlock()
}

func takeStartedProcessJob(cmd *exec.Cmd) windows.Handle {
	if cmd == nil {
		return 0
	}
	winJobMu.Lock()
	job := winJobs[cmd]
	delete(winJobs, cmd)
	winJobMu.Unlock()
	return job
}

// releaseStartedProcess closes any Job Object handle associated with cmd after
// cmd.Wait() returns, which also terminates any orphaned descendant processes.
func releaseStartedProcess(cmd *exec.Cmd) {
	if job := takeStartedProcessJob(cmd); job != 0 {
		_ = windows.CloseHandle(job)
	}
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
	if job := takeStartedProcessJob(cmd); job != 0 {
		termErr := windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(job)
		if termErr == nil {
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
		releaseStartedProcess(cmd)
		return
	default:
	}
	_ = killProcessGroup(cmd)
	if grace <= 0 {
		grace = 3 * time.Second
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-waitDone:
	case <-timer.C:
	}
}
