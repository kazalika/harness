package engine

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestOppositeWorkspaceOrder(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	file := filepath.Join(b, "spec")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	paths, files, err := normalizeContext(a, []string{a, b, file, file})
	if err != nil || len(paths) != 2 || len(files) != 1 || !slices.Equal(contextDirs(a, paths, files), []string{canonicalPath(b)}) {
		t.Fatal(paths, files, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	l := NewWorkspaceLocker()
	done := make(chan error, 2)
	for _, roots := range [][]string{{a, b, a}, {b, a}} {
		go func() {
			for i := 0; i < 100; i++ {
				release, err := l.acquireRoots(ctx, roots, false)
				if err != nil {
					done <- err
					return
				}
				release()
			}
			done <- nil
		}()
	}
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("deadlock")
		}
	}
}
