package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRenameWithRetry(t *testing.T) {
	errTransient := errors.New("sharing violation")
	errFatal := errors.New("not found")
	isRetryable := func(err error) bool {
		return errors.Is(err, errTransient)
	}

	t.Run("succeeds immediately", func(t *testing.T) {
		calls := 0
		sleeps := 0
		err := renameWithRetry(
			func(oldpath, newpath string) error {
				calls++
				return nil
			},
			isRetryable,
			windowsRenameMaxRetries,
			windowsRenameBackoff,
			func(time.Duration) { sleeps++ },
			"a", "b",
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 1 || sleeps != 0 {
			t.Fatalf("calls=%d sleeps=%d, want 1 and 0", calls, sleeps)
		}
	})

	t.Run("recovers after transient errors", func(t *testing.T) {
		calls := 0
		var slept []time.Duration
		err := renameWithRetry(
			func(oldpath, newpath string) error {
				calls++
				if calls <= 3 {
					return errTransient
				}
				return nil
			},
			isRetryable,
			windowsRenameMaxRetries,
			windowsRenameBackoff,
			func(d time.Duration) { slept = append(slept, d) },
			"a", "b",
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 4 || len(slept) != 3 {
			t.Fatalf("calls=%d slept=%v, want 4 calls and 3 sleeps", calls, slept)
		}
		for i, d := range slept {
			if d != windowsRenameBackoff {
				t.Fatalf("sleep[%d] = %v, want %v", i, d, windowsRenameBackoff)
			}
		}
	})

	t.Run("stops after max retries", func(t *testing.T) {
		calls := 0
		sleeps := 0
		err := renameWithRetry(
			func(oldpath, newpath string) error {
				calls++
				return errTransient
			},
			isRetryable,
			windowsRenameMaxRetries,
			windowsRenameBackoff,
			func(time.Duration) { sleeps++ },
			"a", "b",
		)
		if !errors.Is(err, errTransient) {
			t.Fatalf("got %v, want %v", err, errTransient)
		}
		if calls != windowsRenameMaxRetries+1 || sleeps != windowsRenameMaxRetries {
			t.Fatalf("calls=%d sleeps=%d, want %d and %d", calls, sleeps, windowsRenameMaxRetries+1, windowsRenameMaxRetries)
		}
	})

	t.Run("does not retry non-retryable error", func(t *testing.T) {
		calls := 0
		sleeps := 0
		err := renameWithRetry(
			func(oldpath, newpath string) error {
				calls++
				return errFatal
			},
			isRetryable,
			windowsRenameMaxRetries,
			windowsRenameBackoff,
			func(time.Duration) { sleeps++ },
			"a", "b",
		)
		if !errors.Is(err, errFatal) {
			t.Fatalf("got %v, want %v", err, errFatal)
		}
		if calls != 1 || sleeps != 0 {
			t.Fatalf("calls=%d sleeps=%d, want 1 and 0", calls, sleeps)
		}
	})

	t.Run("renameAtomic replaces destination", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.tmp")
		dst := filepath.Join(dir, "dst.json")
		if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := renameAtomic(src, dst); err != nil {
			t.Fatalf("renameAtomic: %v", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "new" {
			t.Fatalf("got %q, want %q", string(got), "new")
		}
	})
}
