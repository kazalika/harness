//go:build unix

package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDeleteRecordPreservesExternalPermissions(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		dir    func(string) string
		remove func(string) error
	}{
		{"run", st.RunDir, st.DeleteRun},
		{"chat", st.ChatDir, st.DeleteChat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			outside := t.TempDir()
			defer os.Chmod(outside, 0o700)
			check(os.Chmod(outside, 0o750))
			file := filepath.Join(t.TempDir(), "file")
			hard := filepath.Join(outside, "hard")
			for _, path := range []string{file, hard} {
				check(os.WriteFile(path, []byte("keep"), 0o600))
				check(os.Chmod(path, 0o444))
			}

			stage := filepath.Join(tc.dir("nested"), "skills")
			check(os.MkdirAll(stage, 0o700))
			check(os.Symlink(file, filepath.Join(stage, "file")))
			check(os.Symlink(outside, filepath.Join(stage, "dir")))
			check(os.Link(hard, filepath.Join(stage, "hard")))
			check(os.Chmod(stage, 0o555))
			check(os.Symlink(outside, tc.dir("root")))
			check(os.Symlink(filepath.Join(outside, "missing"), tc.dir("dangling")))

			for _, id := range []string{"nested", "root", "dangling"} {
				check(tc.remove(id))
				if _, err := os.Lstat(tc.dir(id)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s remains after deletion: %v", id, err)
				}
				for _, path := range []string{outside, file, hard} {
					want := os.FileMode(0o444)
					if path == outside {
						want = 0o750
					}
					info, err := os.Stat(path)
					check(err)
					if got := info.Mode().Perm(); got != want {
						t.Errorf("%s changed %s mode from %o to %o", id, filepath.Base(path), want, got)
						check(os.Chmod(path, want))
					}
				}
			}
		})
	}
}
