package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"harness/internal/adapter"
	"harness/internal/store"
)

const chatQueueLimit = 64

type ChatMessageReceipt struct {
	ChatID         string                    `json:"chat_id"`
	MessageID      string                    `json:"message_id"`
	Status         string                    `json:"status"`
	Position       int                       `json:"position"`
	QueuedMessages []store.QueuedChatMessage `json:"queued_messages"`
}

// Synchronous engine callers use the same executor as the HTTP API.
type chatWaiter struct {
	ctx    context.Context
	done   chan struct{}
	result *adapter.TurnResult
	err    error
}

func (rt *chatRuntime) complete(id string, res *adapter.TurnResult, err error) {
	if w := rt.waiters[id]; w != nil {
		delete(rt.waiters, id)
		w.result, w.err = res, err
		close(w.done)
	}
}

func (e *Engine) SendChatMessage(ctx context.Context, chatID, text string) (*adapter.TurnResult, error) {
	w := &chatWaiter{ctx: ctx, done: make(chan struct{})}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	receipt, err := e.enqueueChatMessage(chatID, text, "", false, w)
	if err != nil {
		return nil, err
	}
	select {
	case <-w.done:
	case <-ctx.Done():
		// Remove a waiting prompt. If already claimed, its parent context
		// cancels the turn and we wait for workspace and ticket cleanup.
		if _, err := e.EditChatQueue(chatID, receipt.MessageID, false); err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, ErrDraining) {
			return nil, err
		}
		<-w.done
	}
	return w.result, w.err
}

func (e *Engine) EnqueueChatMessage(chatID, text, id string, interrupt bool) (ChatMessageReceipt, error) {
	return e.enqueueChatMessage(chatID, text, id, interrupt, nil)
}

func (e *Engine) enqueueChatMessage(chatID, text, id string, interrupt bool, waiter *chatWaiter) (ChatMessageReceipt, error) {
	if id == "" {
		id = store.NewID("msg")
	}
	msg := store.QueuedChatMessage{MessageID: id, Text: strings.TrimSpace(text), QueuedAt: time.Now().UTC()}
	out := ChatMessageReceipt{ChatID: chatID, MessageID: id, Status: "queued"}
	if msg.Text == "" {
		return out, fmt.Errorf("chat message must not be empty")
	}
	if err := msg.ValidateID(); err != nil {
		return out, err
	}
	if !e.beginRunChange() {
		return out, ErrDraining
	}
	defer e.drain.changes.Done()
	rt := e.getOrCreateChatRuntime(chatID)
	rt.queueMu.Lock()
	defer rt.queueMu.Unlock()
	if rt.deleting {
		return out, store.ErrNotFound
	}
	chat, err := e.store.GetChat(chatID)
	if err != nil {
		return out, err
	}
	q := chat.QueuedMessages
	out.QueuedMessages = append([]store.QueuedChatMessage{}, q...)
	if rt.activeID == id || slices.Contains(chat.RecentMessageIDs, id) {
		out.Status = "started"
		return out, nil
	}
	size := len(msg.Text)
	for i, m := range q {
		size += len(m.Text)
		if m.MessageID == id {
			out.Position = i + 1
			return out, nil
		}
	}
	if len(q) >= chatQueueLimit || size > 8<<20 {
		return out, fmt.Errorf("chat queue full")
	}
	if interrupt {
		q = slices.Insert(q, 0, msg)
		out.Position = 1
	} else {
		q = append(q, msg)
		out.Position = len(q)
	}
	if _, err = e.store.MutateChat(chatID, func(c *store.ChatRecord) error {
		c.QueuedMessages = q
		return nil
	}); err != nil {
		return out, err
	}
	if waiter != nil {
		if rt.waiters == nil {
			rt.waiters = make(map[string]*chatWaiter)
		}
		rt.waiters[id] = waiter
	}
	e.queueEvent(chatID, "chat_message_queued", q, map[string]any{
		"message_id": id, "text": msg.Text, "queued_at": msg.QueuedAt, "position": out.Position,
	})
	if interrupt {
		rt.interrupt("interrupted")
	}
	out.QueuedMessages = q
	if e.startChatExecutor(chatID, rt, true) {
		out.Position--
		out.QueuedMessages = q[1:]
		if out.Position == 0 {
			out.Status = "started"
		}
	}
	return out, nil
}

// Queue snapshots in the journal carry bounded previews. The durable FIFO and
// HTTP snapshots always contain complete prompts.
func (e *Engine) queueEvent(chatID, kind string, q []store.QueuedChatMessage, p map[string]any) {
	view := make([]store.QueuedChatMessage, len(q))
	copy(view, q)
	for i, m := range view {
		for offset := range m.Text {
			if offset >= 256 {
				view[i].Text = m.Text[:offset] + "…"
				break
			}
		}
	}
	p["queued_messages"] = view
	if _, err := e.store.AppendChatEvent(chatID, kind, "system", p); err != nil {
		log.Printf("chat %s: %s: %v", chatID, kind, err)
	}
}

