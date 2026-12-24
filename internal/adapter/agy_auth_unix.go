//go:build !windows

package adapter

import (
	"fmt"
	"os"
)

func isSymlinkOrReparsePoint(_ string, fi os.FileInfo) bool {
	return fi != nil && fi.Mode()&os.ModeSymlink != 0
}

func linkOrSyncAgyAuthDir(targetAuthDir, linkPath string) error {
	if fi, err := os.Lstat(linkPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			if dest, rErr := os.Readlink(linkPath); rErr == nil && dest == targetAuthDir {
				return nil
			}
		}
		_ = os.RemoveAll(linkPath)
	}
	if err := os.Symlink(targetAuthDir, linkPath); err != nil {
		return fmt.Errorf("symlink %s -> %s: %w", linkPath, targetAuthDir, err)
	}
	return nil
}
