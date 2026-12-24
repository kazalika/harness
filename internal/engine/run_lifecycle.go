package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"harness/internal/adapter"
	"harness/internal/store"
)

func (rt *runRuntime) handleCompleteRun(agentID, status, summary string, recommendedArtifacts []string) error {
	var otherSessionsToCancel []adapter.AgentSession
	callerInTurn := false

	rt.mu.Lock()
	if rt.status.IsTerminal() {
		rt.mu.Unlock()
		return nil
	}
	if ag := rt.agents[agentID]; ag != nil {
		callerInTurn = ag.inTurn
		if ag.currentObs != nil {
			ag.currentObs.calledCompleteRun = true
		}
	}
	if !callerInTurn {
		rt.mu.Unlock()
		rt.finalizeRun(store.RunStatusCompleted, status, summary, recommendedArtifacts)
		return nil
	}

	alreadyPending := rt.pendingCompletion != nil
	rt.pendingCompletion = &pendingRunCompletion{
		agentID:              agentID,
		status:               status,
		summary:              summary,
		recommendedArtifacts: append([]string(nil), recommendedArtifacts...),
	}
	for id, ag := range rt.agents {
		rt.inboxes[id] = nil
		if id != agentID && ag.inTurn && ag.session != nil {
			otherSessionsToCancel = append(otherSessionsToCancel, ag.session)
		}
	}
	if !alreadyPending {
		grace := rt.engine.completionGracePeriod
		if grace <= 0 {
			grace = 5 * time.Second
		}
		timer := time.AfterFunc(grace, func() {
			rt.mu.Lock()
			pc := rt.pendingCompletion
			if pc == nil || rt.status.IsTerminal() {
				rt.mu.Unlock()
				return
			}
			// Let the caller persist the last streamed usage and turn_completed
			// before it finalizes the run. Closing the session here races that write.
			var cancel context.CancelFunc
			if ag := rt.agents[pc.agentID]; ag != nil && ag.currentObs != nil {
				cancel = ag.currentObs.cancel
			}
			rt.mu.Unlock()
			if cancel != nil {
				cancel()
			} else {
				rt.finalizeRun(store.RunStatusCompleted, pc.status, pc.summary, pc.recommendedArtifacts)
			}
		})
		rt.cancelCompletionTimer = func() {
			timer.Stop()
		}
	}
	rt.mu.Unlock()

	for _, s := range otherSessionsToCancel {
		go func(sess adapter.AgentSession) {
			_ = sess.CancelTurn(context.Background())
		}(s)
	}
	return nil
}

func (rt *runRuntime) parkWaitingUser(actorID string) {
	var sessionsToClose []adapter.AgentSession
	type hibEvent struct {
		agentID string
		sid     string
	}
	var hibEvents []hibEvent
	var cancelLoop context.CancelFunc

	rt.mu.Lock()
	if rt.status.IsTerminal() {
		rt.mu.Unlock()
		return
	}
	if rt.cancelCompletionTimer != nil {
		rt.cancelCompletionTimer()
		rt.cancelCompletionTimer = nil
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = rt.entryID
	}
	var lastOut string
	if ag := rt.agents[actorID]; ag != nil {
		lastOut = ag.lastOutput
	}
	rt.status = store.RunStatusWaitingUser
	cancelLoop = rt.cancelLoop
	for _, id := range rt.memberOrder {
		ag := rt.agents[id]
		wasLive := ag.session != nil
		if sess := ag.detachSessionLocked(); sess != nil {
			sessionsToClose = append(sessionsToClose, sess)
		}
		ag.currentTool = ""
		if ag.providerSessionID != "" {
			ag.status = store.AgentStatusHibernated
			if wasLive {
				hibEvents = append(hibEvents, hibEvent{agentID: ag.id, sid: ag.providerSessionID})
			}
		} else {
			ag.status = store.AgentStatusIdle
		}
	}
	wallMs := rt.currentWallTimeMsLocked()
	agentSnaps := rt.snapshotAllAgentsLocked()
	rt.mu.Unlock()

	for _, s := range sessionsToClose {
		_ = s.Close()
	}
	rt.engine.mcpSrv.UnregisterRun(rt.runID)

	for _, h := range hibEvents {
		_, _ = rt.engine.store.AppendRunEvent(rt.runID, "agent_hibernated", h.agentID, map[string]string{
			"provider_session_id": h.sid,
			"reason":              "waiting_user",
		})
	}

	_, _ = rt.engine.store.MutateRun(rt.runID, func(r *store.RunRecord) error {
		r.Status = store.RunStatusWaitingUser
		r.PauseReason = ""
		r.Metrics.WallTimeMs = wallMs
		mergeAgentSnapshots(r, agentSnaps)
		return nil
	})

	_, _ = rt.engine.store.AppendRunEvent(rt.runID, "run_waiting_user", actorID, nil)
	rt.notifyCurator(CuratorNotification{Event: "run_waiting_user", Status: string(store.RunStatusWaitingUser), AgentID: actorID, Summary: truncateRunes(lastOut, 600)})

	if cancelLoop != nil {
		cancelLoop()
	}
}

