//go:build unix

package pack

import (
	"crypto/rand"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// The caller selects the root (possibly a symlink such as macOS /tmp).
// Never follow links in paths supplied by the archive.
func install(home, name string, data []byte, perm os.FileMode) error {
	const dir = unix.O_DIRECTORY | unix.O_RDONLY | unix.O_CLOEXEC
	fd, err := unix.Open(home, dir, 0)
	if err != nil {
		return err
	}
	defer func() { unix.Close(fd) }()
	parts := strings.Split(name, "/")
	for _, part := range parts[:len(parts)-1] {
		if err := unix.Mkdirat(fd, part, 0755); err != nil && err != unix.EEXIST {
			return err
		}
		next, err := unix.Openat(fd, part, dir|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		unix.Close(fd)
		fd = next
	}
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	tmp := fmt.Sprintf(".pack-%x", id)
	raw, err := unix.Openat(fd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(fd, tmp, 0)
	f := os.NewFile(uintptr(raw), tmp)
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return unix.Renameat(fd, tmp, fd, parts[len(parts)-1])
}
