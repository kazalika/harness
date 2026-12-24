package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"harness/internal/store"
)

type replayWriter struct {
	*httptest.ResponseRecorder
	deadline  time.Time
	unbounded bool
	cancel    context.CancelFunc
}

func (w *replayWriter) SetWriteDeadline(d time.Time) error { w.deadline = d; return nil }
func (w *replayWriter) Flush() {
	if !w.deadline.After(time.Now()) {
		w.unbounded = true
	}
	w.ResponseRecorder.Flush()
	if strings.Contains(w.Body.String(), "id: 3\n") {
		w.cancel()
	}
}

func TestSSEReplayDeadlineAndCancel(t *testing.T) {
	s := &Server{bgCtx: context.Background(), heartbeatInterval: time.Minute}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest("GET", "/events?after_seq=1", nil).WithContext(ctx)
	req.Header.Set("Last-Event-ID", "2")
	w := &replayWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	live := make(chan store.Event)
	close(live)
	s.streamJournal(w, req, parseAfterSeq(req), []store.Event{{Seq: 2}, {Seq: 3}, {Seq: 4}}, live)
	if w.unbounded || !w.deadline.IsZero() {
		t.Fatal("expected deadline around each flush")
	}
	if body := w.Body.String(); strings.Count(body, "id: ") != 1 || !strings.Contains(body, "id: 3\n") {
		t.Fatal(body)
	}
}

func TestSSEEncoderFrames(t *testing.T) {
	w := httptest.NewRecorder()
	enc := newSSEEncoder(w)
	ev := store.Event{Seq: 42, Type: "delta", Payload: []byte("{\r\n \"text\": \"<a>&\\n\\r\\nid: 5\"\n}")}
	if err := enc.writeEvent(123, ev); err != nil {
		t.Fatal(err)
	}
	want := "id: 123\nevent: message\ndata: " + `{"seq":42,"timestamp":"0001-01-01T00:00:00Z","type":"delta","payload":{"text":"<a>&\n\r\nid: 5"}}` + "\n\n"
	if got := w.Body.String(); got != want {
		t.Fatalf("frame = %q, want %q", got, want)
	}
	ev.Payload = []byte("{")
	if err := enc.writeEvent(124, ev); err == nil || w.Body.String() != want {
		t.Fatal("invalid payload must fail without sending partial frame")
	}
	ev.Payload = []byte(`"` + strings.Repeat("x", 128<<10) + `"`)
	if err := enc.writeEvent(125, ev); err != nil || enc.buf.Cap() > 64<<10 {
		t.Fatalf("oversized frame retained, cap=%d err=%v", enc.buf.Cap(), err)
	}
	w.Body.Reset()
	ev.Payload = nil
	if err := enc.writeEvent(1, ev); err != nil {
		t.Fatal(err)
	}
	want = "id: 1\nevent: message\ndata: " + `{"seq":42,"timestamp":"0001-01-01T00:00:00Z","type":"delta"}` + "\n\n"
	if got := w.Body.String(); got != want {
		t.Fatalf("frame after reuse = %q, want %q", got, want)
	}
}

type unsupportedDeadlineWriter struct {
	*httptest.ResponseRecorder
	probes int
	err    error
}

func (w *unsupportedDeadlineWriter) SetWriteDeadline(time.Time) error {
	w.probes++
	return w.err
}

func TestSSEProbeUnsupportedDeadlineOnce(t *testing.T) {
	w := &unsupportedDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), err: fmt.Errorf("deadline: %w", http.ErrNotSupported)}
	enc := newSSEEncoder(w)
	if !enc.prepare() || enc.writeEvent(1, store.Event{Seq: 1}) != nil || enc.writeFrame([]byte(": ping\n\n")) != nil || w.probes != 1 {
		t.Fatalf("probes=%d body=%q", w.probes, w.Body)
	}
	w.err = io.ErrClosedPipe
	w.Body.Reset()
	if newSSEEncoder(w).prepare() || w.probes != 2 || w.Body.Len() != 0 {
		t.Fatal("must fail closed on a real error")
	}
}
