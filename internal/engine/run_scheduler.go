package engine

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/store"
)

func (rt *runRuntime) wake() {
	select {
	case rt.notifyCh <- struct{}{}:
	default:
	}
}

func (rt *runRuntime) startLoop() {
	loopCtx, cancel := context.WithCancel(context.Background())
	rt.mu.Lock()
	rt.cancelLoop = cancel
	rt.mu.Unlock()

	go rt.schedulerLoop(loopCtx)
}

func (rt *runRuntime) closeDone() {
	rt.doneOnce.Do(func() {
		close(rt.doneCh)
	})
}

func (rt *runRuntime) schedulerLoop(ctx context.Context) {
	defer func() {
		rt.turnWg.Wait()
		for _, id := range rt.memberOrder {
			rt.engine.unlockStagedSkills(filepath.Join(rt.engine.store.RunDir(rt.runID), "agents", id, "skills"))
		}
		rt.engine.caff.release()
		rt.engine.runsMu.Lock()
		if cur, ok := rt.engine.runs[rt.runID]; ok && cur == rt {
			delete(rt.engine.runs, rt.runID)
		}
		rt.engine.runsMu.Unlock()
		// A curator can resume immediately after notification. The previous
		// runtime must no longer be registered as active at that point.
		rt.mu.Lock()
		reason, paused := rt.quotaPauseReason, rt.status == store.RunStatusPausedQuota
		rt.mu.Unlock()
		if paused {
			rt.notifyCurator(CuratorNotification{Event: "run_paused_quota", Status: string(store.RunStatusPausedQuota), Summary: reason})
		}
		rt.closeDone()
	}()

	wallDur, _ := rt.budgets.MaxWallDuration()
	wrapDur, _ := rt.budgets.WrapupReserveDuration()

	var wrapTimerCh <-chan time.Time
	var hardTimerCh <-chan time.Time
	if wallDur > 0 {
		hardTimer := time.NewTimer(wallDur)
		defer hardTimer.Stop()
		hardTimerCh = hardTimer.C

		if wrapDur > 0 && wrapDur < wallDur {
			wrapTimer := time.NewTimer(wallDur - wrapDur)
			defer wrapTimer.Stop()
			wrapTimerCh = wrapTimer.C
		}
	}

	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		if rt.stepDispatch(ctx) {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-rt.notifyCh:
		case <-ticker.C:
		case <-wrapTimerCh:
			wrapTimerCh = nil
			rt.triggerWrapUp("wall_time_reserve_reached")
		case <-hardTimerCh:
			hardTimerCh = nil
			if rt.stopCondition == config.StopTimer && !rt.isWrappingUp() && rt.budgets.WrapupReserveTurns > 0 {
				rt.triggerWrapUp("timer_completed")
			} else {
				rt.finalizeRun(store.RunStatusCompleted, "timer_elapsed", "Max wall time reached.", nil)
				return
			}
		}
	}
}

func (rt *runRuntime) isWrappingUp() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.wrappingUp
}

func (rt *runRuntime) isTerminalOrCompleting() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.status.IsTerminal() ||
		rt.status == store.RunStatusPaused ||
		rt.status == store.RunStatusPausedQuota ||
		rt.status == store.RunStatusPausedInterrupted ||
		rt.status == store.RunStatusWaitingUser ||
		rt.pendingCompletion != nil
}

const (
	maxBatchMessages = 16
	maxBatchRunes    = 48000
)

// The queue already has priority/FIFO order. Admit an oversized first
// message alone so the head of the queue can always make progress.
func claimBatch(box []queuedMessage) ([]queuedMessage, []queuedMessage) {
	n, runes := 0, 0
	for n < len(box) && n < maxBatchMessages {
		runes += utf8.RuneCountInString(box[n].Summary)
		for _, ref := range box[n].ArtifactRefs {
			runes += utf8.RuneCountInString(ref)
		}
		if n > 0 && runes > maxBatchRunes {
			break
		}
		n++
	}
	if n == len(box) {
		return box, nil
	}
	return box[:n:n], box[n:]
}

