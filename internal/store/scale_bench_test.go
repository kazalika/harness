package store

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const benchRunID = "run_20260101-000000_0123456789"

func benchmarkStore(b *testing.B) *Store {
	b.Helper()
	s, err := New(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := s.Close(); err != nil {
			b.Error(err)
		}
	})
	return s
}

// One operation is 500 turns across 25 agents, 10,000 writes and 1,000 critical events.
// Reopen outside the timer to check the persisted sequence independently.
func BenchmarkAppendRun10K(b *testing.B) {
	var agents [25]string
	for i := range agents {
		agents[i] = fmt.Sprintf("worker_%02d", i)
	}
	delta := map[string]string{"text": "hello"}
	start := map[string]any{"turn": 1}
	end := map[string]any{"stop": "end_turn"}
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		b.StopTimer()
		s := benchmarkStore(b)
		b.StartTimer()
		for i := 0; i < 10000; i++ {
			kind, payload := "text_delta", any(delta)
			switch pos := i % 20; {
			case pos == 0:
				kind, payload = "turn_started", start
			case pos < 10:
				kind = "thought_delta"
			case pos == 19:
				kind, payload = "turn_completed", end
			}
			ev, err := s.AppendRunEvent(benchRunID, kind, agents[i/20%len(agents)], payload)
			if err != nil || ev.Seq != int64(i+1) {
				b.Fatalf("append %d: got seq %d, err %v", i, ev.Seq, err)
			}
		}
		b.StopTimer()
		reopened, err := New(s.StateDir())
		if err != nil {
			b.Fatal(err)
		}
		events, err := reopened.ReadRunEvents(benchRunID, 0)
		if err != nil || len(events) != 10000 {
			b.Fatalf("reopen: got %d events, err %v", len(events), err)
		}
		for i, ev := range events {
			if ev.Seq != int64(i+1) {
				b.Fatalf("event %d: got seq %d", i, ev.Seq)
			}
		}
	}
}

// Generate the on-disk fixture directly so read benchmarks don't pay for
// thousands of syncs. Spread timestamps over 24 hours.
func seedBenchmarkJournal(b *testing.B, s *Store, count int) {
	b.Helper()
	if _, err := s.CreateRun(RunRecord{ID: benchRunID}); err != nil {
		b.Fatal(err)
	}
	f, err := os.Create(filepath.Join(s.RunDir(benchRunID), "events.jsonl"))
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	start := time.Unix(0, 0).UTC()
	for i := 0; i < count; i++ {
		ev := Event{
			Seq: int64(i + 1), Timestamp: start.Add(time.Duration(i) * 24 * time.Hour / time.Duration(count)),
			Scope: "run", TargetID: benchRunID, AgentID: fmt.Sprintf("worker_%02d", i/10%25),
			Type: "text_delta", Payload: json.RawMessage(`{"text":"hello"}`),
		}
		if i%10 == 9 {
			ev.Type, ev.Payload = "turn_completed", nil
		}
		if err := enc.Encode(ev); err != nil {
			b.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkJournal(b *testing.B) {
	for _, count := range []int{10000, 50000} {
		s := benchmarkStore(b)
		seedBenchmarkJournal(b, s, count)
		// Initialize once before measuring repeat reads from the same store.
		if _, err := s.ReadRunEvents(benchRunID, int64(count)); err != nil {
			b.Fatal(err)
		}
		for _, after := range []int{0, count - 100} {
			b.Run(fmt.Sprintf("Read%d/After%d", count, after), func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					events, err := s.ReadRunEvents(benchRunID, int64(after))
					if err != nil || len(events) != count-after || events[0].Seq != int64(after+1) || events[len(events)-1].Seq != int64(count) {
						b.Fatalf("after %d: got %d events, err %v", after, len(events), err)
					}
				}
			})
		}
		b.Run(fmt.Sprintf("Snapshot%d", count), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				rec, events, err := s.RunSnapshot(benchRunID)
				if err != nil || rec.ID != benchRunID || len(events) != count {
					b.Fatalf("snapshot: got %d events, err %v", len(events), err)
				}
			}
		})
	}
}

func BenchmarkLists(b *testing.B) {
	s := benchmarkStore(b)
	agents := make(map[string]AgentStateSnapshot)
	for i := 0; i < 25; i++ {
		id := fmt.Sprintf("worker_%02d", i)
		agents[id] = AgentStateSnapshot{AgentID: id, Backend: "mock", Model: "test", Status: AgentStatusIdle, TurnsCompleted: 10}
	}
	for i := 1; i <= 1000; i++ {
		id := fmt.Sprintf("sample_%04d", i)
		ts := time.Unix(int64(i), 0).UTC()
		if _, err := s.CreateRun(RunRecord{ID: id, CreatedAt: ts, Agents: agents, Status: RunStatusCompleted}); err != nil {
			b.Fatal(err)
		}
		if _, err := s.CreateChat(ChatRecord{ID: id, Title: "Benchmark", CreatedAt: ts, Backend: "mock", Model: "test", Pinned: i%10 == 0}); err != nil {
			b.Fatal(err)
		}
		if i != 500 && i != 1000 {
			continue
		}
		b.Run(fmt.Sprintf("Runs%d", i), func(b *testing.B) {
			b.ReportAllocs()
			for n := 0; n < b.N; n++ {
				runs, err := s.ListRuns()
				if err != nil || len(runs) != i || runs[0].ID != id || len(runs[0].Agents) != 25 {
					b.Fatalf("got %d runs, err %v", len(runs), err)
				}
			}
		})
		b.Run(fmt.Sprintf("Chats%d", i), func(b *testing.B) {
			b.ReportAllocs()
			for n := 0; n < b.N; n++ {
				chats, err := s.ListChats()
				if err != nil || len(chats) != i || !chats[0].Pinned || chats[i/10].Pinned {
					b.Fatalf("got %d chats, err %v", len(chats), err)
				}
			}
		})
	}
}

