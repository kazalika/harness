package server

import (
	"net/http"
	"strings"
)

func (s *Server) handleSendChatMessage(w http.ResponseWriter, r *http.Request) {
	chatID := r.PathValue("id")
	if _, err := s.eng.Store().GetChat(chatID); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	var req struct {
		Text      string `json:"text"`
		Message   string `json:"message"`
		MessageID string `json:"message_id"`
		Interrupt bool   `json:"interrupt"`
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		text = strings.TrimSpace(req.Message)
	}
	if text == "" {
		writeJSONError(w, http.StatusBadRequest, "text must not be empty")
		return
	}

	receipt, err := s.eng.EnqueueChatMessage(chatID, text, req.MessageID, req.Interrupt)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, receipt)
}

func (s *Server) handleEditChatQueue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.eng.Store().GetChat(id); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	q, err := s.eng.EditChatQueue(id, r.PathValue("msgID"), r.Method == http.MethodPost)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"queued_messages": q})
}