func (e *Engine) EditChatQueue(chatID, id string, promote bool) ([]store.QueuedChatMessage, error) {
	if !e.beginRunChange() {
		return nil, ErrDraining
	}
	defer e.drain.changes.Done()
	rt := e.getOrCreateChatRuntime(chatID)
	rt.queueMu.Lock()
	defer rt.queueMu.Unlock()
	if rt.deleting {
		return nil, store.ErrNotFound
	}
	chat, err := e.store.MutateChat(chatID, func(c *store.ChatRecord) error {
		for i, m := range c.QueuedMessages {
			if m.MessageID != id {
				continue
			}
			q := slices.Delete(c.QueuedMessages, i, i+1)
			if promote {
				q = slices.Insert(q, 0, m)
			} else {
				rememberMessage(c, id)
			}
			c.QueuedMessages = q
			return nil
		}
		return fmt.Errorf("%w: queued message %q", store.ErrNotFound, id)
	})
	if err != nil {
		return nil, err
	}
	q := chat.QueuedMessages
	if promote {
		e.queueEvent(chatID, "chat_message_promoted", q, map[string]any{"message_id": id})
		rt.interrupt("interrupted")
		if e.startChatExecutor(chatID, rt, true) {
			q = q[1:]
		}
	} else {
		e.queueEvent(chatID, "chat_message_cancelled", q, map[string]any{"message_id": id, "reason": "removed_from_queue"})
		rt.complete(id, nil, context.Canceled)
	}
	return q, nil
}

// Keep retries idempotent even if the provider answered before the HTTP retry.
func rememberMessage(c *store.ChatRecord, id string) {
	c.RecentMessageIDs = append(c.RecentMessageIDs, id)
	if len(c.RecentMessageIDs) > chatQueueLimit {
		c.RecentMessageIDs = c.RecentMessageIDs[1:]
	}
}

// Read the cursor and queue under the same lock so reconnecting SSE clients
// cannot skip a transition racing the initial GET.
func (e *Engine) ChatSnapshot(chatID string) (*store.ChatRecord, []store.Event, string, error) {
	if _, err := e.store.GetChat(chatID); err != nil {
		return nil, nil, "", err
	}
	rt := e.getOrCreateChatRuntime(chatID)
	rt.queueMu.Lock()
	defer rt.queueMu.Unlock()
	c, err := e.store.GetChat(chatID)
	if err != nil {
		return nil, nil, "", err
	}
	events, err := e.store.ReadChatEvents(chatID, 0)
	return c, events, rt.activeID, err
}

type chatTurn struct {
	ctx      context.Context
	finish   func()
	id, text string
	human    bool
}

// Called with queueMu held. Claim a first human turn before acknowledging it
// so a following Stop also covers startup. Reactive batches wait for turnMu.
func (e *Engine) startChatExecutor(chatID string, rt *chatRuntime, human bool) bool {
	if rt.executorDone != nil {
		return false
	}
	e.chatsMu.Lock()
	if e.lifetime.Err() != nil || rt.deleting {
		e.chatsMu.Unlock()
		for id := range rt.waiters {
			rt.complete(id, nil, ErrDraining)
		}
		return false
	}
	e.wakeupWG.Add(1)
	e.chatsMu.Unlock()
	rt.executorDone = make(chan struct{})
	var first *chatTurn
	if human {
		first = e.nextChatTurn(chatID, rt)
		if first == nil {
			e.wakeupWG.Done()
			return false
		}
	}
	go e.executeChatQueue(chatID, rt, first)
	return first != nil
}

func (e *Engine) nextChatTurn(chatID string, rt *chatRuntime) *chatTurn {
	turn, err := e.claimChatTurn(chatID, rt)
	if turn != nil {
		return turn
	}
	close(rt.executorDone)
	rt.executorDone = nil
	if err != nil && !rt.deleting && !errors.Is(err, ErrDraining) && e.lifetime.Err() == nil {
		log.Printf("chat %s: claim: %v", chatID, err)
	}
	for id := range rt.waiters {
		rt.complete(id, nil, err)
	}
	return nil
}

