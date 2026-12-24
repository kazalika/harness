package adapter

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestSyncAgyAuthDir(t *testing.T) {
	t.Run("missing source creates empty destination cleanly", func(t *testing.T) {
		tmp := t.TempDir()
		src := filepath.Join(tmp, "missing-auth")
		dst := filepath.Join(tmp, "isolated", "antigravity-cli")

		if err := syncAgyAuthDir(src, dst); err != nil {
			t.Fatalf("syncAgyAuthDir with missing src: %v", err)
		}
		fi, err := os.Stat(dst)
		if err != nil || !fi.IsDir() {
			t.Fatalf("expected destination directory %s, err=%v", dst, err)
		}
	})

	t.Run("mirrors nested files incrementally and preserves extra destination files", func(t *testing.T) {
		tmp := t.TempDir()
		src := filepath.Join(tmp, "real", "antigravity-cli")
		dst := filepath.Join(tmp, "iso", "antigravity-cli")
		if err := os.MkdirAll(filepath.Join(src, "nested"), 0o700); err != nil {
			t.Fatal(err)
		}
		tokPath := filepath.Join(src, "antigravity-oauth-token")
		if err := os.WriteFile(tokPath, []byte("token-v1"), 0o600); err != nil {
			t.Fatal(err)
		}
		subPath := filepath.Join(src, "nested", "install.json")
		if err := os.WriteFile(subPath, []byte(`{"id":"abc"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := syncAgyAuthDir(src, dst); err != nil {
			t.Fatalf("initial sync: %v", err)
		}

		gotTok, err := os.ReadFile(filepath.Join(dst, "antigravity-oauth-token"))
		if err != nil || string(gotTok) != "token-v1" {
			t.Fatalf("unexpected token: %q err=%v", string(gotTok), err)
		}
		gotSub, err := os.ReadFile(filepath.Join(dst, "nested", "install.json"))
		if err != nil || string(gotSub) != `{"id":"abc"}` {
			t.Fatalf("unexpected nested file: %q err=%v", string(gotSub), err)
		}
		if runtime.GOOS != "windows" {
			fi, err := os.Stat(filepath.Join(dst, "antigravity-oauth-token"))
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("expected 0600 mode, got %v err=%v", fi.Mode().Perm(), err)
			}
		}

		// Create an isolated runtime file in dst; subsequent sync must keep it.
		extraFile := filepath.Join(dst, "local-session.json")
		if err := os.WriteFile(extraFile, []byte("keep-me"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Update token in src with same size and newer timestamp -> must overwrite dst.
		if err := os.WriteFile(tokPath, []byte("token-v2"), 0o600); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(tokPath, future, future); err != nil {
			t.Fatal(err)
		}

		if err := syncAgyAuthDir(src, dst); err != nil {
			t.Fatalf("incremental sync: %v", err)
		}
		gotTok, err = os.ReadFile(filepath.Join(dst, "antigravity-oauth-token"))
		if err != nil || string(gotTok) != "token-v2" {
			t.Fatalf("expected updated token-v2, got %q err=%v", string(gotTok), err)
		}
		gotExtra, err := os.ReadFile(extraFile)
		if err != nil || string(gotExtra) != "keep-me" {
			t.Fatalf("expected extra file preserved, got %q err=%v", string(gotExtra), err)
		}
	})

	t.Run("skips symlinks inside source and refuses symlink source root", func(t *testing.T) {
		tmp := t.TempDir()
		outside := filepath.Join(tmp, "outside.txt")
		if err := os.WriteFile(outside, []byte("secret-outside"), 0o600); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(tmp, "src")
		dst := filepath.Join(tmp, "dst")
		if err := os.MkdirAll(src, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "ok.txt"), []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(src, "escape-link")); err != nil {
			t.Skipf("symlink creation unavailable: %v", err)
		}

		if err := syncAgyAuthDir(src, dst); err != nil {
			t.Fatalf("syncAgyAuthDir: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(dst, "escape-link")); !os.IsNotExist(err) {
			t.Fatalf("symlink inside source should have been skipped, got err=%v", err)
		}
		if got, err := os.ReadFile(filepath.Join(dst, "ok.txt")); err != nil || string(got) != "ok" {
			t.Fatalf("regular file not synced: %q err=%v", string(got), err)
		}

		// Symlinked root source must be rejected.
		linkRoot := filepath.Join(tmp, "src-link")
		if err := os.Symlink(src, linkRoot); err != nil {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		if err := syncAgyAuthDir(linkRoot, filepath.Join(tmp, "dst2")); err == nil {
			t.Fatal("expected symlink source root to be rejected")
		}
	})
}
