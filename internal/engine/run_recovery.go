package engine

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	"harness/internal/store"
)

// ReconcileInterruptedRuns performs Event-Sourced Crash Recovery on daemon startup (§6.3 ARCHITECTURE.md).
// It scans persisted runs that were left active when the daemon exited, verifies pending message queues
// (`message_queued - message_delivered`) from events.jsonl, and transitions them to `paused_interrupted`.
func (e *Engine) ReconcileInterruptedRuns(_ context.Context) ([]store.RunRecord, error) {
	runs, err := e.store.ListRuns()
	if err != nil {
		return nil, err
	}

	var recovered []store.RunRecord
	for _, r := range runs {
		if r.Status.IsTerminal() || r.Status == store.RunStatusPaused || r.Status == store.RunStatusPausedQuota || r.Status == store.RunStatusPausedInterrupted {
			continue
		}

		e.runsMu.Lock()
		_, isLive := e.runs[r.ID]
		e.runsMu.Unlock()
		if isLive {
			continue
		}

		undelivered, rErr := reconstructUndeliveredInboxes(e.store, r.ID)
		if rErr != nil {
			continue
		}
		pendingCount := countMessages(undelivered)
		if r.Status == store.RunStatusWaitingUser && pendingCount == 0 {
			continue
		}

		updated, uErr := e.store.MutateRun(r.ID, func(rec *store.RunRecord) error {
			rec.Status = store.RunStatusPausedInterrupted
			rec.PauseReason = "daemon_restarted"
			for id, snap := range rec.Agents {
				snap.CurrentTool = ""
				if snap.ProviderSessionID != "" {
					snap.Status = store.AgentStatusHibernated
				} else {
					snap.Status = store.AgentStatusIdle
				}
				rec.Agents[id] = snap
			}
			return nil
		})
		if uErr != nil {
			continue
		}

		_, _ = e.store.AppendRunEvent(r.ID, "run_interrupted_recovered", "system", map[string]any{
			"undelivered_messages": pendingCount,
		})
		recovered = append(recovered, *updated)
	}
	return recovered, nil
}

// ReconstructUndeliveredMessages returns the pending undelivered inbox per agent from events.jsonl (`queued - delivered`).
func ReconstructUndeliveredMessages(st *store.Store, runID string) (map[string][]queuedMessage, error) {
	return reconstructUndeliveredInboxes(st, runID)
}

func reconstructUndeliveredInboxes(st *store.Store, runID string) (map[string][]queuedMessage, error) {
	events, err := st.ReadRunEvents(runID, 0)
	if err != nil {
		return nil, err
	}

	var queuedOrder []queuedMessage
	deliveredSet := make(map[string]bool)

	for _, ev := range events {
		switch ev.Type {
		case "message_queued":
			var q queuedMessage
			if json.Unmarshal(ev.Payload, &q) == nil && q.MessageID != "" {
				queuedOrder = append(queuedOrder, q)
			}
		case "run_wrapping_up":
			var wrap struct {
				Entry string `json:"discard_workers_except"`
			}
			if json.Unmarshal(ev.Payload, &wrap) == nil && wrap.Entry != "" {
				keep := queuedOrder[:0]
				for _, q := range queuedOrder {
					if q.To == wrap.Entry && !deliveredSet[q.MessageID] {
						keep = append(keep, q)
					}
				}
				queuedOrder = keep
				clear(deliveredSet)
			}
		case "message_delivered":
			var d struct {
				MessageIDs []string `json:"message_ids"`
			}
			if json.Unmarshal(ev.Payload, &d) == nil {
				for _, id := range d.MessageIDs {
					deliveredSet[id] = true
				}
			}
		}
	}

	res := make(map[string][]queuedMessage)
	for _, q := range queuedOrder {
		if !deliveredSet[q.MessageID] {
			res[q.To] = append(res[q.To], q)
		}
	}
	// Preserve priority order (high before normal) within each agent's recovered inbox.
	for agentID, box := range res {
		sort.SliceStable(box, func(i, j int) bool {
			pi := box[i].Priority == "high"
			pj := box[j].Priority == "high"
			if pi != pj {
				return pi
			}
			return false
		})
		res[agentID] = box
	}
	return res, nil
}

func countMessages(boxes map[string][]queuedMessage) int {
	n := 0
	for _, b := range boxes {
		n += len(b)
	}
	return n
}

func IsContextCancel(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
