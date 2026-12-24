package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"harness/internal/adapter"
	"harness/internal/store"
)

// SendUserMessage delivers a HIGH-priority human message to targetAgentID (defaults to entry)
// with optional immediate interruption of the target agent's current turn.
// If the run is already completed, stopped, failed, paused, or waiting_user on disk, SendUserMessage
// automatically wakes the team up with fresh round budgets while preserving all ProviderSessionIDs and board artifacts.
func (e *Engine) SendUserMessage(ctx context.Context, runID, targetAgentID, text string, interrupt bool) error {
	if !e.beginRunChange() {
		return ErrDraining
	}
	defer e.drain.changes.Done()

	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("user message must not be empty")
	}

	e.wakeMu.Lock()
	e.runsMu.Lock()
	rt, active := e.runs[runID]
	e.runsMu.Unlock()

	if active {
		rt.mu.Lock()
		exiting := rt.status.IsTerminal() ||
			rt.status == store.RunStatusPaused ||
			rt.status == store.RunStatusPausedQuota ||
			rt.status == store.RunStatusPausedInterrupted ||
			rt.status == store.RunStatusWaitingUser
		rt.mu.Unlock()
		if exiting {
			select {
			case <-rt.doneCh:
			case <-ctx.Done():
				e.wakeMu.Unlock()
				return ctx.Err()
			}
			active = false
			rt = nil
		}
	}

	if active {
		e.wakeMu.Unlock()
		return e.sendUserMessageActive(ctx, rt, runID, targetAgentID, text, interrupt)
	}

	// Inactive run on disk: wake up team preserving ProviderSessionIDs, metrics, and board artifacts.
	defer e.wakeMu.Unlock()

	rec, err := e.store.GetRun(runID)
	if err != nil {
		return err
	}
	team, ok := e.ws.GetTeam(rec.TeamID)
	if !ok {
		return fmt.Errorf("team %q not found", rec.TeamID)
	}
	team = runTeam(team, rec.Topology)

	target := strings.TrimSpace(targetAgentID)
	if target == "" {
		target = team.Entry
	}
	if _, exists := team.MemberByID(target); !exists {
		return fmt.Errorf("agent %q not found in run %q (team %q)", target, runID, team.ID)
	}

	prevStatus := rec.Status
	rec.ProfileSet = e.ws.EffectiveProfileSet(rec.ProfileSet)

	undelivered, err := reconstructUndeliveredInboxes(e.store, runID)
	if err != nil {
		return err
	}

	updatedRec, err := e.store.MutateRun(runID, func(r *store.RunRecord) error {
		r.AutoResumeOnBoot = false
		r.Status = store.RunStatusRunning
		r.PauseReason = ""
		r.CompletedAt = nil
		r.ProfileSet = rec.ProfileSet
		return nil
	})
	if err != nil {
		return err
	}

	budgets := effectiveRunBudgets(team, updatedRec)
	newRT, err := e.buildRunRuntime(ctx, updatedRec, team, budgets, undelivered)
	if err != nil {
		return err
	}
	newRT.isFollowUpRound = true
	newRT.peerSendsInRound = 0

	e.runsMu.Lock()
	e.runs[runID] = newRT
	e.runsMu.Unlock()

	e.caff.acquire()
	_, _ = e.store.AppendRunEvent(runID, "run_continued", "user", map[string]any{
		"by":              "user",
		"target_agent_id": target,
		"previous_status": prevStatus,
	})
	_, _ = e.store.AppendRunEvent(runID, "user_message", target, map[string]any{
		"to":        target,
		"text":      text,
		"interrupt": interrupt,
	})

	if err := newRT.enqueueMessage("user", target, "high", text, nil, false); err != nil {
		e.runsMu.Lock()
		delete(e.runs, runID)
		e.runsMu.Unlock()
		e.mcpSrv.UnregisterRun(runID)
		e.caff.release()
		newRT.closeDone()
		return err
	}

	newRT.startLoop()
	return nil
}

func (e *Engine) sendUserMessageActive(ctx context.Context, rt *runRuntime, runID, targetAgentID, text string, interrupt bool) error {
	target := strings.TrimSpace(targetAgentID)
	if target == "" {
		target = rt.entryID
	}

	// Reset unproductive pair counters on user intervention (§6.2).
	var pendingQ chan string
	var sessToInterrupt adapter.AgentSession
	statusResetToRunning := false

	rt.mu.Lock()
	ag, exists := rt.agents[target]
	if !exists || ag.draining {
		rt.mu.Unlock()
		return fmt.Errorf("agent %q not found in run %q", target, runID)
	}
	rt.pairCounts = make(map[string]int)
	rt.frozenPairs = make(map[string]bool)
	rt.idleNudges = 0

	allIdle := true
	for _, mID := range rt.memberOrder {
		mAg := rt.agents[mID]
		if mAg.inTurn || mAg.pendingQuestionCh != nil || len(rt.inboxes[mID]) > 0 {
			allIdle = false
			break
		}
	}

	wasWrappingOrCompleting := rt.wrappingUp || rt.pendingCompletion != nil
	if rt.cancelCompletionTimer != nil {
		rt.cancelCompletionTimer()
		rt.cancelCompletionTimer = nil
	}
	rt.pendingCompletion = nil
	if rt.wrappingUp {
		rt.wrappingUp = false
		rt.wrapupReason = ""
		rt.wrapupTurnsUsed = 0
	}
	if rt.status == store.RunStatusWrappingUp || rt.status == store.RunStatusWaitingUser {
		rt.status = store.RunStatusRunning
		statusResetToRunning = true
	}
	if allIdle || wasWrappingOrCompleting {
		rt.isFollowUpRound = true
		rt.peerSendsInRound = 0
		rt.roundBaseTurns = rt.totalTurns
		rt.roundBaseToolCalls = rt.totalToolCalls
		rt.priorWallTimeMs = rt.currentWallTimeMsLocked()
		rt.startedAt = time.Now()
	}

	if ag.pendingQuestionCh != nil {
		pendingQ = ag.pendingQuestionCh
	} else if interrupt && ag.inTurn && ag.session != nil {
		sessToInterrupt = ag.session
	}
	rt.mu.Unlock()

	if statusResetToRunning {
		_, _ = e.store.MutateRun(runID, func(r *store.RunRecord) error {
			r.AutoResumeOnBoot = false
			r.Status = store.RunStatusRunning
			r.PauseReason = ""
			return nil
		})
	}

	_, _ = e.store.AppendRunEvent(runID, "user_message", target, map[string]any{
		"to":        target,
		"text":      text,
		"interrupt": interrupt,
	})

	// If the target agent was blocked inside team_ask_user, fulfill its pending question directly!
	if pendingQ != nil {
		select {
		case pendingQ <- text:
			// Mark the question answered before the worker reacquires the
			// workspace, which may still be held by the calling chat.
			rt.mu.Lock()
			if ag.pendingQuestionCh == pendingQ {
				ag.pendingQuestionCh = nil
				if ag.inTurn {
					ag.status = store.AgentStatusThinking
				}
			}
			rt.mu.Unlock()
			rt.syncAgentToStore(ag)
			return nil
		default:
		}
	}

	if err := rt.enqueueMessage("user", target, "high", text, nil, false); err != nil {
		return err
	}
	if sessToInterrupt != nil {
		_ = sessToInterrupt.CancelTurn(ctx)
	}
	return nil
}
