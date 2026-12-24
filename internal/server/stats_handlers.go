package server

import (
	"errors"
	"net/http"

	"harness/internal/config"
	"harness/internal/store"
)

func writeStats(w http.ResponseWriter, data any, err error) {
	switch {
	case errors.Is(err, store.ErrStatsRange):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "statistics unavailable")
	default:
		writeJSON(w, http.StatusOK, data)
	}
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	data, err := s.eng.Store().Stats(r.URL.Query().Get("range"))
	writeStats(w, data, err)
}

func (s *Server) handleInsights(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	data, err := s.eng.ModelInsights(r.Context(), q.Get("range"), q.Get("backend"), q.Get("role_tag"))
	writeStats(w, data, err)
}

func (s *Server) handleModelNote(w http.ResponseWriter, r *http.Request) {
	var note config.ModelNote
	if err := decodeJSONBody(w, r, &note, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := s.eng.UpsertModelNote(note)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, saved)
}
