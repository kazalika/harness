package server

import (
	"bytes"
	"encoding/json"
	"fmt"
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

func prepareSSE(w http.ResponseWriter) (http.Flusher, bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported by response writer")
		return nil, false
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()
	return flusher, true
}

func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, id int64, ev store.Event) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(ev); err != nil {
		return err
	}
	jsonLine := bytes.TrimSpace(buf.Bytes())
	// Ensure single-line JSON for SSE data framing.
	jsonLine = bytes.ReplaceAll(jsonLine, []byte("\r\n"), []byte(" "))
	jsonLine = bytes.ReplaceAll(jsonLine, []byte("\n"), []byte(" "))

	if _, err := fmt.Fprintf(w, "id: %d\nevent: message\ndata: %s\n\n", id, jsonLine); err != nil {
		return err
	}
	flusher.Flush()
	return nil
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

	flusher, ok := prepareSSE(w)
	if !ok {
		return
	}

	lastSent := afterSeq
	for _, ev := range replay {
		if ev.Seq <= lastSent {
			continue
		}
		if err := writeSSEEvent(w, flusher, ev.Seq, ev); err != nil {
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
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev, open := <-liveCh:
			if !open {
				return
			}
			if ev.Seq <= lastSent {
				continue
			}
			if err := writeSSEEvent(w, flusher, ev.Seq, ev); err != nil {
				return
			}
			lastSent = ev.Seq
		}
	}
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

	flusher, ok := prepareSSE(w)
	if !ok {
		return
	}

	lastSent := afterSeq
	for _, ev := range replay {
		if ev.Seq <= lastSent {
			continue
		}
		if err := writeSSEEvent(w, flusher, ev.Seq, ev); err != nil {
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
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev, open := <-liveCh:
			if !open {
				return
			}
			if ev.Seq <= lastSent {
				continue
			}
			if err := writeSSEEvent(w, flusher, ev.Seq, ev); err != nil {
				return
			}
			lastSent = ev.Seq
		}
	}
}

func (s *Server) handleGlobalEventsSSE(w http.ResponseWriter, r *http.Request) {
	liveCh, cancelSub := s.eng.Store().SubscribeAll()
	defer cancelSub()

	flusher, ok := prepareSSE(w)
	if !ok {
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
			if writeSSEEvent(w, flusher, localSeq, store.Event{Type: "daemon_upgrade_status", Payload: payload}) != nil {
				return
			}
		case <-r.Context().Done():
			return
		case <-s.bgCtx.Done():
			return
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev, open := <-liveCh:
			if !open {
				return
			}
			localSeq++
			if err := writeSSEEvent(w, flusher, localSeq, ev); err != nil {
				return
			}
		}
	}
}
