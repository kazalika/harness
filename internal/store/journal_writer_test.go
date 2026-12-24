package store

import (
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

func TestJournalFlushBarriers(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.CreateRun(RunRecord{ID: "r"}); err != nil {
		t.Fatal(err)
	}
	j := s.runJournal("r")
	var seq int64
	appendEvent := func(kind string) {
		t.Helper()
		ev, err := j.append(kind, "", nil)
		seq++
		if err != nil || ev.Seq != seq {
			t.Fatalf("%s: %d %v", kind, ev.Seq, err)
		}
	}
	check := func(dirty bool) *os.File {
		t.Helper()
		j.mu.Lock()
		defer j.mu.Unlock()
		if (j.writer.flush != nil) != dirty || j.writer.asyncErr != nil {
			t.Fatalf("want dirty=%v, writer=%+v", dirty, j.writer)
		}
		return j.writer.file
	}
	for _, delta := range []string{"thought_delta", "text_delta", "usage_update"} {
		appendEvent(delta)
		f := check(true)
		if f == nil {
			t.Fatal("missing writer")
		}
		appendEvent("turn_completed")
		if check(false) != f {
			t.Fatal("writer replaced")
		}
	}
	for _, barrier := range []string{"read", "snapshot", "subscribe", "unknown", "close"} {
		appendEvent("text_delta")
		switch barrier {
		case "read":
			_, err = s.ReadRunEvents("r", seq)
		case "snapshot":
			_, _, err = s.RunSnapshot("r")
		case "subscribe":
			var cancel func()
			_, _, cancel, err = s.SubscribeRun("r", seq)
			if err == nil {
				cancel()
			}
		case "unknown":
			appendEvent("new_critical_type")
		case "close":
			err = s.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		check(false)
	}
	if check(false) != nil {
		t.Fatal("open after close")
	}
	appendEvent("text_delta")
	if err := s.DeleteRun("r"); err != nil {
		t.Fatal(err)
	}
	if check(false) != nil {
		t.Fatal("open after delete")
	}
	if _, err := j.append("test", "", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retired: %v", err)
	}
}

func TestJournalFailedBarrier(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j := s.chatJournal("c")
	for _, async := range []bool{false, true} {
		if _, err := j.append("text_delta", "", nil); err != nil {
			t.Fatal(err)
		}
		j.mu.Lock()
		err = j.writer.file.Close() // force Sync failure without dropping the written line
		j.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if async {
			waitJournal(t, j, func() bool { return j.writer.asyncErr != nil })
		}
		if _, err := j.append("turn_completed", "", nil); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("barrier error %v", err)
		}
		ev, err := j.append("resumed", "", nil)
		if err != nil || ev.Seq != j.index.count {
			t.Fatalf("resume: %d %v", ev.Seq, err)
		}
		got, err := j.readAfter(0)
		if err != nil || len(got) != int(ev.Seq) || got[len(got)-2].Type != "text_delta" {
			t.Fatalf("unexpected write after barrier failure: %v %v", got, err)
		}
	}
}

func waitJournal(t *testing.T, j *eventJournal, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		j.mu.Lock()
		ok := ready()
		j.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("journal timer did not fire")
}

func TestJournalTimerAndIdleClose(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j := s.chatJournal("c")
	if _, err := j.append("usage_update", "", nil); err != nil {
		t.Fatal(err)
	}
	waitJournal(t, j, func() bool { return j.writer.flush == nil })
	j.mu.Lock()
	j.writer.lastWrite = time.Now().Add(-journalIdleTimeout)
	j.writer.idle.Reset(time.Millisecond)
	j.mu.Unlock()
	waitJournal(t, j, func() bool { return j.writer.file == nil })
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestJournalConcurrentCloseAndAppend(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 100; n++ {
				if _, err := s.AppendRunEvent("r", "text_delta", "", nil); err != nil {
					t.Error(err)
					return
				}
				if n%10 == 0 {
					if err := s.Close(); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(s.StateDir())
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.ReadRunEvents("r", 0)
	if err != nil || len(got) != 400 {
		t.Fatalf("read %d: %v", len(got), err)
	}
	for i, ev := range got {
		if ev.Seq != int64(i+1) {
			t.Fatalf("index %d: seq %d", i, ev.Seq)
		}
	}
}
