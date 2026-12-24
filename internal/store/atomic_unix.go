//go:build !windows

package store

import "os"

func renameAtomic(tmpName, targetPath string) error {
	return os.Rename(tmpName, targetPath)
}
