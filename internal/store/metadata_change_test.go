package store

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestMetadataObserver(t *testing.T) {
	var changes []MetadataChange
	s, err := NewWithMetadataObserver(t.TempDir(), func(c MetadataChange) { changes = append(changes, c) })
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.CreateChat(ChatRecord{ID: "x"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRun(RunRecord{ID: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateChat(*c); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateRun(*r); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateChat("x", func(c *ChatRecord) error { c.TurnCount++; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRun("x", func(r *RunRecord) error { r.Metrics.TotalTurns++; return nil }); err != nil {
		t.Fatal(err)
	}
	// Aborted mutation and failed JSON serialization must not publish.
	abort := errors.New("abort")
	if _, err := s.MutateChat("x", func(*ChatRecord) error { return abort }); !errors.Is(err, abort) {
		t.Fatal(err)
	}
	r.CreatedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.UpdateRun(*r); err == nil {
		t.Fatal("expected invalid date")
	}
	if err := s.DeleteChat("x"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRun("x"); err != nil {
		t.Fatal(err)
	}
	chat := MetadataChange{Scope: "chat", ID: "x"}
	run := MetadataChange{Scope: "run", ID: "x"}
	want := []MetadataChange{chat, run, chat, run, chat, run, {Scope: "chat", ID: "x", Deleted: true}, {Scope: "run", ID: "x", Deleted: true}}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes %v, want %v", changes, want)
	}
}

func TestMetadataObserverDisabled(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(100, func() { s.notifyMetadata("run", "x", false) }); n != 0 {
		t.Fatalf("disabled hook allocated %v times", n)
	}
}
