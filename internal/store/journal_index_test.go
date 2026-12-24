package store

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestJournalIndexReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	var buf strings.Builder
	for i := 1; i <= 512; i++ {
		fmt.Fprintf(&buf, "\n{\"seq\":%d}\n", i*2)
	}
	if err := os.WriteFile(path, []byte(buf.String()), 0600); err != nil {
		t.Fatal(err)
	}
	j := newEventJournal(path, "run", "r", nil)
	t.Cleanup(func() {
		if err := j.retire(); err != nil {
			t.Error(err)
		}
	})
	if ev, err := j.append("last", "", nil); err != nil || ev.Seq != 1025 {
		t.Fatalf("%d %v", ev.Seq, err)
	}
	if len(j.index.points) != 5 || j.index.offset(1025) == 0 {
		t.Fatal("missing checkpoints")
	}
	for _, after := range []int64{0, 1, 257, 258, 259, 1023, 1024, 1025} {
		replay, _, cancel, err := j.subscribe(after)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		want := int(512 - after/2)
		if after < 1025 {
			want++
		}
		if len(replay) != want {
			t.Fatalf("after %d: got %d want %d", after, len(replay), want)
		}
		for i, ev := range replay {
			if ev.Seq != min(int64(1025), (after/2+int64(i)+1)*2) {
				t.Fatalf("after %d: seq %d", after, ev.Seq)
			}
		}
	}
	// Replacement invalidates offsets and the cached high water mark.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte("{\"seq\":9999}\n"+buf.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		// Windows requires closing the writer before replacement. Keep the cached
		// index intact so readAfter still has to detect the new file.
		j.mu.Lock()
		err := j.closeWriterLocked()
		j.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	events, err := j.readAfter(1023)
	if err != nil || len(events) != 2 || events[0].Seq != 9999 || events[1].Seq != 1024 || j.index.offset(1023) != 0 {
		t.Fatalf("fallback %v %v", events, err)
	}
	if ev, err := j.append("last", "", nil); err != nil || ev.Seq != 10000 {
		t.Fatalf("%d %v", ev.Seq, err)
	}
}
