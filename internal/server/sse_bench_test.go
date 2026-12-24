package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"harness/internal/store"
)

// Compare bursts of adjacent deltas with the low-compression case in
// which 25 agents interleave their output on every event.
func BenchmarkCompactEvents(b *testing.B) {
	for _, count := range []int{10000, 50000} {
		for _, burst := range []int{10, 1} {
			b.Run(fmt.Sprintf("Events%d/Burst%d", count, burst), func(b *testing.B) {
				events := make([]store.Event, count)
				for i := range events {
					kind := "text_delta"
					if i%20 < 10 {
						kind = "thought_delta"
					}
					events[i] = store.Event{
						Seq: int64(i + 1), AgentID: fmt.Sprintf("worker_%02d", i/burst%25),
						Type: kind, Payload: json.RawMessage(`{"text":"hello"}`),
					}
				}
				b.ReportAllocs()
				b.ResetTimer()
				for n := 0; n < b.N; n++ {
					out, last := compactEvents(events)
					if last != int64(count) || len(out) != count/burst || out[0].Seq != int64(burst) {
						b.Fatalf("got %d events, cursor %d", len(out), last)
					}
				}
			})
		}
	}
}

// Count flushes without retaining a growing history of frames or measuring
// socket latency. Channel backpressure is measured separately in store.
type benchSSEWriter struct {
	http.ResponseWriter
	flushes int
}

func (w *benchSSEWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *benchSSEWriter) Flush()                      { w.flushes++ }

func BenchmarkSSEFrames(b *testing.B) {
	for _, count := range []int{1, 32} {
		b.Run(fmt.Sprintf("Clients%d", count), func(b *testing.B) {
			writers := make([]benchSSEWriter, count)
			encoders := make([]*sseEncoder, count)
			for j := range encoders {
				encoders[j] = newSSEEncoder(&writers[j])
			}
			ev := store.Event{
				Timestamp: time.Unix(0, 0).UTC(), Scope: "run", TargetID: "run_20260101-000000_0123456789",
				AgentID: "worker_01", Type: "text_delta", Payload: json.RawMessage(`{"text":"hello"}`),
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ev.Seq = int64(i + 1)
				for j := range writers {
					if err := encoders[j].writeEvent(ev.Seq, ev); err != nil {
						b.Fatal(err)
					}
				}
			}
			b.StopTimer()
			for _, w := range writers {
				if w.flushes != b.N {
					b.Fatalf("got %d flushes, want %d", w.flushes, b.N)
				}
			}
		})
	}
}

// Exercise the complete replay loop with a deadline-capable writer. This
// includes connection setup and counts writes, without socket or timer I/O.
type benchReplayWriter struct {
	benchSSEWriter
	header    http.Header
	deadlines int
}

func (w *benchReplayWriter) Header() http.Header { return w.header }
func (w *benchReplayWriter) SetWriteDeadline(time.Time) error {
	w.deadlines++
	return nil
}

func BenchmarkSSEReplay256(b *testing.B) {
	s := &Server{bgCtx: context.Background(), heartbeatInterval: time.Minute}
	req := httptest.NewRequest("GET", "/events", nil)
	live := make(chan store.Event)
	close(live)
	replay := make([]store.Event, 256)
	for i := range replay {
		replay[i] = store.Event{Seq: int64(i + 1), Timestamp: time.Unix(0, 0).UTC(), Scope: "run",
			TargetID: "run_20260101-000000_0123456789", AgentID: "worker_01",
			Type: "text_delta", Payload: json.RawMessage(`{"text":"hello"}`)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := &benchReplayWriter{header: make(http.Header)}
		s.streamJournal(w, req, 0, replay, live)
		if w.flushes != 1+len(replay) || w.deadlines != 2*w.flushes {
			b.Fatalf("flushes=%d, deadlines=%d", w.flushes, w.deadlines)
		}
	}
}
