package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"harness/internal/adapter"
	"harness/internal/engine"
)

func (s *Server) handleListCLIs(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	providers := s.eng.InspectCLIs(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"providers": providers,
	})
}

func (s *Server) handleUpdateCLI(w http.ResponseWriter, r *http.Request) {
	backend := strings.ToLower(strings.TrimSpace(r.PathValue("backend")))
	if backend != "agy" && backend != "codex" {
		writeJSONError(w, http.StatusBadRequest, "unsupported backend: expected 'agy' or 'codex'")
		return
	}
	if s.eng.Draining() {
		writeJSONError(w, http.StatusServiceUnavailable, engine.ErrDraining.Error())
		return
	}

	preCtx, preCancel := context.WithTimeout(r.Context(), 10*time.Second)
	handle, err := s.eng.BeginCLIUpdate(preCtx, backend)
	preCancel()
	if err != nil {
		var busyErr *engine.CLIUpdateBusyError
		var blockedErr *engine.CLIUpdateBlockedError
		switch {
		case errors.Is(err, engine.ErrInvalidCLIBackend):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, engine.ErrDraining):
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, engine.ErrCLIUpdateInProgress):
			writeJSONError(w, http.StatusConflict, err.Error())
		case errors.As(err, &busyErr):
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":        busyErr.Error(),
				"active_turns": busyErr.ActiveTurns,
				"actors":       busyErr.Actors,
			})
		case errors.As(err, &blockedErr):
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":        blockedErr.Error(),
				"origin":       blockedErr.Info.Origin,
				"upgrade_hint": blockedErr.Info.UpgradeHint,
				"info":         blockedErr.Info,
			})
		default:
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	defer handle.Release()

	enc := newSSEEncoder(w)
	if !enc.prepare() {
		return
	}

	// Tie subprocess lifetime to server background lifecycle with a bounded timeout
	// so closing a browser tab mid-upgrade never leaves a half-updated binary on disk.
	updateCtx, cancelUpdate := context.WithTimeout(s.bgCtx, adapter.DefaultCLIUpdateTimeout)
	defer cancelUpdate()

	var writeMu sync.Mutex
	clientGone := false
	sendNamed := func(eventName string, payload any) {
		writeMu.Lock()
		defer writeMu.Unlock()
		if clientGone || r.Context().Err() != nil {
			clientGone = true
			return
		}
		if err := enc.writeNamedEvent(eventName, payload); err != nil {
			clientGone = true
		}
	}

	res, runErr := handle.Run(updateCtx, func(line string) {
		sendNamed("log", map[string]string{"line": line})
	})
	if runErr != nil {
		sendNamed("error", map[string]string{"error": runErr.Error()})
		return
	}

	// Broadcast global catalog refresh so every connected tab reloads Doctor + Models immediately.
	s.eng.Store().PublishGlobalEvent("catalog_updated", map[string]any{
		"reason":  "cli_updated",
		"backend": backend,
		"version": res.Info.CurrentVersion,
	})

	sendNamed("done", map[string]any{
		"ok":                  true,
		"backend":             backend,
		"info":                res.Info,
		"doctor":              res.Doctor,
		"models":              res.Models,
		"hibernated_sessions": res.HibernatedSessions,
	})
}

func (e *sseEncoder) writeNamedEvent(eventName string, payload any) error {
	e.buf.Reset()
	e.buf.WriteString("event: ")
	e.buf.WriteString(eventName)
	e.buf.WriteString("\ndata: ")
	if err := e.json.Encode(payload); err != nil {
		return err
	}
	e.buf.WriteByte('\n')
	err := e.writeFrame(e.buf.Bytes())
	if e.buf.Cap() > 64<<10 {
		e.buf = bytes.Buffer{}
	}
	return err
}
