package adapter

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const (
	maxAgyAuthSyncDepth       = 8
	maxAgyAuthByteCompareSize = 1 << 20 // 1 MiB
)

// syncAgyAuthDir mirrors regular auth/config files from srcDir into dstDir
// without creating symlinks (which require Administrator or Developer Mode on
// Windows) and without following symlinks or NTFS reparse points.
// If srcDir does not exist yet (e.g. before initial `agy login`), dstDir is
// created as an empty directory and nil is returned.
func syncAgyAuthDir(srcDir, dstDir string) error {
	cleanSrc := filepath.Clean(srcDir)
	cleanDst := filepath.Clean(dstDir)
	if cleanSrc == cleanDst {
		return nil
	}

	// Ensure destination is a real directory, never a symlink/reparse point.
	if err := ensureRealDir(cleanDst); err != nil {
		return fmt.Errorf("prepare isolated agy auth dir %s: %w", cleanDst, err)
	}

	srcInfo, err := os.Lstat(cleanSrc)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat agy auth source %s: %w", cleanSrc, err)
	}
	if isSymlinkOrReparsePoint(cleanSrc, srcInfo) {
		return fmt.Errorf("refusing to follow symlink/reparse point for agy auth source %s", cleanSrc)
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("agy auth source %s is not a directory", cleanSrc)
	}

	return syncAgyAuthDirRecursive(cleanSrc, cleanDst, 0)
}

func ensureRealDir(dir string) error {
	if fi, err := os.Lstat(dir); err == nil {
		if isSymlinkOrReparsePoint(dir, fi) || !fi.IsDir() {
			if rErr := os.Remove(dir); rErr != nil {
				return rErr
			}
		} else {
			return nil
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.MkdirAll(dir, 0o700)
}

func syncAgyAuthDirRecursive(srcDir, dstDir string, depth int) error {
	if depth > maxAgyAuthSyncDepth {
		return nil
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("read agy auth dir %s: %w", srcDir, err)
	}

	for _, entry := range entries {
		name := entry.Name()
		if name == "" || name == "." || name == ".." {
			continue
		}
		srcPath := filepath.Join(srcDir, name)
		dstPath := filepath.Join(dstDir, name)

		srcInfo, err := os.Lstat(srcPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("lstat %s: %w", srcPath, err)
		}
		// Never follow symlinks or Windows reparse points/junctions.
		if isSymlinkOrReparsePoint(srcPath, srcInfo) {
			continue
		}

		if srcInfo.IsDir() {
			if err := ensureRealDir(dstPath); err != nil {
				return fmt.Errorf("prepare dir %s: %w", dstPath, err)
			}
			if err := syncAgyAuthDirRecursive(srcPath, dstPath, depth+1); err != nil {
				return err
			}
			continue
		}
		if !srcInfo.Mode().IsRegular() {
			continue
		}

		if err := syncAgyAuthFile(srcPath, dstPath, srcInfo); err != nil {
			return err
		}
	}
	return nil
}

func syncAgyAuthFile(srcPath, dstPath string, srcInfo os.FileInfo) error {
	if dstInfo, err := os.Lstat(dstPath); err == nil {
		if isSymlinkOrReparsePoint(dstPath, dstInfo) {
			if rErr := os.Remove(dstPath); rErr != nil {
				return fmt.Errorf("remove destination symlink %s: %w", dstPath, rErr)
			}
		} else if dstInfo.IsDir() {
			if rErr := os.RemoveAll(dstPath); rErr != nil {
				return fmt.Errorf("remove conflicting destination dir %s: %w", dstPath, rErr)
			}
		} else if dstInfo.Mode().IsRegular() {
			// Do not clobber a strictly newer token/state file already refreshed inside isolated dir.
			if dstInfo.ModTime().After(srcInfo.ModTime()) {
				return nil
			}
			if dstInfo.Size() == srcInfo.Size() {
				if srcInfo.Size() <= maxAgyAuthByteCompareSize {
					same, cmpErr := filesEqual(srcPath, dstPath)
					if cmpErr == nil && same {
						return nil
					}
				} else if dstInfo.ModTime().Equal(srcInfo.ModTime()) {
					return nil
				}
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("lstat destination %s: %w", dstPath, err)
	}

	return copyFileAtomic(srcPath, dstPath, srcInfo.ModTime())
}

func filesEqual(a, b string) (bool, error) {
	ab, err := os.ReadFile(a)
	if err != nil {
		return false, err
	}
	bb, err := os.ReadFile(b)
	if err != nil {
		return false, err
	}
	return bytes.Equal(ab, bb), nil
}

func copyFileAtomic(srcPath, dstPath string, modTime time.Time) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open %s: %w", srcPath, err)
	}
	defer src.Close()

	dir := filepath.Dir(dstPath)
	tmp, err := os.CreateTemp(dir, ".agy-auth-*")
	if err != nil {
		return fmt.Errorf("create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("copy %s -> %s: %w", srcPath, tmpName, err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpName, err)
	}
	if !modTime.IsZero() {
		_ = os.Chtimes(tmpName, modTime, modTime)
	}
	var renameErr error
	for attempt := 0; attempt <= 5; attempt++ {
		renameErr = os.Rename(tmpName, dstPath)
		if renameErr == nil {
			break
		}
		if attempt < 5 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if renameErr != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpName, dstPath, renameErr)
	}
	cleanup = false
	return nil
}
