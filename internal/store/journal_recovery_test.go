package store

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

// Model every possible byte prefix of an interrupted final append, including
// a complete record missing only its newline. A resume cursor can fall in a gap.
func TestJournalReplayAfterInterruptedAppend(t *testing.T) {
	const prefix = "{\"seq\":1}\n{\"seq\":4,\"type\":\"message_queued\"}\n"
	const last = `{"seq":7,"type":"message_delivered","payload":{"text":"да"}}` + "\n"
	path := filepath.Join(t.TempDir(), "events.jsonl")
	for cut := 0; cut <= len(last); cut++ {
		if err := os.WriteFile(path, []byte(prefix+last[:cut]), 0600); err != nil {
			t.Fatal(err)
		}
		j := newEventJournal(path, "run", "recovery", nil)
		replay, live, cancel, err := j.subscribe(2)
		if err != nil {
			t.Fatalf("cut %d: subscribe: %v", cut, err)
		}
		wantFile, next := prefix, int64(5)
		if cut >= len(last)-1 {
			wantFile, next = prefix+last, 8
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != wantFile {
			t.Fatalf("cut %d: repaired bytes %q, want %q, err %v", cut, data, wantFile, err)
		}
		if len(replay) == 0 || replay[0].Seq != 4 || replay[0].Type != "message_queued" {
			t.Fatalf("cut %d: missing queued event: %+v", cut, replay)
		}
		if next == 8 {
			if len(replay) != 2 || replay[1].Seq != 7 || replay[1].Type != "message_delivered" {
				t.Fatalf("cut %d: bad delivery replay: %+v", cut, replay)
			}
		} else if len(replay) != 1 {
			t.Fatalf("cut %d: unexpected replay: %+v", cut, replay)
		}
		ev, err := j.append("resumed", "worker", nil)
		if closeErr := j.retire(); closeErr != nil {
			t.Fatal(closeErr)
		}
		cancel()
		if err != nil || ev.Seq != next {
			t.Fatalf("cut %d: append seq %d, want %d, err %v", cut, ev.Seq, next, err)
		}
		if len(live) != 1 {
			t.Fatalf("cut %d: got %d live events, want 1", cut, len(live))
		}
		if got := <-live; got.Seq != next || got.Type != "resumed" {
			t.Fatalf("cut %d: unexpected live event: %+v", cut, got)
		}
	}
}

func TestJournalPreservesCorruption(t *testing.T) {
	for _, suffix := range []string{"broken\n{\"seq\":3}\n", "{\"seq\":\n", "{\"seq\":0}", "bad", "{\"seq\":2}garbage", "{}\n"} {
		path := filepath.Join(t.TempDir(), "events.jsonl")
		data := "{\"seq\":1}\n" + suffix
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		j := newEventJournal(path, "run", "r", nil)
		if _, err := j.append("test", "", nil); err == nil || !strings.Contains(err.Error(), "offset 10") {
			t.Errorf("%q: append: %v", suffix, err)
		}
		if _, err := j.readAfterLocked(0); err == nil {
			t.Errorf("%q: snapshot accepted corrupt journal", suffix)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != data {
			t.Errorf("journal changed: %q: %v", got, err)
		}
	}
}

func TestJournalRescanAfterUncertainAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	j := newEventJournal(path, "run", "r", nil)
	t.Cleanup(func() {
		if err := j.retire(); err != nil {
			t.Error(err)
		}
	})
	_, live, cancel, err := j.subscribe(0)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := os.WriteFile(path, []byte("{\"seq\":1}\n{\"seq\":"), 0600); err != nil {
		t.Fatal(err)
	}
	j.invalidateLocked()
	if _, ok := <-live; ok {
		t.Fatal("subscriber left connected across a gap")
	}
	ev, err := j.append("test", "", nil)
	if err != nil || ev.Seq != 2 {
		t.Fatalf("seq %d: %v", ev.Seq, err)
	}
}

func TestJournalReadFailureIsNotEOF(t *testing.T) {
	const data = "{\"seq\":1}\n{\"seq\":"
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	reader := io.MultiReader(strings.NewReader(data), iotest.ErrReader(io.ErrUnexpectedEOF))
	if err := scanJournal(reader, 0, f, func(Event, int64) {}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != data {
		t.Fatalf("truncated after I/O error: %q %v", got, err)
	}
}
