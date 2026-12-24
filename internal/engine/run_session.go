package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/store"
)

var errStaleSession = errors.New("agent session superseded during startup")

func (rt *runRuntime) canDispatchLocked(id string) bool {
	return rt.pendingCompletion == nil && (rt.status == store.RunStatusRunning ||
		rt.status == store.RunStatusWrappingUp && id == rt.entryID)
}

func (rt *runRuntime) prepareAgentSession(ctx context.Context, ag *agentRuntime) (adapter.AgentSession, string, error) {
	rt.mu.Lock()
	if !rt.canDispatchLocked(ag.id) || ctx.Err() != nil {
		rt.mu.Unlock()
		return nil, "", errStaleSession
	}
	// Check reset_every_n_turns before reusing live or saved session!
	forceReset := false
	resetReason := ""
	if ag.resolved.SessionScope == config.SessionScopePerCycle && ag.turnsCompleted > 0 {
		forceReset = true
		resetReason = "per_cycle"
	} else if ag.resolved.SessionScope == config.SessionScopeResetEveryNTurns && ag.resolved.ResetTurns > 0 && ag.turnsInScope >= ag.resolved.ResetTurns {
		forceReset = true
		resetReason = fmt.Sprintf("reset_every_%d_turns", ag.resolved.ResetTurns)
	}

	var staleSess adapter.AgentSession
	if forceReset {
		staleSess = ag.session
		ag.session = nil
		ag.providerSessionID = ""
		ag.turnsInScope = 0
	} else if ag.session != nil && strings.EqualFold(ag.lastBackend, ag.resolved.Backend) {
		existing := ag.session
		rt.mu.Unlock()
		return existing, "", nil
	} else if ag.session != nil {
		staleSess = ag.session
		ag.session = nil
	}

	if staleSess != nil {
		rt.closingProcs++
	}
	slot := ag.currentSlot
	prevBackend := ag.lastBackend
	savedSID := ag.providerSessionID
	role, member := ag.resolved, ag.member
	topology := rt.topology
	staged, roDirs := ag.stagedSkills, ag.readOnlySkillDirs
	hasMeta, token := ag.hasHarnessMeta, ag.mcpToken
	agAutonomy := ag.autonomy
	agTurns := ag.turnsCompleted
	followUp := rt.isFollowUpRound
	rt.mu.Unlock()
	if agAutonomy == "" {
		agAutonomy = adapter.AutonomyWorkspaceAuto
	}

	if staleSess != nil {
		_ = rt.closeDetached(staleSess)
		if resetReason != "" {
			_, _ = rt.engine.store.AppendRunEvent(rt.runID, "session_reset", ag.id, map[string]string{"reason": resetReason})
		}
	}

	ad, ok := rt.engine.GetAdapter(role.Backend)
	if !ok {
		return nil, "", fmt.Errorf("backend adapter %q is not registered", role.Backend)
	}

	canNativeResume := rt.engine.hydrator.ShouldNativeResume(prevBackend, role.Backend, savedSID, forceReset)
	resumeID := ""
	hydratedBrief := ""
	if canNativeResume {
		resumeID = savedSID
	} else if agTurns > 0 || prevBackend != "" || followUp {
		artifacts, _ := rt.engine.store.ListArtifacts(rt.runID)
		events, _ := rt.engine.store.ReadRunEvents(rt.runID, 0)
		reason := "context_hydration"
		if resetReason != "" {
			reason = resetReason
		} else if prevBackend != "" && !strings.EqualFold(prevBackend, role.Backend) {
			reason = fmt.Sprintf("provider_switch_%s_to_%s", prevBackend, role.Backend)
		} else if agTurns == 0 && prevBackend == "" && followUp {
			reason = "follow_up_onboarding"
		}
		hydratedBrief = rt.engine.hydrator.BuildHydratedBrief(reason, artifacts, events, ag.id)
	}

	sysEnvelope := rt.engine.hydrator.BuildSystemEnvelope(SystemEnvelopeInput{
		IsTeamRun:       true,
		TeamName:        rt.team.Name,
		Goal:            rt.goal,
		RoleID:          ag.id,
		Persona:         role.Persona,
		ContextPaths:    rt.ContextPaths,
		FocusFiles:      rt.FocusFiles,
		Cwd:             ag.effectiveCwd,
		WorkspaceAccess: role.WorkspaceAccess,
		AllowedPeers:    topology.allowedPeers(ag.id),
		CanComplete:     member.CanComplete,
		CanSpawn:        member.CanSpawn,
		AllowWorktree:   ag.allowWorktree,
		HasHarnessMeta:  hasMeta,
		StagedSkills:    staged,
	})

	sessCfg := adapter.SessionConfig{
		RunID:                   rt.runID,
		AgentID:                 ag.id,
		AdditionalDirs:          contextDirs(ag.effectiveCwd, rt.ContextPaths, rt.FocusFiles),
		Cwd:                     ag.effectiveCwd,
		ReadOnlySkillDirs:       roDirs,
		Env:                     role.Env,
		Model:                   role.Model,
		Effort:                  role.Effort,
		Autonomy:                agAutonomy,
		Unattended:              rt.unattended,
		WorkspaceAccess:         string(role.WorkspaceAccess),
		DisableBuiltinSubagents: true,
		IsolateGlobalMCP:        true,
		ResumeProviderSessionID: resumeID,
		BootstrapBrief:          hydratedBrief,
		SystemPromptAppend:      sysEnvelope,
		CoordinationMCP: &adapter.MCPClientConfig{
			ServerName:  "harness",
			EndpointURL: rt.engine.MCPEndpointURL(),
			BearerToken: token,
		},
		ExternalMCPs: toAdapterExternalMCPs(role.ExternalMCPs),
		OnPermissionRequest: func(_ context.Context, req adapter.PermissionRequest) {
			// Release max_concurrency semaphore AND Cwd lock while blocked awaiting human approval!
			rt.mu.Lock()
			curSlot := ag.currentSlot
			if curSlot == nil || ag.currentObs == nil || ag.currentObs.ctx.Err() != nil {
				rt.mu.Unlock()
				return
			}
			ag.status = store.AgentStatusWaitingApproval
			ag.pendingPermReqID = req.RequestID
			rt.mu.Unlock()
			curSlot.release()
			rt.syncAgentToStore(ag)
			rt.notifyCurator(CuratorNotification{Event: "permission_requested", Status: store.AgentStatusWaitingApproval,
				AgentID: ag.id, RequestID: req.RequestID, ToolName: req.ToolName, Summary: req.Title})
		},
		OnPermissionResolved: func(id string, _ bool) {
			rt.mu.Lock()
			slot, obs := ag.currentSlot, ag.currentObs
			if slot == nil || obs == nil || ag.pendingPermReqID != id {
				rt.mu.Unlock()
				return
			}
			ag.pendingPermReqID = ""
			rt.mu.Unlock()

			// The session may outlive many turns. Its startup context is
			// already cancelled on the second and subsequent approvals.
			if err := slot.acquire(obs.ctx); err != nil {
				obs.cancel()
				// This callback cannot return an error to the adapter. Retire
				// the session before it can send an approval without the lock.
				rt.mu.Lock()
				var stale adapter.AgentSession
				if ag.currentObs == obs {
					stale, ag.session = ag.session, nil
					if stale != nil {
						rt.closingProcs++
					}
				}
				rt.mu.Unlock()
				if stale != nil {
					if closeErr := rt.closeDetached(stale); closeErr != nil {
						log.Printf("close session after permission failure: %v", closeErr)
					}
				}
				log.Printf("run %s agent %s: reacquire permission slot: %v", rt.runID, ag.id, err)
				return
			}
			rt.mu.Lock()
			if ag.currentObs != obs || obs.ctx.Err() != nil {
				rt.mu.Unlock()
				slot.release()
				return
			}
			ag.status = store.AgentStatusThinking
			rt.mu.Unlock()
			rt.syncAgentToStore(ag)
		},
	}

	if err := rt.reserveProcess(ctx, ag.id, slot); err != nil {
		return nil, "", err
	}
	reserved := true
	defer func() {
		if reserved {
			rt.mu.Lock()
			rt.startingProcs--
			rt.signalProcessesLocked()
			rt.mu.Unlock()
		}
	}()
	sess, err := ad.StartSession(ctx, sessCfg)
	if err != nil {
		return nil, "", err
	}

	rt.mu.Lock()
	if !rt.canDispatchLocked(ag.id) || ctx.Err() != nil || role != ag.resolved || agAutonomy != ag.autonomy {
		rt.mu.Unlock()
		if err := sess.Close(); err != nil {
			log.Printf("close superseded session %s: %v", ag.id, err)
		}
		return nil, "", errStaleSession
	}
	rt.startingProcs--
	reserved = false
	ag.session = sess
	rt.signalProcessesLocked()
	ag.lastBackend = ag.resolved.Backend
	if sid := sess.ProviderSessionID(); sid != "" {
		ag.providerSessionID = sid
	}
	rt.mu.Unlock()

	if resumeID != "" {
		_, _ = rt.engine.store.AppendRunEvent(rt.runID, "agent_resumed", ag.id, map[string]string{"provider_session_id": sess.ProviderSessionID()})
	}
	return sess, hydratedBrief, nil
}

