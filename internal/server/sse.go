package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"harness/internal/store"
)

func parseAfterSeq(r *http.Request) int64 {
	var after int64
	if rawHeader := strings.TrimSpace(r.Header.Get("Last-Event-ID")); rawHeader != "" {
		if v, err := strconv.ParseInt(rawHeader, 10, 64); err == nil && v > after {
			after = v
		}
	}
	if rawQuery := strings.TrimSpace(r.URL.Query().Get("after_seq")); rawQuery != "" {
		if v, err := strconv.ParseInt(rawQuery, 10, 64); err == nil && v > after {
			after = v
		}
	}
	return after
}

// Bound each write including Flush. Clear deadlines between frames so
// even a long idle heartbeat interval cannot time out a healthy stream.
func (e *sseEncoder) writeFrame(frame []byte) error {
	// The connected frame probes support once, including wrapped writers.
	if !e.noDeadline {
		if err := e.ctl.SetWriteDeadline(time.Now().Add(15 * time.Second)); err == nil {
			defer e.ctl.SetWriteDeadline(time.Time{})
		} else if errors.Is(err, http.ErrNotSupported) {
			e.noDeadline = true
		} else {
			return err
		}
	}
	if _, err := e.w.Write(frame); err != nil {
		return err
	}
	return e.ctl.Flush()
}

func (e *sseEncoder) prepare() bool {
	w := e.w
	if _, ok := w.(http.Flusher); !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported by response writer")
		return false
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	return e.writeFrame([]byte(": connected\n\n")) == nil
}

// One encoder per connection, used only by its streaming goroutine.
type sseEncoder struct {
	w          http.ResponseWriter
	ctl        *http.ResponseController
	noDeadline bool
	buf        bytes.Buffer
	json       *json.Encoder
}

func newSSEEncoder(w http.ResponseWriter) *sseEncoder {
	e := &sseEncoder{w: w, ctl: http.NewResponseController(w)}
	e.json = json.NewEncoder(&e.buf)
	e.json.SetEscapeHTML(false)
	return e
}

func (e *sseEncoder) writeEvent(id int64, ev store.Event) error {
	e.buf.Reset()
	e.buf.WriteString("id: ")
	e.buf.Write(strconv.AppendInt(e.buf.AvailableBuffer(), id, 10))
	e.buf.WriteString("\nevent: message\ndata: ")
	// Encode emits one compact JSON line (including RawMessage) and its LF.
	if err := e.json.Encode(ev); err != nil {
		return err
	}
	e.buf.WriteByte('\n')
	err := e.writeFrame(e.buf.Bytes())
	// Avoid pinning a large one-off payload for the rest of an idle stream.
	if e.buf.Cap() > 64<<10 {
		e.buf = bytes.Buffer{}
	}
	return err
}

func (s *Server) handleChatEventsSSE(w http.ResponseWriter, r *http.Request) {
	chatID := r.PathValue("id")
	if _, err := s.eng.Store().GetChat(chatID); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}

	afterSeq := parseAfterSeq(r)
	replay, liveCh, cancelSub, err := s.eng.Store().SubscribeChat(chatID, afterSeq)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	defer cancelSub()

	s.streamJournal(w, r, afterSeq, replay, liveCh)
}

func (s *Server) handleRunEventsSSE(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	if _, err := s.eng.Store().GetRun(runID); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}

	afterSeq := parseAfterSeq(r)
	replay, liveCh, cancelSub, err := s.eng.Store().SubscribeRun(runID, afterSeq)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	defer cancelSub()

	s.streamJournal(w, r, afterSeq, replay, liveCh)
}

func (s *Server) streamJournal(w http.ResponseWriter, r *http.Request, afterSeq int64, replay []store.Event, liveCh <-chan store.Event) {
	enc := newSSEEncoder(w)
	if !enc.prepare() {
		return
	}

	lastSent := afterSeq
	for _, ev := range replay {
		if r.Context().Err() != nil || s.bgCtx.Err() != nil {
			return
		}
		if ev.Seq <= lastSent {
			continue
		}
		if err := enc.writeEvent(ev.Seq, ev); err != nil {
			return
		}
		lastSent = ev.Seq
	}

	ticker := time.NewTicker(s.heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.bgCtx.Done():
			return
		case <-ticker.C:
			if err := enc.writeFrame([]byte(": ping\n\n")); err != nil {
				return
			}

		case ev, open := <-liveCh:
			if !open {
				return
			}
			if ev.Seq <= lastSent {
				continue
			}
			if err := enc.writeEvent(ev.Seq, ev); err != nil {
				return
			}
			lastSent = ev.Seq
		}
	}
}

func (s *Server) handleGlobalEventsSSE(w http.ResponseWriter, r *http.Request) {
	liveCh, cancelSub := s.eng.Store().SubscribeAll()
	defer cancelSub()

	enc := newSSEEncoder(w)
	if !enc.prepare() {
		return
	}

	ticker := time.NewTicker(s.heartbeatInterval)
	defer ticker.Stop()

	var localSeq int64
	s.up.mu.Lock()
	changed := s.up.changed
	s.up.mu.Unlock()
	for {
		select {
		case <-changed:
			s.up.mu.Lock()
			changed = s.up.changed
			st := s.up.status
			s.up.mu.Unlock()
			st.Actors = s.eng.ActiveTurns()
			st.Active = len(st.Actors)
			payload, _ := json.Marshal(map[string]any{
				"boot_id": st.Boot, "build_id": st.Build, "version": st.Version,
				"upgrade_state": st.Phase, "upgrade_error": st.Error,
				"actors": st.Actors, "active_turns": st.Active,
			})
			localSeq++
			if enc.writeEvent(localSeq, store.Event{Type: "daemon_upgrade_status", Payload: payload}) != nil {
				return
			}
		case <-r.Context().Done():
			return
		case <-s.bgCtx.Done():
			return
		case <-ticker.C:
			if err := enc.writeFrame([]byte(": ping\n\n")); err != nil {
				return
			}

		case ev, open := <-liveCh:
			if !open {
				return
			}
			localSeq++
			if err := enc.writeEvent(localSeq, ev); err != nil {
				return
			}
		}
	}
}
