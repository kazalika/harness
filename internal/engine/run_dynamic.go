package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/mcp"
	"harness/internal/store"
)

var ErrMembershipConflict = errors.New("run membership conflict")

type AddRunMemberParams struct {
	mcp.SpawnMemberArgs
	ID        string `json:"id"`
	PersonaID string `json:"persona_id"`
	Backend   string `json:"backend"`
	Autonomy  string `json:"autonomy"`
}

func (e *Engine) AddRunMember(ctx context.Context, runID string, p AddRunMemberParams) (*store.RunRecord, error) {
	return e.addMember(ctx, runID, p, nil)
}

func (e *Engine) SpawnTeamMember(ctx context.Context, a mcp.AgentContext, p mcp.SpawnMemberArgs) error {
	_, err := e.addMember(ctx, a.RunID, AddRunMemberParams{SpawnMemberArgs: p}, &a)
	return err
}

func (e *Engine) RemoveRunMember(ctx context.Context, runID, id, reason string) (*store.RunRecord, error) {
	return e.removeMember(ctx, runID, id, reason, nil)
}

func (e *Engine) RetireTeamMember(ctx context.Context, a mcp.AgentContext, id, reason string) error {
	_, err := e.removeMember(ctx, a.RunID, id, reason, &a)
	return err
}

