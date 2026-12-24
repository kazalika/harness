package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"harness/internal/mcp"
	"harness/internal/store"
)

func (rt *runRuntime) enqueueMessage(from, to, priority, summary string, refs []string, isAutoReturn bool) error {
	msgID := fmt.Sprintf("msg_%d_%d", time.Now().UnixNano(), rt.msgSeq.Add(1))
	qMsg := queuedMessage{
		MessageID:    msgID,
		From:         from,
		To:           to,
		Priority:     priority,
		Summary:      summary,
		ArtifactRefs: append([]string(nil), refs...),
		IsAutoReturn: isAutoReturn,
		QueuedAt:     time.Now().UTC(),
	}

	rt.queueMu.Lock()
	defer rt.queueMu.Unlock()
	rt.mu.Lock()
	target, exists := rt.agents[to]
	if exists && target.draining {
		exists = false
	}
	if !isAutoReturn && from != "user" && from != "system" {
		sender := rt.agents[from]
		if sender == nil || sender.draining || !rt.topology.canSend(from, to) {
			exists = false
		}
	}
	discard := rt.wrappingUp && to != rt.entryID
	rt.mu.Unlock()
	if !exists || discard {
		return fmt.Errorf("agent %q cannot accept messages", to)
	}

	// Persist message_queued BEFORE placing in RAM queue for crash recovery!
	if _, err := rt.engine.store.AppendRunEvent(rt.runID, "message_queued", from, qMsg); err != nil {
		return err
	}

	rt.mu.Lock()
	if sender := rt.agents[from]; sender != nil && sender.currentObs != nil && !isAutoReturn && sender.meta.ParentRole == to {
		sender.currentObs.reported = true
	}
	if priority == "high" {
		// Insert ahead of normal-priority messages while preserving FIFO among high-priority messages.
		box := rt.inboxes[to]
		insertIdx := len(box)
		for i, existing := range box {
			if existing.Priority != "high" {
				insertIdx = i
				break
			}
		}
		box = append(box, queuedMessage{})
		copy(box[insertIdx+1:], box[insertIdx:])
		box[insertIdx] = qMsg
		rt.inboxes[to] = box
	} else {
		rt.inboxes[to] = append(rt.inboxes[to], qMsg)
	}
	if rt.status == store.RunStatusWaitingUser && from == "user" {
		rt.status = store.RunStatusRunning
	}
	rt.mu.Unlock()

	rt.wake()
	return nil
}

func (rt *runRuntime) handleOnTurnEnd(ag *agentRuntime, batch []queuedMessage, obs *activeTurnObservation, finalText string) {
	if ag.id == rt.entryID {
		return
	}
	rt.mu.Lock()
	skip := ag.draining || obs.calledSend || obs.calledCompleteRun || obs.calledAskUser || rt.wrappingUp || rt.status != store.RunStatusRunning
	artifacts := append([]string(nil), obs.artifactsWritten...)
	rt.mu.Unlock()
	if skip {
		return
	}

	// Collect unique peer agent senders from this batch.
	seenSenders := make(map[string]bool)
	var peerSenders []string
	for _, m := range batch {
		if !m.IsAutoReturn && m.From != "" && m.From != "user" && m.From != "system" && m.From != ag.id && !seenSenders[m.From] {
			seenSenders[m.From] = true
			peerSenders = append(peerSenders, m.From)
		}
	}
	if len(peerSenders) == 0 {
		return
	}

	tail := truncateRunes(strings.TrimSpace(finalText), 450)
	if tail == "" {
		tail = "(no direct stdout text)"
	}
	artNote := "none"
	if len(artifacts) > 0 {
		artNote = strings.Join(artifacts, ", ")
	}
	autoSummary := fmt.Sprintf("[System on_turn_end report from %s]\nArtifacts updated during turn: %s\nFinal turn summary tail: %s", ag.id, artNote, tail)

	for _, sender := range peerSenders {
		_ = rt.enqueueMessage(ag.id, sender, "normal", autoSummary, artifacts, true)
	}
}

// --- Coordinator Helpers on runRuntime ---

