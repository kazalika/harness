package engine

import (
	"time"

	"harness/internal/adapter"
	"harness/internal/store"
)

func (ag *agentRuntime) addUsage(res adapter.TurnResult) {
	ag.usage.DurationMs += res.DurationMs
	if u := res.Usage; u != nil {
		ag.usage.InputTokens += u.InputTokens
		ag.usage.CachedReadTokens += u.CachedReadTokens
		ag.usage.CachedWriteTokens += u.CachedWriteTokens
		ag.usage.OutputTokens += u.OutputTokens
		ag.usage.ThoughtTokens += u.ThoughtTokens
		ag.usage.TotalTokens += u.TotalTokens
	}
}

func (rt *runRuntime) snapshotAgentLocked(ag *agentRuntime) store.AgentStateSnapshot {
	snap := store.AgentStateSnapshot{
		AgentUsage:          ag.usage,
		AgentID:             ag.id,
		PersonaID:           ag.member.Persona,
		Backend:             ag.resolved.Backend,
		Model:               ag.resolved.Model,
		Effort:              ag.resolved.Effort,
		Autonomy:            string(ag.autonomy),
		Status:              ag.status,
		CurrentTool:         ag.currentTool,
		ProviderSessionID:   ag.providerSessionID,
		LastProviderBackend: ag.lastBackend,
		TurnsCompleted:      ag.turnsCompleted,
		TurnsInCurrentScope: ag.turnsInScope,
		ToolCalls:           ag.toolCalls,
		WorktreePath:        "",
		WorktreeBranch:      ag.worktreeBranch,
		CanComplete:         ag.member.CanComplete,
		UpdatedAt:           time.Now().UTC(),
	}
	if ag.effectiveCwd != rt.baseCwd {
		snap.WorktreePath = ag.effectiveCwd
	}
	return snap
}

func (rt *runRuntime) snapshotAllAgentsLocked() map[string]store.AgentStateSnapshot {
	out := make(map[string]store.AgentStateSnapshot, len(rt.memberOrder))
	for _, id := range rt.memberOrder {
		if ag := rt.agents[id]; ag != nil {
			out[id] = rt.snapshotAgentLocked(ag)
		}
	}
	return out
}

func mergeAgentSnapshots(r *store.RunRecord, agentSnaps map[string]store.AgentStateSnapshot) {
	if r.Agents == nil {
		r.Agents = make(map[string]store.AgentStateSnapshot, len(agentSnaps))
	}
	for id, snap := range agentSnaps {
		// Close may have released a turn that already saved newer usage.
		existing := r.Agents[id]
		if existing.UpdatedAt.After(snap.UpdatedAt) {
			continue
		}
		if existing.TotalTokens > snap.TotalTokens || existing.TurnsCompleted > snap.TurnsCompleted {
			snap.AgentUsage = existing.AgentUsage
		}
		snap.TurnsCompleted = max(existing.TurnsCompleted, snap.TurnsCompleted)
		snap.ToolCalls = max(existing.ToolCalls, snap.ToolCalls)
		r.Agents[id] = snap
	}
}

func (rt *runRuntime) syncAgentToStore(ag *agentRuntime) {
	rt.mu.Lock()
	snap := rt.snapshotAgentLocked(ag)
	rt.mu.Unlock()

	_, _ = rt.engine.store.MutateRun(rt.runID, func(r *store.RunRecord) error {
		mergeAgentSnapshots(r, map[string]store.AgentStateSnapshot{ag.id: snap})
		return nil
	})
}

func (rt *runRuntime) syncAllAgentsToStore() error {
	rt.mu.Lock()
	snaps := rt.snapshotAllAgentsLocked()
	rt.mu.Unlock()
	_, err := rt.engine.store.MutateRun(rt.runID, func(r *store.RunRecord) error {
		mergeAgentSnapshots(r, snaps)
		return nil
	})
	return err
}
