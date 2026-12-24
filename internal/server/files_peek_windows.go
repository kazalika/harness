//go:build windows

package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// openCanonical opens a pre-canonicalized absolute file path on Windows while
// rejecting symlinks, junctions/reparse points, non-disk handles, and post-check
// ancestor path redirection (Windows equivalent of Unix O_NOFOLLOW traversal).
func openCanonical(path string) (*os.File, error) {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return nil, fmt.Errorf("path must be absolute")
	}

	// Pre-check that no component along the canonical path is a symlink/reparse point.
	vol := filepath.VolumeName(clean)
	rest := strings.TrimPrefix(clean, vol)
	rest = strings.TrimPrefix(rest, string(os.PathSeparator))
	cur := vol + string(os.PathSeparator)
	parts := strings.Split(rest, string(os.PathSeparator))
	for i, part := range parts {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return nil, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("symlink component rejected")
		}
		if i < len(parts)-1 {
			if !fi.IsDir() {
				return nil, fmt.Errorf("expected directory component")
			}
		} else if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("expected regular file")
		}
	}

	pathUTF16, err := windows.UTF16PtrFromString(clean)
	if err != nil {
		return nil, err
	}
	// FILE_FLAG_OPEN_REPARSE_POINT prevents CreateFile from following a leaf symlink
	// or reparse point swapped in after EvalSymlinks.
	h, err := windows.CreateFile(
		pathUTF16,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return nil, err
	}

	// Verify the opened handle is a real disk file (not a pipe, console, or device).
	fileType, err := windows.GetFileType(h)
	if err != nil || fileType != windows.FILE_TYPE_DISK {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("non-disk file handle rejected")
	}

	var byHandle windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &byHandle); err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	if byHandle.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("reparse point or directory rejected")
	}

	// Confirm the kernel-resolved canonical path of the opened handle still matches
	// the verified path (closes ancestor directory junction/symlink TOCTOU window).
	finalPath, err := getFinalPathForHandle(h)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	if !strings.EqualFold(filepath.Clean(finalPath), clean) {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("canonical path mismatch after open")
	}

	return os.NewFile(uintptr(h), clean), nil
}

func getFinalPathForHandle(h windows.Handle) (string, error) {
	// Win32 GetFinalPathNameByHandleW flags: FILE_NAME_NORMALIZED (0x0) | VOLUME_NAME_DOS (0x0).
	const fileNameNormalized uint32 = 0
	buf := make([]uint16, 260)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), fileNameNormalized)
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			raw := windows.UTF16ToString(buf[:n])
			return stripWin32ExtendedPrefix(raw), nil
		}
		buf = make([]uint16, n+1)
	}
}

func stripWin32ExtendedPrefix(p string) string {
	if strings.HasPrefix(p, `\\?\UNC\`) {
		return `\\` + strings.TrimPrefix(p, `\\?\UNC\`)
	}
	return strings.TrimPrefix(p, `\\?\`)
}
