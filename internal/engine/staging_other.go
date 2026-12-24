//go:build !unix

package engine

import (
	"fmt"
	"os"
	"runtime"
)

func chmodStagedDir(path string, mode os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("invalid staged directory %q", path)
	}
	// Windows' read-only attribute does not enforce directory permissions.
	// Leave directory attributes alone. New files are locked via their handles.
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	opened, err := dir.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("staged directory %q changed during open", path)
	}
	return dir.Chmod(mode)
}