func (rt *runRuntime) listMembersView(callerID string) ([]mcp.MemberStatusView, []string, []store.ArtifactMeta, error) {
	rt.mu.Lock()
	topology := rt.topology
	views := make([]mcp.MemberStatusView, 0, len(rt.memberOrder))
	for _, id := range rt.memberOrder {
		ag := rt.agents[id]
		views = append(views, mcp.MemberStatusView{
			ID:           ag.id,
			Persona:      ag.member.Persona,
			Status:       ag.status,
			CurrentTool:  ag.currentTool,
			CanComplete:  ag.member.CanComplete,
			AllowedPeers: topology.allowedPeers(ag.id),
		})
	}
	rt.mu.Unlock()

	artifacts, err := rt.engine.store.ListArtifacts(rt.runID)
	if err != nil {
		return nil, nil, nil, err
	}
	return views, topology.allowedPeers(callerID), artifacts, nil
}

func (rt *runRuntime) handlePeerSend(from, to, summary string, artifactRefs []string) error {
	rt.mu.Lock()
	topology := rt.topology
	rt.mu.Unlock()
	if !topology.canSend(from, to) {
		return fmt.Errorf("team topology does not allow %q to message %q (allowed peers: %v)", from, to, topology.allowedPeers(from))
	}

	// Check git commit progress before evaluating unproductive pair counter!
	rt.checkGitCommitProgress()

	rt.mu.Lock()
	if rt.pendingCompletion != nil || rt.status.IsTerminal() {
		rt.mu.Unlock()
		return fmt.Errorf("run is already completing; cannot send new messages")
	}
	if rt.wrappingUp && to != rt.entryID {
		rt.mu.Unlock()
		return fmt.Errorf("run is in wrap-up reserve phase; secondary worker %q cannot accept new tasks", to)
	}
	if fromAg := rt.agents[from]; fromAg != nil && fromAg.currentObs != nil {
		fromAg.currentObs.calledSend = true
	}

	// Entry intervening in a frozen worker-worker pair unfreezes that worker pair (§6.2).
	if from == rt.entryID {
		for pk := range rt.frozenPairs {
			parts := strings.Split(pk, "|")
			if len(parts) == 2 && (parts[0] == to || parts[1] == to) && parts[0] != rt.entryID && parts[1] != rt.entryID {
				delete(rt.frozenPairs, pk)
				rt.pairCounts[pk] = 0
			}
		}
	}

	pk := pairKey(from, to)
	if rt.frozenPairs[pk] {
		rt.mu.Unlock()
		return fmt.Errorf("pair (%s, %s) is frozen due to unproductive ping-pong without new artifacts or commits; await %s decision", from, to, rt.entryID)
	}

	maxPairs := rt.budgets.MaxUnproductivePairs
	escalateToEntry := false
	if maxPairs > 0 {
		rt.pairCounts[pk]++
		if rt.pairCounts[pk] > maxPairs {
			if from != rt.entryID && to != rt.entryID {
				rt.frozenPairs[pk] = true
				escalateToEntry = true
				rt.mu.Unlock()

				_, _ = rt.engine.store.AppendRunEvent(rt.runID, "unproductive_pair_frozen", from, map[string]any{
					"pair":  pk,
					"count": maxPairs + 1,
				})
				if escalateToEntry {
					escMsg := fmt.Sprintf("[SYSTEM ESCALATION: Unproductive pair (%s <-> %s) frozen after %d exchanges without new artifacts or git commits. Intervene with a decisive plan or conclude the run.]", from, to, maxPairs)
					_ = rt.enqueueMessage("system", rt.entryID, "high", escMsg, nil, true)
				}
				return fmt.Errorf("max_unproductive_pairs (%d) exceeded between %s and %s without artifact/commit progress; pair frozen and escalated to %s", maxPairs, from, to, rt.entryID)
			}
			// When entry itself is involved in unproductive ping-pong with a worker:
			rt.pairCounts[pk] = 0
			if from == rt.entryID {
				rt.mu.Unlock()
				return fmt.Errorf("max_unproductive_pairs (%d) exceeded with %s without new artifacts or git commits; write an artifact via board_write_artifact or call team_complete_run", maxPairs, to)
			}
			summary = fmt.Sprintf("[SYSTEM WARNING: %d exchanges between %s and %s occurred without new artifacts or git commits]\n%s", maxPairs+1, from, to, summary)
		}
	}
	rt.peerSendsInRound++
	rt.mu.Unlock()

	return rt.enqueueMessage(from, to, "normal", summary, artifactRefs, false)
}