// detachSessionLocked transfers ownership to the caller. Preserve the native
// resume ID under rt.mu and close the returned session after releasing rt.mu.
func (ag *agentRuntime) detachSessionLocked() adapter.AgentSession {
	sess := ag.session
	if sess != nil {
		if sid := sess.ProviderSessionID(); sid != "" {
			ag.providerSessionID = sid
		}
		ag.session = nil
	}
	return sess
}

func (rt *runRuntime) signalProcessesLocked() {
	if rt.procChanged != nil {
		close(rt.procChanged)
		rt.procChanged = nil
	}
}

// A detached process still occupies a slot until Close returns.
func (rt *runRuntime) closeDetached(sess adapter.AgentSession) error {
	err := sess.Close()
	rt.mu.Lock()
	rt.closingProcs--
	rt.signalProcessesLocked()
	rt.mu.Unlock()
	return err
}

// Reserve under the same lock that installs live sessions. If all sessions
// are busy, release the turn slot so a permission or question continuation
// can reacquire it, finish and make an idle session available.
func (rt *runRuntime) reserveProcess(ctx context.Context, id string, slot *turnSlot) error {
	released := false
	for {
		rt.mu.Lock()
		if ctx.Err() != nil || !rt.canDispatchLocked(id) {
			rt.mu.Unlock()
			return errStaleSession
		}
		live := rt.startingProcs + rt.closingProcs
		var victim *agentRuntime
		for _, ag := range rt.agents {
			if ag.session == nil {
				continue
			}
			live++
			if ag.id != id && !ag.inTurn && (victim == nil || ag.lastIdleAt.Before(victim.lastIdleAt)) {
				victim = ag
			}
		}
		if cap := rt.budgets.MaxActiveProcesses; cap <= 0 || live < cap {
			rt.startingProcs++
			rt.mu.Unlock()
			if released {
				if err := slot.acquire(ctx); err != nil {
					rt.mu.Lock()
					rt.startingProcs--
					rt.signalProcessesLocked()
					rt.mu.Unlock()
					return err
				}
			}
			return nil
		}
		if victim != nil {
			sess := victim.detachSessionLocked()
			rt.closingProcs++
			victim.status = store.AgentStatusHibernated
			sid := victim.providerSessionID
			rt.mu.Unlock()
			_ = rt.closeDetached(sess)
			rt.syncAgentToStore(victim)
			_, _ = rt.engine.store.AppendRunEvent(rt.runID, "agent_hibernated", victim.id, map[string]string{"provider_session_id": sid, "reason": "max_active_processes"})
			continue
		}
		if rt.procChanged == nil {
			rt.procChanged = make(chan struct{})
		}
		changed := rt.procChanged
		rt.mu.Unlock()
		if slot != nil && !released {
			slot.release()
			released = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}
