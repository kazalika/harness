//go:build unix

package engine

import (
	"os"

	"golang.org/x/sys/unix"
)

func chmodStagedDir(path string, mode os.FileMode) error {
	dir, err := os.OpenFile(path, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Chmod(mode)
}