func (rt *runRuntime) noteArtifactWritten(agentID, artifactName string) {
	rt.mu.Lock()
	if ag := rt.agents[agentID]; ag != nil && ag.currentObs != nil {
		ag.currentObs.artifactsWritten = append(ag.currentObs.artifactsWritten, artifactName)
	}
	// Real progress on the artifact board resets unproductive pair counters!
	rt.pairCounts = make(map[string]int)
	rt.frozenPairs = make(map[string]bool)
	rt.mu.Unlock()
}

func (rt *runRuntime) recordDynamicWorktree(wtPath string) {
	rt.mu.Lock()
	rt.watchedGitDirs[wtPath] = true
	rt.mu.Unlock()
	rt.checkGitCommitProgress()
}

func (rt *runRuntime) checkGitCommitProgress() {
	rt.mu.Lock()
	if rt.gitHeadCheckedAt == nil {
		rt.gitHeadCheckedAt = make(map[string]time.Time)
	}
	dirs := make([]string, 0, len(rt.watchedGitDirs))
	for d, enabled := range rt.watchedGitDirs {
		last, seen := rt.gitHeadCheckedAt[d]
		if enabled && (!seen || !last.IsZero() && time.Since(last) >= 2*time.Second) {
			// Zero marks an in-flight probe, including slow worktrees.
			rt.gitHeadCheckedAt[d] = time.Time{}
			dirs = append(dirs, d)
		}
	}
	rt.mu.Unlock()

	if len(dirs) == 0 {
		return
	}

	progressed := false
	newHeads := make(map[string]string, len(dirs))
	for _, d := range dirs {
		newHeads[d] = GitHeadCommit(d)
	}

	rt.mu.Lock()
	for d, head := range newHeads {
		rt.gitHeadCheckedAt[d] = time.Now()
		prev := rt.knownGitHeads[d]
		if head != "" && prev != "" && head != prev {
			progressed = true
		}
		if head != "" {
			rt.knownGitHeads[d] = head
		}
	}
	if progressed {
		rt.pairCounts = make(map[string]int)
		rt.frozenPairs = make(map[string]bool)
	}
	rt.mu.Unlock()
}

func (rt *runRuntime) handleAskUser(ctx context.Context, agentID, question string) (string, error) {
	rt.mu.Lock()
	if ag := rt.agents[agentID]; ag != nil && ag.currentObs != nil {
		ag.currentObs.calledAskUser = true
	}
	unattended := rt.unattended
	rt.mu.Unlock()

	_, _ = rt.engine.store.AppendRunEvent(rt.runID, "agent_asked_user", agentID, map[string]any{
		"question":   question,
		"unattended": unattended,
	})

	if unattended {
		return "unattended_mode: make best autonomous decision and document assumption", nil
	}

	ansCh := make(chan string, 1)
	var slot *turnSlot
	rt.mu.Lock()
	ag := rt.agents[agentID]
	if ag != nil {
		slot = ag.currentSlot
		ag.pendingQuestionCh = ansCh
		ag.status = store.AgentStatusWaitingUser
	}
	rt.mu.Unlock()

	if ag != nil {
		rt.syncAgentToStore(ag)
	}
	// Release max_concurrency semaphore while blocked on human response!
	if slot != nil {
		slot.release()
	}
	rt.notifyCurator(CuratorNotification{Event: "agent_asked_user", Status: string(store.RunStatusWaitingUser), AgentID: agentID, Question: question})

	defer func() {
		rt.mu.Lock()
		if ag != nil && ag.pendingQuestionCh == ansCh {
			ag.pendingQuestionCh = nil
			if ag.inTurn {
				ag.status = store.AgentStatusThinking
			}
		}
		rt.mu.Unlock()
		if ag != nil {
			rt.syncAgentToStore(ag)
		}
	}()

	var answer string
	select {
	case answer = <-ansCh:
	case <-ctx.Done():
		return "", ctx.Err()
	}

	if slot != nil {
		if err := slot.acquire(ctx); err != nil {
			return "", err
		}
	}
	return answer, nil
}
