package store

import "testing"

func TestOverflowFinalEventReplay(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, slow, cancel, err := s.SubscribeRun("r", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	_, fast, stop, err := s.SubscribeRun("r", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for i := 1; i <= subscriberBufferSize+1; i++ {
		kind := "text_delta"
		if i > subscriberBufferSize {
			kind = "run_completed"
		}
		if _, err := s.AppendRunEvent("r", kind, "", nil); err != nil {
			t.Fatal(err)
		}
		select {
		case ev := <-fast:
			if ev.Seq != int64(i) {
				t.Fatalf("fast: %d", ev.Seq)
			}
		default:
			t.Fatal("fast reader missed event")
		}
	}
	for i := 1; i <= subscriberBufferSize; i++ {
		if ev := <-slow; ev.Seq != int64(i) {
			t.Fatalf("slow: %d", ev.Seq)
		}
	}
	select {
	case _, ok := <-slow:
		if ok {
			t.Fatal("overflow stayed connected")
		}
	default:
		t.Fatal("lost final event without disconnect")
	}
	cancel()
	replay, _, stop2, err := s.SubscribeRun("r", subscriberBufferSize)
	if err != nil {
		t.Fatal(err)
	}
	defer stop2()
	if len(replay) != 1 || replay[0].Type != "run_completed" || replay[0].Seq != subscriberBufferSize+1 {
		t.Fatalf("replay %v", replay)
	}
}