// The file-backed queue is the single source of truth. Admission precedes
// removal, so a drain between turns leaves all waiting prompts on disk.
func (e *Engine) claimChatTurn(chatID string, rt *chatRuntime) (*chatTurn, error) {
	if rt.deleting {
		return nil, store.ErrNotFound
	}
	if e.lifetime.Err() != nil || e.Draining() {
		return nil, ErrDraining
	}
	c, err := e.store.GetChat(chatID)
	if err != nil {
		return nil, err
	}
	t := &chatTurn{human: len(c.QueuedMessages) > 0}
	parent := e.lifetime
	if t.human {
		msg := c.QueuedMessages[0]
		t.id, t.text = msg.MessageID, msg.Text
		if w := rt.waiters[t.id]; w != nil {
			parent = w.ctx
		}
	} else {
		rt.mu.Lock()
		batch := rt.pendingNotifications
		limited := rt.autoWakeupsSinceUser >= 8
		rt.pendingNotifications = nil
		rt.mu.Unlock()
		if len(batch) == 0 {
			return nil, nil
		}
		if limited {
			_, err := e.store.AppendChatEvent(chatID, "system_notice", "system", map[string]string{"text": "После 8 автоматических ходов Куратор ждёт сообщения пользователя."})
			return nil, err
		}
		data, err := json.Marshal(batch)
		if err != nil {
			return nil, err
		}
		t.id = store.NewID("wake")
		t.text = "[Уведомление Harness о запущенных командах]\n" + string(data)
	}
	t.ctx, t.finish, err = e.admit(parent, chatID)
	if err != nil {
		return nil, err
	}
	if t.human {
		c, err = e.store.MutateChat(chatID, func(rec *store.ChatRecord) error {
			if len(rec.QueuedMessages) == 0 || rec.QueuedMessages[0].MessageID != t.id {
				return fmt.Errorf("queue changed during claim")
			}
			rec.QueuedMessages = rec.QueuedMessages[1:]
			rememberMessage(rec, t.id)
			return nil
		})
		if err != nil {
			t.finish()
			return nil, err
		}
		rt.autoWakeupsSinceUser = 0
	} else {
		rt.autoWakeupsSinceUser++
	}
	rt.activeID = t.id
	rt.mu.Lock()
	rt.turnID++
	rt.cancelReason = ""
	t.ctx, rt.cancelTurn = context.WithCancel(t.ctx)
	rt.mu.Unlock()
	e.queueEvent(chatID, "chat_message_started", c.QueuedMessages, map[string]any{"message_id": t.id, "reactive": !t.human})
	return t, nil
}

func (e *Engine) executeChatQueue(chatID string, rt *chatRuntime, t *chatTurn) {
	defer e.wakeupWG.Done()
	rt.turnMu.Lock()
	defer rt.turnMu.Unlock()
	if t == nil {
		rt.queueMu.Lock()
		t = e.nextChatTurn(chatID, rt)
		rt.queueMu.Unlock()
	}
	for t != nil {
		start := time.Now()
		res, meta, err := e.runChatTurnLocked(t.ctx, rt, chatID, t.id, t.text, t.human)
		rt.queueMu.Lock()
		rt.mu.Lock()
		rt.cancelTurn = nil
		reason := rt.cancelReason
		rt.mu.Unlock()
		p := map[string]any{"message_id": t.id, "duration_ms": time.Since(start).Milliseconds(), "usage": nil}
		if meta.Backend != "" {
			p["backend"] = meta.Backend
		}
		if meta.Model != "" {
			p["model"] = meta.Model
		}
		if meta.Effort != "" {
			p["effort"] = meta.Effort
		}
		if meta.PersonaID != "" {
			p["persona_id"] = meta.PersonaID
		}
		if res != nil {
			p["usage"], p["tool_calls_count"], p["duration_ms"] = res.Usage, res.ToolCallsCount, res.DurationMs
		}
		kind := "assistant_message"
		switch {
		case reason != "":
			kind = "turn_cancelled"
			p["reason"] = reason
			err = context.Canceled
		case err != nil:
			kind = "turn_failed"
			p["error"] = err.Error()
		default:
			p["text"], p["stop_reason"] = res.Text, res.StopReason
		}
		if _, writeErr := e.store.AppendChatEvent(chatID, kind, "assistant", p); writeErr != nil {
			log.Printf("chat %s: %s: %v", chatID, kind, writeErr)
			if err == nil {
				err = writeErr
			}
		}
		rt.activeID = ""
		t.finish()
		rt.complete(t.id, res, err)
		t = e.nextChatTurn(chatID, rt)
		rt.queueMu.Unlock()
	}
}

// DeleteChat stops dispatch before cancellation so the executor cannot start
// the next prompt or recreate the journal after its directory is removed.
func (e *Engine) DeleteChat(chatID string) error {
	rt := e.getOrCreateChatRuntime(chatID)
	rt.queueMu.Lock()
	rt.deleting = true
	rt.interrupt("user_cancelled")
	done := rt.executorDone
	rt.queueMu.Unlock()
	if done != nil {
		<-done
	}
	rt.turnMu.Lock()
	defer rt.turnMu.Unlock()
	rt.queueMu.Lock()
	defer rt.queueMu.Unlock()
	rt.closeSession()
	rt.revokeChatToken(e)
	if err := e.store.DeleteChat(chatID); err != nil {
		rt.deleting = false
		return err
	}
	return nil
}