// Isolate the global SSE channel path from disk sync and HTTP framing.
// Drain fast channels synchronously, leaving the others full before timing.
func BenchmarkGlobalFanout(b *testing.B) {
	for _, stalled := range []int{0, 8} {
		b.Run(fmt.Sprintf("Fast24/Stalled%d", stalled), func(b *testing.B) {
			s := benchmarkStore(b)
			for i := 0; i < stalled; i++ {
				_, cancel := s.SubscribeAll()
				b.Cleanup(cancel)
			}
			for i := 0; i < subscriberBufferSize; i++ {
				s.publishGlobal(Event{Seq: int64(i + 1)})
			}
			var fast [24]<-chan Event
			for i := range fast {
				ch, cancel := s.SubscribeAll()
				b.Cleanup(cancel)
				fast[i] = ch
			}
			ev := Event{Scope: "run", TargetID: benchRunID, Type: "thought_delta", Payload: json.RawMessage(`{"text":"hello"}`)}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ev.Seq = int64(i + subscriberBufferSize + 1)
				s.publishGlobal(ev)
				for _, ch := range fast {
					select {
					case got := <-ch:
						if got.Seq != ev.Seq {
							b.Fatalf("got seq %d, want %d", got.Seq, ev.Seq)
						}
					default:
						b.Fatal("missed fast delivery")
					}
				}
			}
		})
	}
}

// BenchmarkLocalFanout includes the durable append. Recreate full queues
// before *every* overflow sample so a disconnect cannot shrink the workload.
// Fast24 alone measures steady state with only responsive subscribers.
func BenchmarkLocalFanout(b *testing.B) {
	for _, stalled := range []int{0, 8} {
		b.Run(fmt.Sprintf("Fast24/Full%d", stalled), func(b *testing.B) {
			s := benchmarkStore(b)
			j := s.runJournal(benchRunID)
			var fast [24]<-chan Event
			for i := range fast {
				_, ch, cancel, err := j.subscribe(0)
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(cancel)
				fast[i] = ch
			}
			detached := 0
			b.ReportAllocs()
			b.StopTimer()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				j.mu.Lock()
				// Seed queues directly to
				// avoid 256 additional durable appends per sample.
				for n := 0; n < stalled; n++ {
					ch := make(chan Event, subscriberBufferSize)
					for k := 0; k < cap(ch); k++ {
						ch <- Event{Seq: int64(k + 1)}
					}
					j.nextSubID++
					j.subs[j.nextSubID] = ch
				}
				j.mu.Unlock()
				b.StartTimer()
				ev, err := s.AppendRunEvent(benchRunID, "turn_completed", "worker", nil)
				b.StopTimer()
				if err != nil || ev.Seq != int64(i+1) {
					b.Fatalf("append %d: seq %d, err %v", i, ev.Seq, err)
				}
				for _, ch := range fast {
					select {
					case got := <-ch:
						if got.Seq != ev.Seq {
							b.Fatalf("got seq %d, want %d", got.Seq, ev.Seq)
						}
					default:
						b.Fatal("missed fast delivery")
					}
				}
				j.mu.Lock()
				detached += len(fast) + stalled - len(j.subs)
				for n := 0; n < stalled; n++ {
					delete(j.subs, j.nextSubID-uint64(n))
				}
				j.mu.Unlock()
			}
			b.ReportMetric(float64(detached)/float64(b.N), "detached/op")
		})
	}
}

// Time only deletion of 8 staged skills with 64 read-only files each.
func BenchmarkCleanup(b *testing.B) {
	for _, perm := range []os.FileMode{0o755, 0o555} {
		b.Run(fmt.Sprintf("%o", perm), func(b *testing.B) {
			root := filepath.Join(b.TempDir(), "run")
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				b.StopTimer()
				for i := 0; i < 8; i++ {
					dir := filepath.Join(root, fmt.Sprint(i))
					if err := os.MkdirAll(dir, 0o755); err != nil {
						b.Fatal(err)
					}
					for j := 0; j < 64; j++ {
						if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(j)), nil, 0o444); err != nil {
							b.Fatal(err)
						}
					}
					if err := os.Chmod(dir, perm); err != nil {
						b.Fatal(err)
					}
				}
				b.StartTimer()
				if err := removeAllForceWritable(root); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkSubscribeTail50K(b *testing.B) {
	s := benchmarkStore(b)
	seedBenchmarkJournal(b, s, 50000)
	if _, err := s.ReadRunEvents(benchRunID, 50000); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		replay, _, cancel, err := s.SubscribeRun(benchRunID, 49900)
		if err != nil {
			b.Fatal(err)
		}
		cancel()
		if len(replay) != 100 || replay[0].Seq != 49901 || replay[99].Seq != 50000 {
			b.Fatal("invalid tail replay")
		}
	}
}