// stepDispatch inspects queues and budgets, spawns eligible turn goroutines, and returns true if the run loop should exit.
func (rt *runRuntime) stepDispatch(ctx context.Context) bool {
	gate := &rt.engine.drain.dispatch
	gate.RLock()
	defer gate.RUnlock()
	if rt.engine.Draining() {
		return false
	}
	rt.mu.Lock()
	if rt.status.IsTerminal() ||
		rt.status == store.RunStatusPaused ||
		rt.status == store.RunStatusPausedQuota ||
		rt.status == store.RunStatusPausedInterrupted ||
		rt.status == store.RunStatusWaitingUser {
		rt.mu.Unlock()
		return true
	}
	if rt.pendingCompletion != nil || rt.wrapupPending {
		rt.mu.Unlock()
		return false
	}

	coalesce := rt.engine.coalesceWindow
	now := time.Now()

	pendingMessages := 0
	waitingOrDraining := false

	for _, id := range rt.memberOrder {
		ag := rt.agents[id]
		if ag.draining {
			waitingOrDraining = true
			continue
		}
		if ag.status == store.AgentStatusWaitingApproval || ag.status == store.AgentStatusWaitingUser {
			waitingOrDraining = true
		}

		box := rt.inboxes[id]
		if len(box) == 0 {
			continue
		}
		if rt.wrappingUp && id != rt.entryID {
			continue
		}
		pendingMessages += len(box)
		if ag.inTurn {
			continue
		}

		hasHigh := false
		oldest := box[0].QueuedAt
		for _, m := range box {
			if m.Priority == "high" {
				hasHigh = true
			}
			if m.QueuedAt.Before(oldest) {
				oldest = m.QueuedAt
			}
		}
		if !hasHigh && coalesce > 0 && now.Sub(oldest) < coalesce {
			continue
		}

		// Budget gate check before claiming batch!
		if !rt.wrappingUp {
			if reason := rt.workingBudgetExhaustedLocked(); reason != "" {
				// Let already reserved turns complete or release their budget.
				if rt.activeTurns > 0 && reason == "turn_budget_reached" {
					break
				}
				rt.mu.Unlock()
				rt.triggerWrapUp(reason)
				return false
			}
		} else {
			// Protected wrapup_reserve exclusively for entry!
			reserveLimit := rt.budgets.WrapupReserveTurns
			if reserveLimit <= 0 {
				reserveLimit = 1
			}
			if rt.wrapupTurnsUsed >= reserveLimit {
				lastSummary := ag.lastOutput
				if strings.TrimSpace(lastSummary) == "" {
					lastSummary = fmt.Sprintf("Wrap-up reserve exhausted (%s).", rt.wrapupReason)
				}
				rt.mu.Unlock()
				rt.finalizeRun(store.RunStatusCompleted, "wrapup_reserve_exhausted", lastSummary, nil)
				return true
			}
		}

		backendName := ""
		if ag.resolved != nil {
			backendName = ag.resolved.Backend
		}
		releaseBackend, ok := rt.engine.tryAcquireBackendTurn(backendName)
		if !ok {
			continue
		}

		turnCtx, finish, err := rt.engine.admit(ctx, "@"+id)
		if err != nil {
			releaseBackend()
			rt.mu.Unlock()
			return false
		}
		reserve := rt.wrappingUp
		if reserve {
			rt.wrapupTurnsUsed++
		}
		box, rt.inboxes[id] = claimBatch(box)
		turnCtx, ag.turnCancel = context.WithCancel(turnCtx)
		ag.turnDone = make(chan struct{})
		ag.inTurn = true
		rt.activeTurns++
		pendingMessages -= len(box)
		rt.turnWg.Add(1)
		go func() {
			defer finish()
			defer releaseBackend()
			rt.executeAgentTurn(turnCtx, ag, box, reserve)
		}()
	}

	// Detect complete team silence when nobody is running, waiting on human, or queued.
	shouldNudgeEntry := false
	shouldAutoFinishIdle := false
	shouldWaitUser := false
	lastEntryOut := ""
	waitActorID := rt.entryID
	if rt.activeTurns == 0 && pendingMessages == 0 && !waitingOrDraining && !rt.status.IsTerminal() {
		if entryAg := rt.agents[rt.entryID]; entryAg != nil {
			lastEntryOut = entryAg.lastOutput
		}
		if rt.lastTurnAgentID != "" {
			waitActorID = rt.lastTurnAgentID
		}
		if rt.wrappingUp {
			shouldAutoFinishIdle = true
		} else if rt.stopCondition == config.StopOnComplete {
			if rt.isFollowUpRound && rt.peerSendsInRound == 0 {
				shouldWaitUser = true
			} else if rt.idleNudges < 1 {
				rt.idleNudges++
				shouldNudgeEntry = true
			} else if rt.unattended {
				shouldAutoFinishIdle = true
			} else if rt.status != store.RunStatusWaitingUser {
				shouldWaitUser = true
			}
		}
	}
	rt.mu.Unlock()

	if shouldNudgeEntry {
		_ = rt.enqueueMessage(
			"system",
			rt.entryID,
			"high",
			"Системное уведомление: все участники команды завершили текущие ходы, активных задач в очереди нет. Продолжи координацию через team_send или опубликуй финальный отчёт через team_complete_run.",
			nil,
			true,
		)
		return false
	}
	if shouldAutoFinishIdle {
		if strings.TrimSpace(lastEntryOut) == "" {
			lastEntryOut = "All agents became idle without further delegations."
		}
		rt.finalizeRun(store.RunStatusCompleted, "idle_completed", lastEntryOut, nil)
		return true
	}
	if shouldWaitUser {
		rt.parkWaitingUser(waitActorID)
		return true
	}

	return false
}

