//go:build windows

package upgrade

import "os"

const stageTempPattern = ".harness-*.exe"

// replaceStagedBinary swaps the verified temporary binary into targetPath on
// Windows without calling Sync() on a directory handle (which fails on Windows).
// If targetPath is currently executing, Windows permits renaming it aside before
// moving the new binary into place.
func replaceStagedBinary(stagedPath, targetPath string) error {
	if err := os.Rename(stagedPath, targetPath); err == nil {
		return nil
	}
	backupPath := targetPath + ".old"
	_ = os.Remove(backupPath)
	if err := os.Rename(targetPath, backupPath); err != nil {
		return err
	}
	if err := os.Rename(stagedPath, targetPath); err != nil {
		_ = os.Rename(backupPath, targetPath)
		return err
	}
	// Best-effort cleanup; if the old binary is still running it will be
	// overwritten on the next upgrade.
	_ = os.Remove(backupPath)
	return nil
}
