package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/mcp"
	"harness/internal/store"
)

func (rt *runRuntime) registerMember(m config.TeamMember, hasMeta bool) (string, error) {
	return rt.engine.mcpSrv.RegisterAgent(mcp.AgentContext{
		RunID:          rt.runID,
		AgentID:        m.ID,
		IsTeamRun:      true,
		CanComplete:    m.CanComplete,
		CanSpawn:       m.CanSpawn,
		AllowWorktree:  rt.isGitRepo,
		HasHarnessMeta: hasMeta,
	})
}

func (e *Engine) normalizeAndValidateMemberOverride(ov store.RunMemberOverride) (store.RunMemberOverride, bool, error) {
	ov.PersonaID = strings.TrimSpace(ov.PersonaID)
	if ov.PersonaID != "" {
		if _, ok := e.ws.GetPersona(ov.PersonaID); !ok {
			return store.RunMemberOverride{}, false, fmt.Errorf("unknown persona %q", ov.PersonaID)
		}
	}
	ov.Backend = strings.TrimSpace(ov.Backend)
	ov.Model = strings.TrimSpace(ov.Model)
	ov.Effort = strings.TrimSpace(ov.Effort)
	ov.Autonomy = strings.TrimSpace(ov.Autonomy)
	if ov.Autonomy != "" {
		if strings.EqualFold(ov.Autonomy, "inherit") || strings.EqualFold(ov.Autonomy, "team-default") {
			ov.Autonomy = ""
		} else {
			if !adapter.IsValidAutonomyMode(ov.Autonomy) {
				return store.RunMemberOverride{}, false, fmt.Errorf("invalid autonomy mode %q", ov.Autonomy)
			}
			ov.Autonomy = string(adapter.NormalizeAutonomyMode(ov.Autonomy))
		}
	}
	if ov.Skills != nil {
		cleaned := make([]string, 0, len(*ov.Skills))
		seen := make(map[string]bool, len(*ov.Skills))
		for _, rawSk := range *ov.Skills {
			sk := strings.TrimSpace(rawSk)
			if sk == "" || seen[sk] {
				continue
			}
			if _, ok := e.ws.GetSkill(sk); !ok {
				return store.RunMemberOverride{}, false, fmt.Errorf("unknown skill %q", sk)
			}
			seen[sk] = true
			cleaned = append(cleaned, sk)
		}
		ov.Skills = &cleaned
	}
	nonEmpty := ov.PersonaID != "" || ov.Backend != "" || ov.Model != "" || ov.Effort != "" || ov.Autonomy != "" || ov.Skills != nil
	return ov, nonEmpty, nil
}

