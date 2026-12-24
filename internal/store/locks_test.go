package store

import (
	"errors"
	"fmt"
	"sync"
	"testing"
)

func TestRecordLocksReclaimed(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if _, _, err := s.RunSnapshot(fmt.Sprint(i)); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
	if len(s.runJournals)+len(s.recordLocks) != 0 {
		t.Fatalf("missing snapshots retained %d journals, %d locks", len(s.runJournals), len(s.recordLocks))
	}
	for _, del := range []func(string) error{s.DeleteChat, s.DeleteRun} {
		if err := del("absent"); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.recordLocks) != 0 {
		t.Fatal("delete retained locks")
	}
}

func TestRecordLockWaiters(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateChat(ChatRecord{ID: "c"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.MutateChat("c", func(r *ChatRecord) error { r.Title += "."; return nil })
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	c, err := s.GetChat("c")
	if err != nil || len(c.Title) != len("New Chat")+32 {
		t.Fatalf("lost update: %+v %v", c, err)
	}
	if len(s.recordLocks) != 0 {
		t.Fatal("retained locks")
	}
}