func (rt *runRuntime) finalizeRun(finalStatus store.RunStatus, completionStatus, summary string, recommendedArtifacts []string) {
	var sessionsToClose []adapter.AgentSession
	var cancelLoop context.CancelFunc

	rt.mu.Lock()
	if rt.status.IsTerminal() {
		rt.mu.Unlock()
		return
	}
	if rt.cancelCompletionTimer != nil {
		rt.cancelCompletionTimer()
		rt.cancelCompletionTimer = nil
	}
	rt.status = finalStatus
	cancelLoop = rt.cancelLoop
	for _, ag := range rt.agents {
		if sess := ag.detachSessionLocked(); sess != nil {
			sessionsToClose = append(sessionsToClose, sess)
		}
		ag.currentTool = ""
		ag.status = store.AgentStatusIdle
	}
	wallMs := rt.currentWallTimeMsLocked()
	agentSnaps := rt.snapshotAllAgentsLocked()
	rt.mu.Unlock()

	for _, s := range sessionsToClose {
		_ = s.Close()
	}
	rt.engine.mcpSrv.UnregisterRun(rt.runID)

	now := time.Now().UTC()
	_, _ = rt.engine.store.MutateRun(rt.runID, func(r *store.RunRecord) error {
		r.Status = finalStatus
		r.PauseReason = ""
		r.CompletionStatus = completionStatus
		r.FinalSummary = summary
		if len(recommendedArtifacts) > 0 {
			r.RecommendedArtifacts = append([]string(nil), recommendedArtifacts...)
		}
		r.CompletedAt = &now
		r.Metrics.WallTimeMs = wallMs
		mergeAgentSnapshots(r, agentSnaps)
		return nil
	})

	eventType := "run_completed"
	if finalStatus == store.RunStatusFailed {
		eventType = "run_failed"
	} else if finalStatus == store.RunStatusStopped {
		eventType = "run_stopped"
	}
	_, _ = rt.engine.store.AppendRunEvent(rt.runID, eventType, rt.entryID, map[string]any{
		"status":                finalStatus,
		"completion_status":     completionStatus,
		"summary":               summary,
		"recommended_artifacts": recommendedArtifacts,
	})
	rt.notifyCurator(CuratorNotification{Event: eventType, Status: string(finalStatus), Summary: summary, RecommendedArtifacts: recommendedArtifacts})

	if cancelLoop != nil {
		cancelLoop()
	}
}

// --- Public Team Run Control Methods on Engine ---

