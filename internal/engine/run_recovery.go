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
				if m := findMember(rec.Topology, id); m != nil && m.RetiredAt != nil {
					snap.Status, snap.RetiredAt, snap.RetireReason = store.AgentStatusRetired, m.RetiredAt, m.RetireReason
					rec.Agents[id] = snap
					continue
				}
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
	// Store seeds the projection from checkpoint.json and applies only the
	// active suffix under one lock, even when rotation races a resume.
	boxes, err := st.RunUndeliveredInboxes(runID)
	if err != nil {
		return nil, err
	}
	res := make(map[string][]queuedMessage, len(boxes))
	for agent, box := range boxes {
		for _, raw := range box {
			var q queuedMessage
			if err = json.Unmarshal(raw, &q); err != nil {
				return nil, err
			}
			res[agent] = append(res[agent], q)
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