func (e *Engine) normalizeAndValidateMemberOverrides(team *config.Team, raw map[string]store.RunMemberOverride) (map[string]store.RunMemberOverride, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]store.RunMemberOverride, len(raw))
	for rawAgentID, ov := range raw {
		agentID := strings.TrimSpace(rawAgentID)
		if agentID == "" {
			return nil, fmt.Errorf("member_overrides contains an empty agent_id")
		}
		if _, exists := team.MemberByID(agentID); !exists {
			return nil, fmt.Errorf("member_overrides references unknown agent %q in team %q", agentID, team.ID)
		}
		normOv, nonEmpty, err := e.normalizeAndValidateMemberOverride(ov)
		if err != nil {
			return nil, fmt.Errorf("member_overrides[%q]: %w", agentID, err)
		}
		if nonEmpty {
			out[agentID] = normOv
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func (e *Engine) resolveMemberWithOverride(
	team *config.Team,
	member config.TeamMember,
	profileSet string,
	ov store.RunMemberOverride,
	hasOv bool,
) (config.TeamMember, *config.ResolvedMember, error) {
	teamForResolve := team
	if hasOv && ov.PersonaID != "" {
		member.Persona = ov.PersonaID
		teamCopy := *team
		membersCopy := make([]config.TeamMember, len(team.Members))
		copy(membersCopy, team.Members)
		for i := range membersCopy {
			if membersCopy[i].ID == member.ID {
				membersCopy[i].Persona = ov.PersonaID
				break
			}
		}
		teamCopy.Members = membersCopy
		teamForResolve = &teamCopy
	}

	res, err := e.ws.ResolveMember(teamForResolve, member.ID, profileSet)
	if err != nil {
		return member, nil, err
	}
	if !hasOv {
		return member, res, nil
	}

	if ov.PersonaID != "" {
		p, ok := e.ws.GetPersona(ov.PersonaID)
		if !ok {
			return member, nil, fmt.Errorf("persona %q not found", ov.PersonaID)
		}
		member.Persona = ov.PersonaID
		res.PersonaID = ov.PersonaID
		res.Persona = p
	}
	if ov.Backend != "" {
		res.Backend = ov.Backend
	}
	if ov.Model != "" {
		res.Model = ov.Model
	}
	if ov.Effort != "" {
		res.Effort = ov.Effort
	}
	if ov.Autonomy != "" {
		res.Autonomy = config.AutonomyMode(adapter.NormalizeAutonomyMode(ov.Autonomy))
	}
	if ov.Skills != nil {
		res.Skills = append([]string(nil), (*ov.Skills)...)
		res.Env, res.MissingEnv = e.ws.ResolveSkillEnv(res.Skills)
		extMCPs, mcpErr := e.ws.ResolveExternalMCPs(res.Skills, member.MCPServers)
		if mcpErr != nil {
			return member, nil, fmt.Errorf("member %q external MCPs: %w", member.ID, mcpErr)
		}
		res.ExternalMCPs = extMCPs
	}
	return member, res, nil
}

func mergeMemberOverride(base, patch store.RunMemberOverride, clearAutonomy bool) store.RunMemberOverride {
	out := base
	if base.Skills != nil {
		cp := append([]string(nil), (*base.Skills)...)
		out.Skills = &cp
	}
	if patch.PersonaID != "" {
		out.PersonaID = patch.PersonaID
	}
	if patch.Backend != "" {
		out.Backend = patch.Backend
	}
	if patch.Model != "" {
		out.Model = patch.Model
	}
	if patch.Effort != "" {
		out.Effort = patch.Effort
	}
	if clearAutonomy {
		out.Autonomy = ""
	} else if patch.Autonomy != "" {
		out.Autonomy = patch.Autonomy
	}
	if patch.Skills != nil {
		cp := append([]string(nil), (*patch.Skills)...)
		out.Skills = &cp
	}
	return out
}

// SetRunAutonomy updates the autonomy mode on one agent (or all agents when targetAgentID == "")
// of an active, waiting_user, paused, or completed/stopped Team Run, updating live sessions via SetAutonomy
// and auto-approving pending permissions when switching into full-access.
func (e *Engine) SetRunAutonomy(ctx context.Context, runID string, targetAgentID string, autonomy string) (*store.RunRecord, error) {
	raw := strings.TrimSpace(autonomy)
	if raw == "" || !adapter.IsValidAutonomyMode(raw) {
		return nil, fmt.Errorf("invalid autonomy mode %q", autonomy)
	}
	norm := adapter.NormalizeAutonomyMode(raw)
	target := strings.TrimSpace(targetAgentID)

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
				return nil, ctx.Err()
			}
			active = false
			rt = nil
		}
	}

	if active {
		type liveTarget struct {
			ag           *agentRuntime
			sess         adapter.AgentSession
			pendingReqID string
		}
		var targets []liveTarget

		rt.mu.Lock()
		if rt.status.IsTerminal() {
			rt.mu.Unlock()
			active = false
		} else if target != "" {
			ag, exists := rt.agents[target]
			if !exists || ag.draining {
				rt.mu.Unlock()
				return nil, fmt.Errorf("agent %q not found in run %q", target, runID)
			}
			ag.autonomy = norm
			targets = append(targets, liveTarget{
				ag:           ag,
				sess:         ag.session,
				pendingReqID: ag.pendingPermReqID,
			})
			rt.mu.Unlock()
		} else {
			rt.autonomy = norm
			for _, id := range rt.memberOrder {
				ag := rt.agents[id]
				ag.autonomy = norm
				targets = append(targets, liveTarget{
					ag:           ag,
					sess:         ag.session,
					pendingReqID: ag.pendingPermReqID,
				})
			}
			rt.mu.Unlock()
		}

		if active {
			for _, item := range targets {
				if item.sess != nil {
					_ = item.sess.SetAutonomy(ctx, norm)
					if norm == adapter.AutonomyFullAuto && item.pendingReqID != "" {
						_ = item.sess.ResolvePermission(ctx, item.pendingReqID, true)
					}
				}
				rt.syncAgentToStore(item.ag)
			}

			updated, err := e.store.MutateRun(runID, func(r *store.RunRecord) error {
				if len(r.MemberOverrides) > 0 {
					if target != "" {
						if ov, ok := r.MemberOverrides[target]; ok && ov.Autonomy != "" {
							ov.Autonomy = string(norm)
							r.MemberOverrides[target] = ov
						}
					} else {
						for id, ov := range r.MemberOverrides {
							if ov.Autonomy != "" {
								ov.Autonomy = string(norm)
								r.MemberOverrides[id] = ov
							}
						}
					}
				}
				r.Autonomy = computeRunSummaryAutonomy(r.Agents)
				return nil
			})
			if err != nil {
				return nil, err
			}

			actor := "system"
			if target != "" {
				actor = target
			}
			_, _ = e.store.AppendRunEvent(runID, "autonomy_updated", actor, map[string]any{
				"autonomy": string(norm),
				"agent_id": target,
			})
			return updated, nil
		}
	}

	// Non-active (completed, waiting_user, paused, stopped, or failed) run on disk
	rec, err := e.store.GetRun(runID)
	if err != nil {
		return nil, err
	}
	if target != "" {
		if snap, exists := rec.Agents[target]; !exists || snap.RetiredAt != nil {
			return nil, fmt.Errorf("agent %q not found in run %q", target, runID)
		}
	}

	updated, err := e.store.MutateRun(runID, func(r *store.RunRecord) error {
		if target != "" {
			snap := r.Agents[target]
			snap.Autonomy = string(norm)
			snap.UpdatedAt = time.Now().UTC()
			r.Agents[target] = snap
			if len(r.MemberOverrides) > 0 {
				if ov, ok := r.MemberOverrides[target]; ok && ov.Autonomy != "" {
					ov.Autonomy = string(norm)
					r.MemberOverrides[target] = ov
				}
			}
		} else {
			now := time.Now().UTC()
			for id, snap := range r.Agents {
				if snap.RetiredAt != nil {
					continue
				}
				snap.Autonomy = string(norm)
				snap.UpdatedAt = now
				r.Agents[id] = snap
			}
			for id, ov := range r.MemberOverrides {
				if ov.Autonomy != "" {
					ov.Autonomy = string(norm)
					r.MemberOverrides[id] = ov
				}
			}
		}
		if len(r.Agents) == 0 {
			r.Autonomy = string(norm)
		} else {
			r.Autonomy = computeRunSummaryAutonomy(r.Agents)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	actor := "system"
	if target != "" {
		actor = target
	}
	_, _ = e.store.AppendRunEvent(runID, "autonomy_updated", actor, map[string]any{
		"autonomy": string(norm),
		"agent_id": target,
	})
	return updated, nil
}

// UpdateRunMember dynamically updates persona, backend, model, effort, autonomy, or skills for a specific role
// in an active, paused, waiting_user, or completed Team Run.
// Same-backend model/effort changes execute live via sess.SetModel; changing backend, persona, or skills closes
// any live session and resets ProviderSessionID while preserving history so ContextHydrator bridges the next turn.
func (e *Engine) UpdateRunMember(ctx context.Context, runID, agentID string, patch store.RunMemberOverride) (*store.RunRecord, error) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return nil, fmt.Errorf("agent_id is required")
	}

	rawAutonomy := strings.TrimSpace(patch.Autonomy)
	clearAutonomy := strings.EqualFold(rawAutonomy, "inherit") || strings.EqualFold(rawAutonomy, "team-default")
	normPatch, _, err := e.normalizeAndValidateMemberOverride(patch)
	if err != nil {
		return nil, err
	}

	e.wakeMu.Lock()
	defer e.wakeMu.Unlock()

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
				return nil, ctx.Err()
			}
			active = false
			rt = nil
		}
	}

	rec, err := e.store.GetRun(runID)
	if err != nil {
		return nil, err
	}
	team, ok := e.ws.GetTeam(rec.TeamID)
	if !ok {
		return nil, fmt.Errorf("team %q not found", rec.TeamID)
	}
	team = runTeam(team, rec.Topology)
	baseMember, exists := team.MemberByID(agentID)
	if !exists {
		return nil, fmt.Errorf("agent %q not found in run %q (team %q)", agentID, runID, team.ID)
	}

	merged := mergeMemberOverride(rec.MemberOverrides[agentID], normPatch, clearAutonomy)
	profileSet := e.ws.EffectiveProfileSet(rec.ProfileSet)
	effMember, res, err := e.resolveMemberWithOverride(team, *baseMember, profileSet, merged, true)
	if err != nil {
		return nil, err
	}

	if active {
		rt.mu.Lock()
		if rt.status.IsTerminal() {
			rt.mu.Unlock()
			active = false
		}
	}

	if active {
		ag, exists := rt.agents[agentID]
		if !exists || ag.draining {
			rt.mu.Unlock()
			return nil, fmt.Errorf("agent %q not found in run %q", agentID, runID)
		}

		oldPersonaID := ag.member.Persona
		oldBackend := ag.resolved.Backend
		oldModel := ag.resolved.Model
		oldEffort := ag.resolved.Effort
		oldAutonomy := ag.autonomy
		oldSkills := append([]string(nil), ag.resolved.Skills...)
		oldHasMeta := ag.hasHarnessMeta
		oldToken := ag.mcpToken
		rt.mu.Unlock()

		backendChanged := !strings.EqualFold(oldBackend, res.Backend)
		personaChanged := oldPersonaID != effMember.Persona
		skillsChanged := !equalStringSlices(oldSkills, res.Skills)
		needSessionReset := backendChanged || personaChanged || skillsChanged

		var newAutonomy adapter.AutonomyMode
		switch {
		case normPatch.Autonomy != "":
			newAutonomy = adapter.NormalizeAutonomyMode(normPatch.Autonomy)
		case clearAutonomy:
			newAutonomy = adapter.NormalizeAutonomyMode(string(res.Autonomy))
		case merged.Autonomy != "":
			newAutonomy = adapter.NormalizeAutonomyMode(merged.Autonomy)
		case personaChanged:
			newAutonomy = adapter.NormalizeAutonomyMode(string(res.Autonomy))
		default:
			newAutonomy = oldAutonomy
		}
		if newAutonomy == "" {
			newAutonomy = adapter.AutonomyWorkspaceAuto
		}

		modelOrEffortChanged := !strings.EqualFold(oldModel, res.Model) || !strings.EqualFold(oldEffort, res.Effort) ||
			normPatch.Model != "" || normPatch.Effort != ""
		autonomyChanged := newAutonomy != oldAutonomy || normPatch.Autonomy != "" || clearAutonomy

		var newStaged []StagedSkill
		var newRODirs []string
		newHasMeta := hasHarnessMetaSkill(res.Skills)
		var newMCPTok string
		if skillsChanged {
			agentSkillsDir := filepath.Join(e.store.RunDir(runID), "agents", agentID, "skills")
			var sErr error
			newStaged, newRODirs, sErr = e.stageSkills(agentSkillsDir, res.Skills)
			if sErr != nil {
				return nil, sErr
			}
			if newHasMeta != oldHasMeta {
				tok, tErr := rt.registerMember(effMember, newHasMeta)
				if tErr != nil {
					return nil, tErr
				}
				newMCPTok = tok
			}
		}

		var oldSess adapter.AgentSession
		var liveSess adapter.AgentSession
		var pendingReqID string

		rt.mu.Lock()
		if rt.agents[agentID] != ag || ag.draining {
			rt.mu.Unlock()
			if newMCPTok != "" {
				e.mcpSrv.UnregisterToken(newMCPTok)
			}
			return nil, ErrMembershipConflict
		}
		if rt.status != store.RunStatusRunning && rt.status != store.RunStatusWrappingUp {
			rt.mu.Unlock()
			if newMCPTok != "" {
				e.mcpSrv.UnregisterToken(newMCPTok)
			}
			active = false
		} else {
			if ag.lastBackend != "" && !strings.EqualFold(ag.lastBackend, res.Backend) {
				backendChanged = true
				needSessionReset = true
			}
			ag.member = effMember
			ag.resolved = res
			ag.autonomy = newAutonomy
			if skillsChanged {
				ag.stagedSkills = newStaged
				ag.readOnlySkillDirs = newRODirs
				ag.hasHarnessMeta = newHasMeta
				if newMCPTok != "" {
					e.mcpSrv.UnregisterToken(oldToken)
					ag.mcpToken = newMCPTok
				}
			}
			if needSessionReset {
				oldSess = ag.session
				if oldSess != nil {
					rt.closingProcs++
				}
				ag.session = nil
				ag.providerSessionID = ""
				if !ag.inTurn {
					ag.status = store.AgentStatusIdle
				}
			} else {
				liveSess = ag.session
				pendingReqID = ag.pendingPermReqID
			}
			rt.mu.Unlock()
		}

		if active {
			if oldSess != nil {
				_ = rt.closeDetached(oldSess)
			} else if liveSess != nil {
				if modelOrEffortChanged {
					_ = liveSess.SetModel(ctx, res.Model, res.Effort)
				}
				if autonomyChanged {
					_ = liveSess.SetAutonomy(ctx, newAutonomy)
					if newAutonomy == adapter.AutonomyFullAuto && pendingReqID != "" {
						_ = liveSess.ResolvePermission(ctx, pendingReqID, true)
					}
				}
			}

			rt.mu.Lock()
			snap := rt.snapshotAgentLocked(ag)
			rt.mu.Unlock()

			updated, err := e.store.MutateRun(runID, func(r *store.RunRecord) error {
				if r.MemberOverrides == nil {
					r.MemberOverrides = make(map[string]store.RunMemberOverride)
				}
				if r.Agents[agentID].RetiredAt != nil {
					return ErrMembershipConflict
				}
				r.MemberOverrides[agentID] = merged
				applyTopologyOverride(r.Topology, agentID, merged)
				if r.Agents == nil {
					r.Agents = make(map[string]store.AgentStateSnapshot)
				}
				r.Agents[agentID] = snap
				r.Autonomy = computeRunSummaryAutonomy(r.Agents)
				return nil
			})
			if err != nil {
				return nil, err
			}

			rt.mu.Lock()
			rt.autonomy = adapter.AutonomyMode(updated.Autonomy)
			rt.mu.Unlock()

			_, _ = e.store.AppendRunEvent(runID, "member_updated", agentID, map[string]any{
				"agent_id":        agentID,
				"persona_id":      effMember.Persona,
				"backend":         res.Backend,
				"model":           res.Model,
				"effort":          res.Effort,
				"autonomy":        string(newAutonomy),
				"skills":          res.Skills,
				"backend_changed": backendChanged,
				"session_reset":   needSessionReset,
			})
			return updated, nil
		}
	}

	// Inactive (paused, waiting_user, completed, stopped, or failed) run on disk
	prevSnap, hasSnap := rec.Agents[agentID]
	prevSkills := baseMember.Skills
	if prevOv, ok := rec.MemberOverrides[agentID]; ok && prevOv.Skills != nil {
		prevSkills = *prevOv.Skills
	}

	backendChanged := hasSnap && ((prevSnap.Backend != "" && !strings.EqualFold(prevSnap.Backend, res.Backend)) ||
		(prevSnap.LastProviderBackend != "" && !strings.EqualFold(prevSnap.LastProviderBackend, res.Backend)))
	personaChanged := hasSnap && prevSnap.PersonaID != "" && prevSnap.PersonaID != effMember.Persona
	skillsChanged := normPatch.Skills != nil && !equalStringSlices(prevSkills, res.Skills)
	needSessionReset := backendChanged || personaChanged || skillsChanged

	var newAutonomy adapter.AutonomyMode
	switch {
	case normPatch.Autonomy != "":
		newAutonomy = adapter.NormalizeAutonomyMode(normPatch.Autonomy)
	case clearAutonomy:
		newAutonomy = adapter.NormalizeAutonomyMode(string(res.Autonomy))
	case merged.Autonomy != "":
		newAutonomy = adapter.NormalizeAutonomyMode(merged.Autonomy)
	case hasSnap && strings.TrimSpace(prevSnap.Autonomy) != "" && !personaChanged:
		newAutonomy = adapter.NormalizeAutonomyMode(prevSnap.Autonomy)
	default:
		newAutonomy = adapter.NormalizeAutonomyMode(string(res.Autonomy))
	}
	if newAutonomy == "" {
		newAutonomy = adapter.AutonomyWorkspaceAuto
	}

	updated, err := e.store.MutateRun(runID, func(r *store.RunRecord) error {
		if r.MemberOverrides == nil {
			r.MemberOverrides = make(map[string]store.RunMemberOverride)
		}
		r.MemberOverrides[agentID] = merged
		applyTopologyOverride(r.Topology, agentID, merged)
		if r.Agents == nil {
			r.Agents = make(map[string]store.AgentStateSnapshot)
		}
		snap := r.Agents[agentID]
		snap.AgentID = agentID
		snap.PersonaID = effMember.Persona
		snap.Backend = res.Backend
		snap.Model = res.Model
		snap.Effort = res.Effort
		snap.Autonomy = string(newAutonomy)
		snap.CanComplete = effMember.CanComplete
		snap.UpdatedAt = time.Now().UTC()
		if snap.Status == "" {
			snap.Status = store.AgentStatusIdle
		}
		if needSessionReset {
			snap.ProviderSessionID = ""
			if snap.Status == store.AgentStatusHibernated {
				snap.Status = store.AgentStatusIdle
			}
		}
		r.Agents[agentID] = snap
		r.Autonomy = computeRunSummaryAutonomy(r.Agents)
		return nil
	})
	if err != nil {
		return nil, err
	}

	_, _ = e.store.AppendRunEvent(runID, "member_updated", agentID, map[string]any{
		"agent_id":        agentID,
		"persona_id":      effMember.Persona,
		"backend":         res.Backend,
		"model":           res.Model,
		"effort":          res.Effort,
		"autonomy":        string(newAutonomy),
		"skills":          res.Skills,
		"backend_changed": backendChanged,
		"session_reset":   needSessionReset,
	})
	return updated, nil
}

// ResolveRunPermission approves or denies an interactive tool permission prompt for agentID in runID.
func (e *Engine) ResolveRunPermission(ctx context.Context, runID, agentID, requestID string, allow bool) error {
	rt, err := e.getActiveRun(runID)
	if err != nil {
		return err
	}
	rt.mu.Lock()
	ag, ok := rt.agents[agentID]
	var sess adapter.AgentSession
	if ok {
		sess = ag.session
	}
	rt.mu.Unlock()
	if !ok || sess == nil {
		return fmt.Errorf("agent %q has no active session in run %q", agentID, runID)
	}
	return sess.ResolvePermission(ctx, requestID, allow)
}