// WaitForRun blocks until runID finishes, pauses, or ctx is cancelled, then returns the latest RunRecord.
func (e *Engine) WaitForRun(ctx context.Context, runID string) (*store.RunRecord, error) {
	e.runsMu.Lock()
	rt, active := e.runs[runID]
	e.runsMu.Unlock()

	if active {
		select {
		case <-rt.doneCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return e.store.GetRun(runID)
}

// PauseRun pauses a running Team Run, closing live processes while preserving ProviderSessionIDs and queued messages.
func (e *Engine) PauseRun(_ context.Context, runID string) (*store.RunRecord, error) {
	return e.pauseRunWithStatus(runID, store.RunStatusPaused, "user_paused")
}

func (e *Engine) pauseRunWithStatus(runID string, pauseStatus store.RunStatus, reason string) (*store.RunRecord, error) {
	rt, err := e.getActiveRun(runID)
	if err != nil {
		return e.store.GetRun(runID)
	}

	var sessions []adapter.AgentSession
	var cancelLoop context.CancelFunc

	rt.mu.Lock()
	if reason == "upgrade" && rt.status != store.RunStatusRunning && rt.status != store.RunStatusWrappingUp {
		rt.mu.Unlock()
		return e.store.GetRun(runID)
	}
	if pauseStatus == store.RunStatusPausedQuota {
		if rt.status != store.RunStatusRunning || rt.pendingCompletion != nil {
			rt.mu.Unlock()
			return e.store.GetRun(runID)
		}
		rt.quotaPauseReason = reason
	}
	if rt.cancelCompletionTimer != nil {
		rt.cancelCompletionTimer()
		rt.cancelCompletionTimer = nil
	}
	rt.status = pauseStatus
	cancelLoop = rt.cancelLoop
	for _, ag := range rt.agents {
		if sess := ag.detachSessionLocked(); sess != nil {
			sessions = append(sessions, sess)
		}
		ag.currentTool = ""
		if ag.providerSessionID != "" {
			ag.status = store.AgentStatusHibernated
		} else {
			ag.status = store.AgentStatusIdle
		}
	}
	wallMs := rt.currentWallTimeMsLocked()
	agentSnaps := rt.snapshotAllAgentsLocked()
	rt.mu.Unlock()

	for _, s := range sessions {
		_ = s.Close()
	}
	e.mcpSrv.UnregisterRun(runID)

	rec, err := e.store.MutateRun(runID, func(r *store.RunRecord) error {
		r.AutoResumeOnBoot = reason == "upgrade"
		r.Status = pauseStatus
		r.PauseReason = reason
		r.Metrics.WallTimeMs = wallMs
		mergeAgentSnapshots(r, agentSnaps)
		return nil
	})
	_, _ = e.store.AppendRunEvent(runID, "run_paused", "system", map[string]string{
		"status": string(pauseStatus),
		"reason": reason,
	})
	if cancelLoop != nil {
		cancelLoop()
	}
	// Quota checks run inside turnWg. Waiting for doneCh there would
	// deadlock the scheduler, which waits for this turn before closing it.
	if pauseStatus != store.RunStatusPausedQuota {
		<-rt.doneCh
		if err == nil {
			return e.store.GetRun(runID)
		}
	}
	return rec, err
}

// ResumeRun resumes a paused, crash-interrupted, waiting_user, stopped, or failed Team Run,
// recovering undelivered inbox messages from events.jsonl and supporting cross-provider ProfileSet switching via ContextHydrator.
func (e *Engine) ResumeRun(ctx context.Context, runID string, profileSetOverride string) (*store.RunRecord, error) {
	if !e.beginRunChange() {
		return nil, ErrDraining
	}
	defer e.drain.changes.Done()

	e.wakeMu.Lock()
	defer e.wakeMu.Unlock()

	e.runsMu.Lock()
	if _, already := e.runs[runID]; already {
		e.runsMu.Unlock()
		return e.store.GetRun(runID)
	}
	e.runsMu.Unlock()

	rec, err := e.store.GetRun(runID)
	if err != nil {
		return nil, err
	}
	if rec.Status == store.RunStatusCompleted {
		return nil, fmt.Errorf("run %q is already completed; send a follow-up message or new task via SendUserMessage", runID)
	}

	team, ok := e.ws.GetTeam(rec.TeamID)
	if !ok {
		return nil, fmt.Errorf("team %q not found", rec.TeamID)
	}

	if strings.TrimSpace(profileSetOverride) != "" {
		rec.ProfileSet = strings.TrimSpace(profileSetOverride)
	} else {
		rec.ProfileSet = e.ws.EffectiveProfileSet(rec.ProfileSet)
	}

	undelivered, err := reconstructUndeliveredInboxes(e.store, runID)
	if err != nil {
		return nil, err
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
		return nil, err
	}

	budgets := effectiveRunBudgets(team, updatedRec)
	rt, err := e.buildRunRuntime(ctx, updatedRec, team, budgets, undelivered)
	if err != nil {
		return nil, err
	}

	e.runsMu.Lock()
	e.runs[runID] = rt
	e.runsMu.Unlock()

	e.caff.acquire()
	_, _ = e.store.AppendRunEvent(runID, "run_resumed", "system", map[string]any{
		"profile_set":          updatedRec.ProfileSet,
		"recovered_queue_size": countMessages(undelivered),
	})

	// If no messages were left pending before pause/crash, wake entry to continue coordination.
	if countMessages(undelivered) == 0 {
		_ = rt.enqueueMessage("system", rt.entryID, "high", "Run resumed. Review board artifacts and continue executing the goal.", nil, true)
	}

	rt.startLoop()
	return e.store.GetRun(runID)
}

// WrapUpNow immediately cancels secondary workers and transitions runID into the protected wrap-up reserve for entry.
func (e *Engine) WrapUpNow(_ context.Context, runID string) error {
	rt, err := e.getActiveRun(runID)
	if err != nil {
		return err
	}
	rt.triggerWrapUp("user_requested_wrap_up")
	return nil
}

// StopRun immediately terminates all active worker processes and marks runID as stopped.
func (e *Engine) StopRun(_ context.Context, runID string) error {
	rt, err := e.getActiveRun(runID)
	if err != nil {
		// If already inactive on disk, ensure status is marked stopped if not terminal.
		rec, gErr := e.store.GetRun(runID)
		if gErr != nil {
			return gErr
		}
		if !rec.Status.IsTerminal() {
			_, err = e.store.MutateRun(runID, func(r *store.RunRecord) error {
				r.Status = store.RunStatusStopped
				return nil
			})
			if err == nil && rec.OrchestratedByChat {
				e.notifyCuratorChat(rec.SourceChatID, CuratorNotification{RunID: rec.ID, TeamID: rec.TeamID, TeamName: rec.TeamName, Event: "run_stopped", Status: string(store.RunStatusStopped)})
			}
			return err
		}
		return nil
	}
	rt.finalizeRun(store.RunStatusStopped, "stopped_by_user", "Run stopped.", nil)
	<-rt.doneCh
	return nil
}