// wakeMu serializes external membership edits with resume, follow-up and role
// reconfiguration. Parked runs only have a durable inbox, never live tokens.
func (e *Engine) membershipState(ctx context.Context, runID string, caller *mcp.AgentContext) (*store.RunRecord, *runRuntime, error) {
	e.runsMu.Lock()
	rt := e.runs[runID]
	e.runsMu.Unlock()
	if rt != nil {
		rt.mu.Lock()
		running := rt.status == store.RunStatusRunning
		blocked := rt.wrappingUp || rt.pendingCompletion != nil
		rt.mu.Unlock()
		if blocked {
			return nil, nil, ErrMembershipConflict
		}
		if !running {
			if caller != nil {
				return nil, nil, ErrMembershipConflict
			}
			select {
			case <-rt.doneCh:
				rt = nil
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
	}
	rec, err := e.store.GetRun(runID)
	if err != nil {
		return nil, nil, err
	}
	if rec.Status.IsTerminal() || rec.Status == store.RunStatusWrappingUp || (rec.Status == store.RunStatusRunning) != (rt != nil) {
		return nil, nil, ErrMembershipConflict
	}
	if rec.Topology == nil {
		team, ok := e.ws.GetTeam(rec.TeamID)
		if !ok {
			return nil, nil, fmt.Errorf("team %q not found", rec.TeamID)
		}
		rec.Topology, err = initialTopology(team)
		if err != nil {
			return nil, nil, err
		}
	}
	if caller != nil {
		if rt == nil || !caller.IsTeamRun || !caller.CanSpawn {
			return nil, nil, fmt.Errorf("permission denied: can_spawn required")
		}
		rt.mu.Lock()
		ag := rt.agents[caller.AgentID]
		allowed := ag != nil && !ag.draining && ag.member.CanSpawn && ag.mcpToken == caller.Token && ag.member.CanComplete == caller.CanComplete
		rt.mu.Unlock()
		if !allowed {
			return nil, nil, fmt.Errorf("permission denied: invalid spawner")
		}
	}
	return rec, rt, nil
}

func configureSpawn(rt *runRuntime, top *store.RunTopology, parent string, m *config.TeamMember) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	ag := rt.agents[parent]
	if ag == nil || ag.draining || !ag.member.CanSpawn {
		return fmt.Errorf("spawn not allowed")
	}
	policy := ag.member
	if len(policy.AllowedSpawnPersonas) > 0 && !slices.Contains(policy.AllowedSpawnPersonas, m.Persona) {
		return fmt.Errorf("persona %q not allowed", m.Persona)
	}
	limit := policy.MaxSpawnedChildren
	if limit == 0 {
		limit = 4
	}
	children := 0
	for _, child := range top.Members {
		if child.RetiredAt == nil && child.Origin == store.MemberOriginSpawned && child.ParentRole == parent {
			children++
		}
	}
	if children >= limit {
		return fmt.Errorf("max_spawned_children reached")
	}
	// Skills may grant access to credentials, external MCPs and meta tools.
	for _, skill := range m.Skills {
		if !slices.Contains(ag.resolved.Skills, skill) {
			return fmt.Errorf("cannot delegate unassigned skill %q", skill)
		}
	}
	if ag.resolved.WorkspaceAccess == config.WorkspaceReadOnly {
		if m.WorkspaceAccess == config.WorkspaceReadWrite {
			return fmt.Errorf("cannot escalate workspace access")
		}
		m.WorkspaceAccess = config.WorkspaceReadOnly
	}
	m.Autonomy = config.AutonomyMode(ag.autonomy)
	if policy.AllowRecursiveSpawn && ag.meta.Origin != store.MemberOriginSpawned {
		m.CanSpawn = true
		m.MaxSpawnedChildren = limit
		m.AllowedSpawnPersonas = policy.AllowedSpawnPersonas
	}
	return nil
}

func (e *Engine) addMember(ctx context.Context, runID string, p AddRunMemberParams, caller *mcp.AgentContext) (*store.RunRecord, error) {
	if !e.beginRunChange() {
		return nil, ErrDraining
	}
	defer e.drain.changes.Done()
	e.wakeMu.Lock()
	defer e.wakeMu.Unlock()
	rec, rt, err := e.membershipState(ctx, runID, caller)
	if err != nil {
		return nil, err
	}
	top := rec.Topology
	if p.RoleID == "" {
		p.RoleID = p.ID
	}
	if p.Persona == "" {
		p.Persona = p.PersonaID
	}
	id := p.RoleID
	if err := config.ValidateEntityID(id); err != nil {
		return nil, err
	}
	if id == "user" || id == "system" {
		return nil, fmt.Errorf("reserved role_id %q", id)
	}
	if _, ok := rec.Agents[id]; ok || findMember(top, id) != nil {
		return nil, fmt.Errorf("role_id %q already used", id)
	}
	if len(top.Adjacency) >= 32 {
		return nil, fmt.Errorf("32 active members limit reached")
	}
	if p.Tier != "" {
		if _, ok := e.ws.ResolveModelTier(p.Tier, rec.ProfileSet); !ok {
			return nil, fmt.Errorf("unknown tier %q", p.Tier)
		}
	}
	if p.WorkspaceMode != "" && p.WorkspaceMode != "shared" && p.WorkspaceMode != "worktree" {
		return nil, fmt.Errorf("invalid workspace_mode")
	}
	if p.WorkspaceAccess != "" && p.WorkspaceAccess != "readonly" && p.WorkspaceAccess != "readwrite" {
		return nil, fmt.Errorf("invalid workspace_access")
	}
	ov, _, err := e.normalizeAndValidateMemberOverride(store.RunMemberOverride{PersonaID: p.Persona, Backend: p.Backend, Model: p.Model, Effort: p.Effort, Autonomy: p.Autonomy, Skills: &p.Skills})
	if err != nil {
		return nil, err
	}
	if ov.PersonaID == "" {
		return nil, fmt.Errorf("persona required")
	}
	m := config.TeamMember{ID: id, Persona: ov.PersonaID, Tier: p.Tier, Backend: ov.Backend, Model: ov.Model, Effort: ov.Effort,
		Autonomy: config.AutonomyMode(ov.Autonomy), Skills: *ov.Skills, WorkspaceMode: config.WorkspaceMode(p.WorkspaceMode), WorkspaceAccess: config.WorkspaceAccess(p.WorkspaceAccess)}
	origin, from, peer := store.MemberOriginUser, "user", top.Entry
	if caller != nil {
		origin, from, peer = store.MemberOriginSpawned, caller.AgentID, caller.AgentID
		if err := configureSpawn(rt, top, peer, &m); err != nil {
			return nil, err
		}
		if p.Scope == "" {
			p.Scope = store.MemberScopeTemporary
		}
		if utf8.RuneCountInString(p.InitialTask) > mcp.MaxTeamSendRunes {
			return nil, fmt.Errorf("initial_task too long")
		}
	}
	parent := ""
	if caller != nil || p.Scope == store.MemberScopeTemporary {
		parent = peer
	}
	switch p.Scope {
	case "", store.MemberScopePermanent:
		p.Scope = store.MemberScopePermanent
		if p.TTLTurns != 0 {
			return nil, fmt.Errorf("ttl_turns requires temporary scope")
		}
	case store.MemberScopeTemporary:
		if caller != nil && strings.TrimSpace(p.InitialTask) == "" {
			return nil, fmt.Errorf("temporary spawn requires initial_task")
		}
		if p.TTLTurns == 0 {
			p.TTLTurns = 4
		}
		if p.TTLTurns < 1 || p.TTLTurns > 20 {
			return nil, fmt.Errorf("ttl_turns must be 1..20")
		}
	default:
		return nil, fmt.Errorf("invalid scope")
	}
	peers := slices.Clone(p.Peers)
	if len(peers) == 0 || p.Scope == store.MemberScopeTemporary {
		peers = append(peers, peer)
	}
	if top.Mode == string(config.TopologyMesh) {
		for key := range top.Adjacency {
			peers = append(peers, key)
		}
	}
	slices.Sort(peers)
	peers = slices.Compact(peers)
	for _, key := range peers {
		if _, ok := top.Adjacency[key]; !ok {
			return nil, fmt.Errorf("invalid peer %q", key)
		}
		if caller != nil && key != peer && !slices.Contains(top.Adjacency[peer], key) {
			return nil, fmt.Errorf("peer %q outside caller topology", key)
		}
		top.Adjacency[key] = append(top.Adjacency[key], id)
		slices.Sort(top.Adjacency[key])
	}
	top.Adjacency[id] = peers
	meta := topologyMember(m)
	meta.Origin, meta.Scope, meta.ParentRole, meta.TTLTurns = origin, p.Scope, parent, p.TTLTurns
	top.Members = append(top.Members, meta)
	base, ok := e.ws.GetTeam(rec.TeamID)
	if !ok {
		return nil, fmt.Errorf("team %q not found", rec.TeamID)
	}
	// Prepare off the scheduler lock. No half-initialized role is visible.
	prep := &runRuntime{engine: e, team: runTeam(base, top), runID: runID, baseCwd: rec.Cwd, isGitRepo: IsGitRepo(rec.Cwd)}
	if m.WorkspaceMode == config.WorkspaceWorktree && !prep.isGitRepo {
		return nil, fmt.Errorf("worktree requires a git repository")
	}
	if m.Autonomy != "" {
		rec.Autonomy = string(m.Autonomy)
	}
	ag, err := prep.buildMemberRuntime(ctx, rec, e.store.RunDir(runID), m, rt != nil)
	if err != nil {
		return nil, err
	}
	ag.meta = meta
	published := false
	defer func() {
		if !published {
			if ag.mcpToken != "" {
				e.mcpSrv.UnregisterToken(ag.mcpToken)
			}
			e.unlockStagedSkills(filepath.Join(e.store.RunDir(runID), "agents", id, "skills"))
		}
	}()
	var head string
	if rt != nil {
		if ag.effectiveCwd != rec.Cwd {
			head = GitHeadCommit(ag.effectiveCwd)
		}
		rt.queueMu.Lock()
		defer rt.queueMu.Unlock()
		rt.mu.Lock()
		defer rt.mu.Unlock()
		if rt.status != store.RunStatusRunning || rt.pendingCompletion != nil {
			return nil, ErrMembershipConflict
		}
		if caller != nil {
			par := rt.agents[parent]
			if par == nil || par.draining || par.autonomy != ag.autonomy {
				return nil, ErrMembershipConflict
			}
		}
	}
	updated, err := e.store.MutateRun(runID, func(r *store.RunRecord) error {
		if r.TopologyRev != rec.TopologyRev || r.Status != rec.Status {
			return ErrMembershipConflict
		}
		r.Topology = top
		r.TopologyRev++
		r.Agents[id] = prep.snapshotAgentLocked(ag)
		r.Autonomy = computeRunSummaryAutonomy(r.Agents)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if rt != nil {
		if ag.effectiveCwd != rec.Cwd {
			rt.watchedGitDirs[ag.effectiveCwd] = true
			rt.knownGitHeads[ag.effectiveCwd] = head
			rt.gitHeadCheckedAt[ag.effectiveCwd] = time.Now()
		}
		rt.topology = top.Adjacency
		rt.agents[id] = ag
		rt.memberOrder = append(rt.memberOrder, id)
		published = true
	}
	if err := e.membershipEvents(updated, "member_added", id, map[string]any{
		"persona_id": m.Persona, "origin": origin, "scope": meta.Scope, "parent_role": parent, "ttl_turns": meta.TTLTurns, "peers": peers,
	}); err != nil {
		return updated, err
	}
	if strings.TrimSpace(p.InitialTask) != "" {
		err = e.queueMemberMessage(rt, runID, from, id, p.InitialTask, nil, false)
	}
	return updated, err
}

func (e *Engine) membershipEvents(r *store.RunRecord, event, id string, payload map[string]any) error {
	payload["agent_id"] = id
	payload["topology_rev"] = r.TopologyRev
	if _, err := e.store.AppendRunEvent(r.ID, event, id, payload); err != nil {
		return err
	}
	_, err := e.store.AppendRunEvent(r.ID, "topology_updated", "system", map[string]any{"topology_rev": r.TopologyRev, "topology": r.Topology})
	return err
}

// Called with queueMu and mu held for live runs, or wakeMu alone for parked runs.
func (e *Engine) queueMemberMessage(rt *runRuntime, runID, from, to, text string, refs []string, auto bool) error {
	q := queuedMessage{MessageID: store.NewID("msg"), From: from, To: to, Summary: text, Priority: "normal", ArtifactRefs: refs, IsAutoReturn: auto, QueuedAt: time.Now().UTC()}
	if _, err := e.store.AppendRunEvent(runID, "message_queued", from, q); err != nil {
		return err
	}
	if rt != nil {
		rt.inboxes[to] = append(rt.inboxes[to], q)
		rt.wake()
	}
	return nil
}

func (e *Engine) removeMember(ctx context.Context, runID, id, reason string, caller *mcp.AgentContext) (*store.RunRecord, error) {
	if !e.beginRunChange() {
		return nil, ErrDraining
	}
	defer e.drain.changes.Done()
	e.wakeMu.Lock()
	defer e.wakeMu.Unlock()
	rec, rt, err := e.membershipState(ctx, runID, caller)
	if err != nil {
		return nil, err
	}
	if id == rec.Topology.Entry {
		return nil, fmt.Errorf("cannot retire entry role")
	}
	member := findMember(rec.Topology, id)
	if member == nil {
		return nil, fmt.Errorf("%w: agent %q", store.ErrNotFound, id)
	}
	if member.RetiredAt != nil {
		return nil, ErrMembershipConflict
	}
	if caller != nil {
		if id == caller.AgentID || (member.ParentRole != caller.AgentID && !caller.CanComplete) {
			return nil, fmt.Errorf("permission denied: not parent or completer")
		}
		if reason == "" {
			reason = "retired_by_" + caller.AgentID
		}
	}
	if reason == "" {
		reason = "removed_by_user"
	}
	if rt == nil {
		boxes, err := reconstructUndeliveredInboxes(e.store, runID)
		if err != nil {
			return nil, err
		}
		return e.commitRetirement(nil, rec, id, reason, boxes[id])
	}

	// Stop admission and cancel even a turn still waiting for a slot or a
	// workspace lock. Never wait for turn cleanup under either runtime lock.
	rt.queueMu.Lock()
	rt.mu.Lock()
	ag := rt.agents[id]
	if ag == nil || ag.draining || rt.status != store.RunStatusRunning || rt.pendingCompletion != nil {
		rt.mu.Unlock()
		rt.queueMu.Unlock()
		return nil, ErrMembershipConflict
	}
	ag.draining = true
	done := ag.turnDone
	if ag.turnCancel != nil {
		ag.turnCancel()
	}
	rt.mu.Unlock()
	rt.queueMu.Unlock()
	if done != nil {
		// The cancelled turn may itself be inside a membership tool.
		e.wakeMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			rt.mu.Lock()
			ag.draining = false
			rt.mu.Unlock()
			rt.wake()
			e.wakeMu.Lock()
			return nil, ctx.Err()
		}
		e.wakeMu.Lock()
	}
	return rt.retireMember(ag, reason, "", rec)
}

func (rt *runRuntime) retireAfterTurn(ag *agentRuntime, obs *activeTurnObservation, text string) bool {
	if ag.meta.Scope != store.MemberScopeTemporary {
		return false
	}
	rt.mu.Lock()
	if ag.draining || rt.status != store.RunStatusRunning {
		rt.mu.Unlock()
		return true
	}
	reason := ""
	if obs.reported {
		reason = "reported_to_parent"
		text = ""
	} else if ag.turnsCompleted >= ag.meta.TTLTurns {
		reason = "ttl_exhausted"
		if strings.TrimSpace(text) == "" {
			text = "(no final output)"
		}
	}
	if reason == "" {
		rt.mu.Unlock()
		return false
	}
	ag.draining = true
	rt.mu.Unlock()
	if _, err := rt.retireMember(ag, reason, text, nil); err != nil {
		log.Printf("run %s: retire temporary member %s: %v", rt.runID, ag.id, err)
	}
	return true
}

func (rt *runRuntime) retireMember(ag *agentRuntime, reason, text string, rec *store.RunRecord) (*store.RunRecord, error) {
	retired := false
	var sess adapter.AgentSession
	defer func() {
		if sess != nil {
			if err := rt.closeDetached(sess); err != nil {
				log.Printf("close retired session %s: %v", ag.id, err)
			}
		}
		if retired {
			rt.engine.unlockStagedSkills(filepath.Join(rt.engine.store.RunDir(rt.runID), "agents", ag.id, "skills"))
		}
	}()
	rt.queueMu.Lock()
	defer rt.queueMu.Unlock()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	defer func() { ag.draining = false }()
	if rt.status != store.RunStatusRunning || rt.pendingCompletion != nil {
		return nil, ErrMembershipConflict
	}
	if rec == nil {
		rec = &store.RunRecord{ID: rt.runID}
	}
	updated, err := rt.engine.commitRetirement(rt, rec, ag.id, reason, rt.inboxes[ag.id])
	if updated == nil {
		return nil, err
	}
	retired = true
	sess = ag.detachSessionLocked()
	if sess != nil {
		rt.closingProcs++
	}
	rt.signalProcessesLocked()
	rt.engine.mcpSrv.UnregisterToken(ag.mcpToken)
	rt.topology = make(runTopology, len(updated.Topology.Adjacency))
	for id, peers := range updated.Topology.Adjacency {
		rt.topology[id] = slices.Clone(peers)
	}
	delete(rt.agents, ag.id)
	delete(rt.inboxes, ag.id)
	rt.memberOrder = slices.DeleteFunc(rt.memberOrder, func(id string) bool { return id == ag.id })
	if ag.effectiveCwd != rt.baseCwd {
		delete(rt.watchedGitDirs, ag.effectiveCwd)
		delete(rt.knownGitHeads, ag.effectiveCwd)
		delete(rt.gitHeadCheckedAt, ag.effectiveCwd)
	}
	rt.wake()
	if text != "" {
		parent := ag.meta.ParentRole
		if rt.agents[parent] == nil {
			parent = rt.entryID
		}
		summary := fmt.Sprintf("[%s: ttl_exhausted] %s", ag.id, truncateRunes(text, mcp.MaxTeamSendRunes))
		err = errors.Join(err, rt.engine.queueMemberMessage(rt, rt.runID, ag.id, parent, summary, nil, true))
	}
	return updated, err
}

// The store supplies a private copy. Drop edges on that copy and publish the
// replacement only after the revision and retired snapshot have been saved.
func (e *Engine) commitRetirement(rt *runRuntime, rec *store.RunRecord, id, reason string, box []queuedMessage) (*store.RunRecord, error) {
	now := time.Now().UTC()
	updated, err := e.store.MutateRun(rec.ID, func(r *store.RunRecord) error {
		if r.Topology == nil {
			r.Topology = rec.Topology
		}
		m := findMember(r.Topology, id)
		if m == nil || m.RetiredAt != nil || r.Status.IsTerminal() {
			return ErrMembershipConflict
		}
		m.RetiredAt, m.RetireReason = &now, reason
		adj := r.Topology.Adjacency
		m.LastPeers = adj[id]
		delete(adj, id)
		for key, peers := range adj {
			adj[key] = slices.DeleteFunc(peers, func(p string) bool { return p == id })
		}
		snap := r.Agents[id]
		if rt != nil {
			snap = rt.snapshotAgentLocked(rt.agents[id])
		}
		snap.Status, snap.CurrentTool, snap.UpdatedAt = store.AgentStatusRetired, "", now
		snap.RetiredAt, snap.RetireReason = &now, reason
		r.Agents[id] = snap
		r.TopologyRev++
		r.Autonomy = computeRunSummaryAutonomy(r.Agents)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(box) > 0 {
		ids := make([]string, 0, len(box))
		for _, q := range box {
			to := q.From
			if _, ok := updated.Topology.Adjacency[to]; !ok {
				to = updated.Topology.Entry
			}
			summary := fmt.Sprintf("[Undelivered to retired %s] %s", id, q.Summary)
			if err := e.queueMemberMessage(rt, rec.ID, "system", to, summary, q.ArtifactRefs, true); err != nil {
				return updated, err
			}
			ids = append(ids, q.MessageID)
		}
		// Consume the original IDs in the same format used by crash recovery.
		if _, err = e.store.AppendRunEvent(rec.ID, "message_delivered", id, map[string]any{
			"agent_id": id, "message_ids": ids, "count": len(ids), "returned": true,
		}); err != nil {
			return updated, err
		}
	}
	return updated, e.membershipEvents(updated, "member_removed", id, map[string]any{
		"reason": reason, "retired_at": now, "returned_messages": len(box),
	})
}
