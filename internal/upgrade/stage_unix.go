//go:build !windows

package upgrade

import (
	"os"
	"path/filepath"
)

const stageTempPattern = ".harness-*"

func replaceStagedBinary(stagedPath, targetPath string) error {
	dir := filepath.Dir(targetPath)
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err = os.Rename(stagedPath, targetPath); err != nil {
		return err
	}
	return d.Sync()
}
