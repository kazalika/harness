//go:build unix

package store

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func removeAllForceWritable(root string) error {
	// Only parent directories need write permission to unlink their contents.
	// Regular files may have hard links outside the record.
	makeDirsWritable(unix.AT_FDCWD, root, root)
	return os.RemoveAll(root)
}

// Staged skills have 0555 directories. Open each component relative to its
// parent without following links, even if a name changes after ReadDir.
// As before, permission changes are best effort. RemoveAll reports failures.
func makeDirsWritable(parent int, name, path string) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	dir := os.NewFile(uintptr(fd), path)
	defer dir.Close()
	_ = dir.Chmod(0o700)
	entries, _ := dir.ReadDir(-1)
	for _, entry := range entries {
		if entry.IsDir() {
			makeDirsWritable(fd, entry.Name(), filepath.Join(path, entry.Name()))
		}
	}
}