func (rt *runRuntime) workingBudgetExhaustedLocked() string {
	roundTurns := rt.totalTurns - rt.roundBaseTurns
	if roundTurns < 0 {
		roundTurns = 0
	}
	if rt.budgets.MaxTotalTurns > 0 {
		workingMax := rt.budgets.MaxTotalTurns - rt.budgets.WrapupReserveTurns
		if workingMax < 1 {
			workingMax = 1
		}
		if roundTurns+rt.activeTurns >= workingMax {
			return "turn_budget_reached"
		}
	}
	roundToolCalls := rt.totalToolCalls - rt.roundBaseToolCalls
	if roundToolCalls < 0 {
		roundToolCalls = 0
	}
	if rt.budgets.MaxToolCalls > 0 && roundToolCalls >= rt.budgets.MaxToolCalls {
		return "tool_calls_budget_reached"
	}
	return ""
}

func (rt *runRuntime) checkQuotaBeforeTurn(ctx context.Context, role *config.ResolvedMember) bool {
	if rt.budgets.MinQuotaRemainingPct <= 0 {
		return false
	}
	ad, ok := rt.engine.GetAdapter(role.Backend)
	if !ok {
		return false
	}
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	snap, err := ad.QueryQuota(qCtx)
	if err != nil || snap == nil {
		return false
	}
	rt.engine.RecordQuota(ad.Name(), snap)
	remPct := snap.MinRemainingPctForModel(role.Model)
	_, _ = rt.engine.store.MutateRun(rt.runID, func(r *store.RunRecord) error {
		r.Metrics.LastQuotaPct = &remPct
		return nil
	})
	// With no quota left even a reserve turn cannot run. Let the curator
	// select a different backend or resume after the quota resets.
	if rt.orchestratedByChat && remPct <= 0 {
		if _, err := rt.engine.pauseRunWithStatus(rt.runID, store.RunStatusPausedQuota, "Исчерпана квота модели "+role.Model); err != nil {
			log.Printf("run %s: pause on quota exhaustion: %v", rt.runID, err)
		}
		return true
	}
	if remPct < float64(rt.budgets.MinQuotaRemainingPct) {
		rt.triggerWrapUp(fmt.Sprintf("quota_below_threshold_%.1f_pct", remPct))
		return true
	}
	return false
}

func (rt *runRuntime) triggerWrapUp(reason string) {
	var sessionsToCancel []adapter.AgentSession

	rt.queueMu.Lock()
	rt.mu.Lock()
	if rt.wrappingUp || rt.status != store.RunStatusRunning || rt.pendingCompletion != nil {
		rt.mu.Unlock()
		rt.queueMu.Unlock()
		return
	}
	rt.wrappingUp = true
	rt.wrapupPending = true
	rt.signalProcessesLocked()
	rt.wrapupReason = reason
	rt.status = store.RunStatusWrappingUp

	for id, ag := range rt.agents {
		if id != rt.entryID {
			// Clear pending worker queues and cancel active secondary worker turns!
			rt.inboxes[id] = nil
			if ag.inTurn && ag.session != nil {
				sessionsToCancel = append(sessionsToCancel, ag.session)
			}
		}
	}
	rt.mu.Unlock()

	// Applies to queued and claimed-but-not-yet-delivered worker batches.
	_, err := rt.engine.store.AppendRunEvent(rt.runID, "run_wrapping_up", "system", map[string]string{
		"reason": reason, "discard_workers_except": rt.entryID,
	})
	rt.queueMu.Unlock()
	if err != nil {
		rt.finalizeRun(store.RunStatusFailed, "journal_error", err.Error(), nil)
		return
	}
	_, _ = rt.engine.store.MutateRun(rt.runID, func(r *store.RunRecord) error {
		if r.Status != store.RunStatusRunning {
			return nil
		}
		r.Status = store.RunStatusWrappingUp
		r.PauseReason = reason
		return nil
	})

	for _, s := range sessionsToCancel {
		_ = s.CancelTurn(context.Background())
	}

	wrapMsg := fmt.Sprintf("Рабочий бюджет завершён (причина: %s). Второстепенные воркеры остановлены. Собери результаты из артефактов на доске и немедленно вызови team_complete_run с итоговым отчётом.", reason)
	if err := rt.enqueueMessage("system", rt.entryID, "high", wrapMsg, nil, true); err != nil {
		rt.finalizeRun(store.RunStatusFailed, "journal_error", err.Error(), nil)
	}
	rt.mu.Lock()
	rt.wrapupPending = false
	rt.mu.Unlock()
	rt.wake()
}
