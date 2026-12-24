package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/store"
)

type turnSlot struct {
	mu        sync.Mutex
	sem       chan struct{}
	locker    *WorkspaceLocker
	roots     []string
	readonly  bool
	heldSem   bool
	unlockCwd func()
}

func newTurnSlot(sem chan struct{}, locker *WorkspaceLocker, roots []string, readonly bool) *turnSlot {
	return &turnSlot{
		sem:      sem,
		locker:   locker,
		roots:    roots,
		readonly: readonly,
	}
}

func (s *turnSlot) acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	needSem := !s.heldSem
	needCwd := s.unlockCwd == nil && s.locker != nil && len(s.roots) > 0
	s.mu.Unlock()

	if needSem {
		select {
		case s.sem <- struct{}{}:
			s.mu.Lock()
			if s.heldSem {
				s.mu.Unlock()
				<-s.sem
			} else {
				s.heldSem = true
				s.mu.Unlock()
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if needCwd {
		unlock, err := s.locker.acquireRoots(ctx, s.roots, s.readonly)
		if err != nil {
			s.release()
			return err
		}
		s.mu.Lock()
		if s.unlockCwd != nil {
			s.mu.Unlock()
			unlock()
		} else {
			s.unlockCwd = unlock
			s.mu.Unlock()
		}
	}
	return nil
}

func (s *turnSlot) release() {
	s.mu.Lock()
	unlock := s.unlockCwd
	s.unlockCwd = nil
	wasHeldSem := s.heldSem
	s.heldSem = false
	s.mu.Unlock()

	if unlock != nil {
		unlock()
	}
	if wasHeldSem {
		<-s.sem
	}
}

func (rt *runRuntime) executeAgentTurn(runCtx context.Context, ag *agentRuntime, batch []queuedMessage, reserve bool) {
	defer rt.turnWg.Done()
	rt.mu.Lock()
	role := ag.resolved
	rt.mu.Unlock()
	readonly := role.WorkspaceAccess == config.WorkspaceReadOnly
	roots := append(contextDirs(ag.effectiveCwd, rt.ContextPaths, rt.FocusFiles), ag.effectiveCwd)
	slot := newTurnSlot(rt.sem, rt.engine.wsLocks, roots, readonly)
	turnCtx, cancel := context.WithCancel(runCtx)
	obs := &activeTurnObservation{ctx: turnCtx, cancel: cancel}
	delivered := false
	defer func() {
		cancel()
		rt.mu.Lock()
		if !delivered && (ag.draining || rt.canDispatchLocked(ag.id)) {
			if reserve && rt.wrapupTurnsUsed > 0 {
				rt.wrapupTurnsUsed--
			}
			// Keep the original IDs and FIFO priority when a role changes
			// during setup or the entry switches to reserve before delivery.
			box := append(batch, rt.inboxes[ag.id]...)
			sort.SliceStable(box, func(i, j int) bool {
				return box[i].Priority == "high" && box[j].Priority != "high"
			})
			rt.inboxes[ag.id] = box
		}
		rt.activeTurns--
		ag.turnCancel()
		defer close(ag.turnDone)
		ag.turnCancel = nil
		ag.turnDone = nil
		ag.inTurn = false
		ag.pendingPermReqID = ""
		ag.currentSlot = nil
		ag.currentObs = nil
		ag.currentTool = ""
		if ag.session == nil {
			if !rt.status.IsTerminal() && ag.providerSessionID != "" {
				ag.status = store.AgentStatusHibernated
			} else {
				ag.status = store.AgentStatusIdle
			}
		} else {
			ag.status = store.AgentStatusIdle
		}
		ag.lastIdleAt = time.Now()
		rt.signalProcessesLocked()
		rt.mu.Unlock()

		slot.release()

		rt.syncAgentToStore(ag)
		rt.wake()
	}()

	// Check subscription quota threshold before acquiring turn slot (during normal phase).
	if !rt.isWrappingUp() && rt.checkQuotaBeforeTurn(turnCtx, role) {
		return
	}

	if err := slot.acquire(turnCtx); err != nil {
		return
	}

	rt.mu.Lock()
	if turnCtx.Err() != nil || !rt.canDispatchLocked(ag.id) || ag.resolved != role {
		rt.mu.Unlock()
		return
	}
	ag.currentSlot = slot
	ag.currentObs = obs
	ag.status = store.AgentStatusThinking
	rt.mu.Unlock()
	rt.syncAgentToStore(ag)

	sess, hydratedBrief, err := rt.prepareAgentSession(turnCtx, ag)
	if err != nil {
		if turnCtx.Err() != nil || errors.Is(err, errStaleSession) || rt.isTerminalOrCompleting() {
			return
		}
		_, _ = rt.engine.store.AppendRunEvent(rt.runID, "agent_session_error", ag.id, map[string]string{"error": err.Error()})
		rt.finalizeRun(store.RunStatusFailed, "adapter_error", fmt.Sprintf("Agent %s failed to start session: %v", ag.id, err), nil)
		return
	}

	prompt := rt.composeBatchPrompt(ag, batch, hydratedBrief)

	rt.mu.Lock()
	ready := turnCtx.Err() == nil && rt.canDispatchLocked(ag.id) && ag.session == sess && ag.resolved == role
	rt.mu.Unlock()
	if !ready {
		return
	}
	msgIDs := make([]string, len(batch))
	for i, m := range batch {
		msgIDs[i] = m.MessageID
	}
	if _, err := rt.engine.store.AppendRunEvent(rt.runID, "message_delivered", ag.id, map[string]any{
		"agent_id": ag.id, "message_ids": msgIDs, "count": len(msgIDs),
	}); err != nil {
		rt.finalizeRun(store.RunStatusFailed, "journal_error", err.Error(), nil)
		return
	}
	delivered = true
	_, _ = rt.engine.store.AppendRunEvent(rt.runID, "turn_started", ag.id, map[string]any{
		"agent_id": ag.id,
		"cwd":      ag.effectiveCwd,
		"messages": len(batch),
	})

	res, turnErr := sess.PromptTurn(turnCtx, prompt, func(ev adapter.StreamEvent) {
		switch ev.Type {
		case adapter.StreamThoughtDelta:
			_, _ = rt.engine.store.AppendRunEvent(rt.runID, "thought_delta", ag.id, map[string]string{"text": ev.Text})
		case adapter.StreamTextDelta:
			_, _ = rt.engine.store.AppendRunEvent(rt.runID, "text_delta", ag.id, map[string]string{"text": ev.Text})
		case adapter.StreamToolCall:
			rt.mu.Lock()
			ag.status = store.AgentStatusTool
			ag.currentTool = ev.ToolName
			ag.toolCalls++
			rt.totalToolCalls++
			roundTools := rt.totalToolCalls - rt.roundBaseToolCalls
			overToolCap := !rt.wrappingUp && rt.budgets.MaxToolCalls > 0 && roundTools >= rt.budgets.MaxToolCalls
			rt.mu.Unlock()
			rt.syncAgentToStore(ag)
			_, _ = rt.engine.store.AppendRunEvent(rt.runID, "tool_call", ag.id, ev)
			if overToolCap {
				go rt.triggerWrapUp("tool_calls_budget_reached")
			}
		case adapter.StreamToolCallUpdate:
			_, _ = rt.engine.store.AppendRunEvent(rt.runID, "tool_call_update", ag.id, ev)
		case adapter.StreamPermissionRequested:
			_, _ = rt.engine.store.AppendRunEvent(rt.runID, "permission_requested", ag.id, ev.Permission)
		case adapter.StreamPermissionResolved:
			_, _ = rt.engine.store.AppendRunEvent(rt.runID, "permission_resolved", ag.id, ev)
		case adapter.StreamUsageUpdate:
			_, _ = rt.engine.store.AppendRunEvent(rt.runID, "usage_update", ag.id, ev)
		}
	})

	// Check if any new git commits occurred during this turn!
	rt.checkGitCommitProgress()

	sid := sess.ProviderSessionID()
	if res.ProviderSessionID != "" {
		sid = res.ProviderSessionID
	}

	var closePerCycleSess adapter.AgentSession
	rt.mu.Lock()
	if sid != "" && ag.session == sess {
		ag.providerSessionID = sid
		ag.lastBackend = ag.resolved.Backend
	}
	completed := turnErr == nil || obs.calledCompleteRun
	if completed || res.Usage != nil {
		ag.addUsage(res)
	}
	if completed {
		ag.turnsCompleted++
		ag.turnsInScope++
		rt.totalTurns++
		rt.lastTurnAgentID = ag.id
		if strings.TrimSpace(res.Text) != "" {
			ag.lastOutput = res.Text
		}
	}
	usage, turns, tools := ag.usage, ag.turnsCompleted, ag.toolCalls
	totTurns := rt.totalTurns
	totTools := rt.totalToolCalls
	wallMs := rt.currentWallTimeMsLocked()
	// If session_scope == per_cycle, discard session after turn completes so next cycle gets a clean context!
	if ag.resolved.SessionScope == config.SessionScopePerCycle && ag.session != nil {
		closePerCycleSess = ag.session
		rt.closingProcs++
		ag.session = nil
		ag.providerSessionID = ""
		ag.turnsInScope = 0
	}
	rt.mu.Unlock()

	if closePerCycleSess != nil {
		_ = rt.closeDetached(closePerCycleSess)
		_, _ = rt.engine.store.AppendRunEvent(rt.runID, "session_reset", ag.id, map[string]string{"reason": "per_cycle"})
	}

	// Update run metrics in run.json.
	_, _ = rt.engine.store.MutateRun(rt.runID, func(r *store.RunRecord) error {
		r.Metrics.TotalTurns = max(r.Metrics.TotalTurns, totTurns)
		r.Metrics.TotalToolCalls = max(r.Metrics.TotalToolCalls, totTools)
		r.Metrics.WallTimeMs = wallMs
		snap := r.Agents[ag.id]
		snap.AgentUsage = usage
		snap.TurnsCompleted = turns
		snap.ToolCalls = tools
		snap.UpdatedAt = time.Now().UTC()
		r.Agents[ag.id] = snap
		if res.Usage != nil {
			r.Metrics.CachedWriteTokens += res.Usage.CachedWriteTokens
			r.Metrics.CachedReadTokens += res.Usage.CachedReadTokens
			r.Metrics.InputTokens += res.Usage.InputTokens
			r.Metrics.OutputTokens += res.Usage.OutputTokens
			r.Metrics.ThoughtTokens += res.Usage.ThoughtTokens
			r.Metrics.TotalTokens += res.Usage.TotalTokens
		}
		return nil
	})

	if !completed {
		if res.Usage == nil && rt.isTerminalOrCompleting() {
			return
		}
		_, _ = rt.engine.store.AppendRunEvent(rt.runID, "turn_cancelled_or_failed", ag.id, map[string]any{
			"backend": role.Backend, "model": role.Model, "effort": role.Effort,
			"duration_ms": res.DurationMs, "cancelled": turnCtx.Err() != nil || errors.Is(turnErr, context.Canceled),
			"error": turnErr.Error(), "usage": res.Usage, "tool_calls_count": res.ToolCallsCount,
		})
		return
	}

	_, _ = rt.engine.store.AppendRunEvent(rt.runID, "turn_completed", ag.id, map[string]any{
		"backend": role.Backend, "model": role.Model, "effort": role.Effort,
		"stop_reason":      res.StopReason,
		"tool_calls_count": res.ToolCallsCount,
		"duration_ms":      res.DurationMs,
		"text":             res.Text,
		"usage":            res.Usage,
	})

	rt.mu.Lock()
	pc := rt.pendingCompletion
	alreadyTerm := rt.status.IsTerminal()
	rt.mu.Unlock()
	if pc != nil {
		if pc.agentID == ag.id && !alreadyTerm {
			rt.finalizeRun(store.RunStatusCompleted, pc.status, pc.summary, pc.recommendedArtifacts)
		}
		return
	}

	// §6.2 on_turn_end: if a non-entry worker finished a turn triggered by peer(s) X
	// WITHOUT calling team_send, team_complete_run, or team_ask_user, notify each sender X
	// with updated artifacts + concise tail of final response so parallel branches NEVER lose replies!
	if !rt.retireAfterTurn(ag, obs, res.Text) {
		rt.handleOnTurnEnd(ag, batch, obs, res.Text)
	}
}

func (rt *runRuntime) composeBatchPrompt(ag *agentRuntime, batch []queuedMessage, hydratedBrief string) string {
	artifacts, _ := rt.engine.store.ListArtifacts(rt.runID)

	rt.mu.Lock()
	access := ag.resolved.WorkspaceAccess
	topology := rt.topology
	wrapping := rt.wrappingUp
	turnsLeft := -1
	if wrapping {
		reserve := rt.budgets.WrapupReserveTurns
		if reserve <= 0 {
			reserve = 1
		}
		rem := reserve - rt.wrapupTurnsUsed + 1
		if rem < 1 {
			rem = 1
		}
		turnsLeft = rem
	} else if rt.budgets.MaxTotalTurns > 0 {
		workingMax := rt.budgets.MaxTotalTurns - rt.budgets.WrapupReserveTurns
		if workingMax < 1 {
			workingMax = 1
		}
		roundTurns := rt.totalTurns - rt.roundBaseTurns
		if roundTurns < 0 {
			roundTurns = 0
		}
		turnsLeft = workingMax - roundTurns
		if turnsLeft < 0 {
			turnsLeft = 0
		}
	}
	rt.mu.Unlock()

	header := rt.engine.hydrator.FormatTurnHeader(
		ag.id,
		topology.allowedPeers(ag.id),
		turnsLeft,
		ag.effectiveCwd,
		access,
		len(artifacts),
		wrapping, ag.meta.CanSpawn,
	)

	var sb strings.Builder
	sb.WriteString(header)
	if ag.meta.Scope == store.MemberScopeTemporary {
		fmt.Fprintf(&sb, "\n[Temporary helper. Report to %s via team_send to finish. Turn limit %d.]", ag.meta.ParentRole, ag.meta.TTLTurns)
	}
	sb.WriteString("\n\n")

	if hydratedBrief != "" {
		sb.WriteString(hydratedBrief)
		sb.WriteString("\n\n---\n")
	}

	if len(batch) == 1 {
		m := batch[0]
		fmt.Fprintf(&sb, "### Incoming Message from `%s` (priority: %s)\n%s", m.From, m.Priority, m.Summary)
		if len(m.ArtifactRefs) > 0 {
			fmt.Fprintf(&sb, "\nReferenced artifacts: %s", strings.Join(m.ArtifactRefs, ", "))
		}
	} else {
		fmt.Fprintf(&sb, "### Coalesced Inbox (%d messages)\n", len(batch))
		for idx, m := range batch {
			fmt.Fprintf(&sb, "\n#### [%d/%d] From `%s` (priority: %s)\n%s\n", idx+1, len(batch), m.From, m.Priority, m.Summary)
			if len(m.ArtifactRefs) > 0 {
				fmt.Fprintf(&sb, "Referenced artifacts: %s\n", strings.Join(m.ArtifactRefs, ", "))
			}
		}
	}

	return sb.String()
}
