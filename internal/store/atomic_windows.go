//go:build windows

package store

import (
	"errors"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func isWindowsRenameRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == syscall.Errno(5) || errno == syscall.Errno(32)
	}
	return false
}

func renameAtomic(tmpName, targetPath string) error {
	return renameWithRetry(
		os.Rename,
		isWindowsRenameRetryable,
		windowsRenameMaxRetries,
		windowsRenameBackoff,
		time.Sleep,
		tmpName,
		targetPath,
	)
}
