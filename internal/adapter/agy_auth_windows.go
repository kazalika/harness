//go:build windows

package adapter

import (
	"os"

	"golang.org/x/sys/windows"
)

func isSymlinkOrReparsePoint(path string, fi os.FileInfo) bool {
	if fi != nil && fi.Mode()&os.ModeSymlink != 0 {
		return true
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return false
	}
	return attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func linkOrSyncAgyAuthDir(targetAuthDir, linkPath string) error {
	return syncAgyAuthDir(targetAuthDir, linkPath)
}
