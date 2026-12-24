package engine

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/store"
)

// StartRun initializes and starts an autonomous or interactive Team Run.
func (e *Engine) StartRun(ctx context.Context, params StartRunParams) (*store.RunRecord, error) {
	if !e.beginRunChange() {
		return nil, ErrDraining
	}
	defer e.drain.changes.Done()

	e.teamMu.RLock()
	defer e.teamMu.RUnlock()
	team, ok := e.ws.GetTeam(strings.TrimSpace(params.TeamID))
	if !ok {
		return nil, fmt.Errorf("team %q not found", params.TeamID)
	}
	goal := strings.TrimSpace(params.Goal)
	if goal == "" {
		return nil, fmt.Errorf("run goal is required")
	}

	rawAutonomy := strings.TrimSpace(params.Autonomy)
	var overrideAutonomy adapter.AutonomyMode
	if rawAutonomy != "" && !strings.EqualFold(rawAutonomy, "team-default") && !strings.EqualFold(rawAutonomy, "inherit") {
		if !adapter.IsValidAutonomyMode(rawAutonomy) {
			return nil, fmt.Errorf("invalid autonomy mode %q", params.Autonomy)
		}
		overrideAutonomy = adapter.NormalizeAutonomyMode(rawAutonomy)
	}

	memberOverrides, err := e.normalizeAndValidateMemberOverrides(team, params.MemberOverrides)
	if err != nil {
		return nil, err
	}

	cwd, err := EnsureWorkspaceDir(params.Cwd, e.ws.EffectiveScratchDir(), team.ID+"-"+goal)
	if err != nil {
		return nil, err
	}
	paths, files, err := normalizeContext(cwd, params.ContextPaths)
	if err != nil {
		return nil, err
	}

	profileSet := e.ws.EffectiveProfileSet(params.ProfileSet)
	unattended := team.Defaults.Unattended
	if params.Unattended != nil {
		unattended = *params.Unattended
	}
	stopCond := team.Defaults.StopCondition
	if stopCond == "" {
		stopCond = config.StopOnComplete
	}

	budgets := team.Defaults.Budgets
	if strings.TrimSpace(params.MaxWallTime) != "" {
		budgets.MaxWallTime = strings.TrimSpace(params.MaxWallTime)
	}
	if params.MaxTotalTurns > 0 {
		budgets.MaxTotalTurns = params.MaxTotalTurns
	}

	if len(team.Members) > 32 {
		return nil, fmt.Errorf("32 active members limit reached")
	}
	top, err := initialTopology(team)
	if err != nil {
		return nil, err
	}
	runID := store.NewID("run")
	agentSnapshots := make(map[string]store.AgentStateSnapshot, len(team.Members))
	for _, m := range team.Members {
		ov, hasOv := memberOverrides[m.ID]
		effMember, res, rErr := e.resolveMemberWithOverride(team, m, profileSet, ov, hasOv)
		if rErr != nil {
			return nil, rErr
		}
		memberAutonomy := adapter.NormalizeAutonomyMode(string(res.Autonomy))
		if overrideAutonomy != "" && (!hasOv || ov.Autonomy == "") {
			memberAutonomy = overrideAutonomy
		}
		if memberAutonomy == "" {
			memberAutonomy = adapter.AutonomyWorkspaceAuto
		}
		if hasOv {
			applyTopologyOverride(top, m.ID, ov)
		}
		agentSnapshots[effMember.ID] = store.AgentStateSnapshot{
			Origin:      store.MemberOriginStatic,
			Scope:       store.MemberScopePermanent,
			AgentID:     effMember.ID,
			PersonaID:   effMember.Persona,
			Backend:     res.Backend,
			Model:       res.Model,
			Effort:      res.Effort,
			Autonomy:    string(memberAutonomy),
			Status:      store.AgentStatusIdle,
			CanComplete: effMember.CanComplete,
			UpdatedAt:   time.Now().UTC(),
		}
	}

	autonomyStr := computeRunSummaryAutonomy(agentSnapshots)
	if len(agentSnapshots) == 0 && overrideAutonomy != "" {
		autonomyStr = string(overrideAutonomy)
	}

	rec, err := e.store.CreateRun(store.RunRecord{
		ID:                 runID,
		Topology:           top,
		TopologyRev:        1,
		TeamID:             team.ID,
		TeamName:           team.Name,
		EntryAgentID:       team.Entry,
		Goal:               goal,
		SourceChatID:       params.SourceChatID,
		OrchestratedByChat: params.OrchestratedByChat,
		ProfileSet:         profileSet,
		ContextPaths:       paths,
		FocusFiles:         files,
		Cwd:                cwd,
		Unattended:         unattended,
		Autonomy:           autonomyStr,
		MemberOverrides:    memberOverrides,
		StopCondition:      string(stopCond),
		MaxWallTime:        strings.TrimSpace(params.MaxWallTime),
		MaxTotalTurns:      params.MaxTotalTurns,
		Status:             store.RunStatusRunning,
		Agents:             agentSnapshots,
	})
	if err != nil {
		return nil, err
	}

	started := false
	defer func() {
		if started {
			return
		}
		e.mcpSrv.UnregisterRun(runID)
		if _, err := e.store.MutateRun(runID, func(r *store.RunRecord) error {
			if !r.Status.IsTerminal() {
				now := time.Now().UTC()
				r.Status = store.RunStatusFailed
				r.CompletionStatus = "initialization_failed"
				r.CompletedAt = &now
			}
			return nil
		}); err != nil {
			log.Printf("mark failed run %s: %v", runID, err)
		}
	}()

	// Write any initial artifacts (such as chat-context.md from PromoteChatToTeam) before starting scheduler.
	board, err := e.store.Artifacts(runID)
	if err != nil {
		return nil, err
	}
	for _, ia := range params.InitialArtifacts {
		meta, wErr := board.WriteArtifactBy("system", ia.Name, ia.Summary, ia.Content, "overwrite", nil)
		if wErr != nil {
			return nil, wErr
		}
		if _, err := e.store.AppendRunEvent(runID, "artifact_updated", "system", meta); err != nil {
			return nil, err
		}
	}

	rt, err := e.buildRunRuntime(ctx, rec, team, budgets, nil)
	if err != nil {
		return nil, err
	}

	// Capture starting quota percentage if primary entry adapter supports QueryQuota.
	if entryAg := rt.agents[rt.entryID]; entryAg != nil {
		if ad, exists := e.GetAdapter(entryAg.resolved.Backend); exists {
			if releaseProbe, ok := e.tryAcquireBackendTurn(entryAg.resolved.Backend); ok {
				// Close waits for startup, so interrupt this optional probe on shutdown.
				quotaCtx, cancel := context.WithCancel(ctx)
				stop := context.AfterFunc(e.lifetime, cancel)
				q, qErr := ad.QueryQuota(quotaCtx)
				stop()
				cancel()
				releaseProbe()
				if qErr == nil && q != nil {
					e.RecordQuota(ad.Name(), q)
					pct := q.MinRemainingPctForModel(entryAg.resolved.Model)
					_, _ = e.store.MutateRun(runID, func(r *store.RunRecord) error {
						r.Metrics.StartQuotaPct = &pct
						r.Metrics.LastQuotaPct = &pct
						return nil
					})
				}
			}
		}
	}

	if _, err := e.store.AppendRunEvent(runID, "run_started", "system", map[string]any{
		"team_id":    team.ID,
		"entry":      team.Entry,
		"goal":       goal,
		"cwd":        cwd,
		"unattended": unattended,
	}); err != nil {
		return nil, err
	}

	initialSummary := fmt.Sprintf("Team Goal:\n%s", goal)
	if len(params.InitialArtifacts) > 0 {
		names := make([]string, 0, len(params.InitialArtifacts))
		for _, a := range params.InitialArtifacts {
			names = append(names, a.Name)
		}
		initialSummary += fmt.Sprintf("\n\nInitial artifacts available on board: %s (use board_read_artifact to inspect).", strings.Join(names, ", "))
	}

	if err := rt.enqueueMessage("user", team.Entry, "high", initialSummary, nil, false); err != nil {
		return nil, err
	}

	// Publish the chat link before the scheduler can emit the first update.
	if rec.OrchestratedByChat && rec.SourceChatID != "" {
		if err := e.linkChatRun(rec); err != nil {
			rt.finalizeRun(store.RunStatusFailed, "chat_link_error", err.Error(), nil)
			return nil, err
		}
	}

	e.runsMu.Lock()
	e.runs[runID] = rt
	e.runsMu.Unlock()

	e.caff.acquire()
	started = true
	rt.startLoop()

	return e.store.GetRun(runID)
}

func (e *Engine) buildRunRuntime(
	ctx context.Context,
	rec *store.RunRecord,
	team *config.Team,
	budgets config.TeamBudgets,
	restoredInboxes map[string][]queuedMessage,
) (*runRuntime, error) {
	top := rec.Topology
	if top == nil {
		var err error
		top, err = initialTopology(team)
		if err != nil {
			return nil, err
		}
	} else {
		team = runTeam(team, top)
	}
	maxConc := budgets.MaxConcurrency
	if maxConc <= 0 {
		maxConc = 2
	}
	if budgets.MaxActiveProcesses <= 0 {
		budgets.MaxActiveProcesses = 3
	}

	isGit := IsGitRepo(rec.Cwd)
	runDir := e.store.RunDir(rec.ID)

	rt := &runRuntime{
		engine:             e,
		runID:              rec.ID,
		sourceChatID:       rec.SourceChatID,
		orchestratedByChat: rec.OrchestratedByChat,
		team:               team,
		topology:           top.Adjacency,
		entryID:            team.Entry,
		goal:               rec.Goal,
		profileSet:         rec.ProfileSet,
		ContextPaths:       rec.ContextPaths,
		FocusFiles:         rec.FocusFiles,
		baseCwd:            rec.Cwd,
		isGitRepo:          isGit,
		unattended:         rec.Unattended,
		autonomy:           adapter.AutonomyMode(rec.Autonomy),
		stopCondition:      config.StopCondition(rec.StopCondition),
		budgets:            budgets,
		startedAt:          time.Now(),
		priorWallTimeMs:    rec.Metrics.WallTimeMs,
		sem:                make(chan struct{}, maxConc),
		notifyCh:           make(chan struct{}, 1),
		doneCh:             make(chan struct{}),
		status:             store.RunStatusRunning,
		totalTurns:         rec.Metrics.TotalTurns,
		totalToolCalls:     rec.Metrics.TotalToolCalls,
		roundBaseTurns:     rec.Metrics.TotalTurns,
		roundBaseToolCalls: rec.Metrics.TotalToolCalls,
		agents:             make(map[string]*agentRuntime, len(team.Members)),
		memberOrder:        make([]string, 0, len(team.Members)),
		inboxes:            make(map[string][]queuedMessage, len(team.Members)),
		pairCounts:         make(map[string]int),
		frozenPairs:        make(map[string]bool),
		knownGitHeads:      make(map[string]string),
		gitHeadCheckedAt:   make(map[string]time.Time),
		watchedGitDirs:     map[string]bool{rec.Cwd: isGit},
	}

	if isGit {
		rt.knownGitHeads[rec.Cwd] = GitHeadCommit(rec.Cwd)
		rt.gitHeadCheckedAt[rec.Cwd] = time.Now()
	}

	initialized := false
	defer func() {
		if !initialized {
			for _, ag := range rt.agents {
				e.mcpSrv.UnregisterToken(ag.mcpToken)
			}
		}
	}()
	for _, m := range team.Members {
		ag, err := rt.buildMemberRuntime(ctx, rec, runDir, m, true)
		if err != nil {
			return nil, err
		}
		ag.meta = *findMember(top, m.ID)
		if ag.effectiveCwd != rec.Cwd && !rt.watchedGitDirs[ag.effectiveCwd] {
			rt.watchedGitDirs[ag.effectiveCwd] = true
			rt.knownGitHeads[ag.effectiveCwd] = GitHeadCommit(ag.effectiveCwd)
			rt.gitHeadCheckedAt[ag.effectiveCwd] = time.Now()
		}
		rt.agents[ag.id] = ag
		rt.memberOrder = append(rt.memberOrder, ag.id)
		if box := restoredInboxes[ag.id]; len(box) > 0 {
			rt.inboxes[ag.id] = append([]queuedMessage(nil), box...)
		}
	}

	if err := rt.syncAllAgentsToStore(); err != nil {
		return nil, err
	}
	initialized = true
	return rt, nil
}

// buildMemberRuntime prepares one member before publication. The caller owns
// the returned MCP registration and publishes the member and inbox together.
func (rt *runRuntime) buildMemberRuntime(ctx context.Context, rec *store.RunRecord, runDir string, m config.TeamMember, register bool) (*agentRuntime, error) {
	ov, hasOv := rec.MemberOverrides[m.ID]
	effMember, res, err := rt.engine.resolveMemberWithOverride(rt.team, m, rec.ProfileSet, ov, hasOv)
	if err != nil {
		return nil, err
	}

	if meta := findMember(rec.Topology, m.ID); meta != nil && meta.Origin != store.MemberOriginStatic {
		if _, ok := rt.engine.GetAdapter(res.Backend); !ok {
			return nil, fmt.Errorf("unknown backend %q", res.Backend)
		}
	}
	// Ephemeral Read-Only Skill Staging: ONLY skills assigned to this member!
	agentSkillsDir := filepath.Join(runDir, "agents", effMember.ID, "skills")
	staged, roDirs, err := rt.engine.stageSkills(agentSkillsDir, res.Skills)
	if err != nil {
		return nil, err
	}

	effCwd := rec.Cwd
	wtBranch := ""
	if res.WorkspaceMode == config.WorkspaceWorktree && rt.isGitRepo {
		wtPath, branch, wtErr := CreateManagedWorktree(ctx, rec.Cwd, runDir, rec.ID, effMember.ID, "")
		if wtErr != nil {
			return nil, fmt.Errorf("create managed worktree for %s: %w", effMember.ID, wtErr)
		}
		effCwd = wtPath
		wtBranch = branch
	}

	hasMeta := hasHarnessMetaSkill(res.Skills)
	var tok string
	if register {
		tok, err = rt.registerMember(effMember, hasMeta)
		if err != nil {
			return nil, err
		}
	}

	prevSnap, hasSnap := rec.Agents[effMember.ID]
	memberAutonomy := adapter.NormalizeAutonomyMode(string(res.Autonomy))
	if hasSnap && strings.TrimSpace(prevSnap.Autonomy) != "" {
		memberAutonomy = adapter.NormalizeAutonomyMode(prevSnap.Autonomy)
	} else if hasOv && strings.TrimSpace(ov.Autonomy) != "" {
		memberAutonomy = adapter.NormalizeAutonomyMode(ov.Autonomy)
	} else if rec.Autonomy != "" && rec.Autonomy != "mixed" && !strings.EqualFold(rec.Autonomy, "team-default") {
		memberAutonomy = adapter.NormalizeAutonomyMode(rec.Autonomy)
	}
	if memberAutonomy == "" {
		memberAutonomy = adapter.AutonomyWorkspaceAuto
	}
	ag := &agentRuntime{
		id:                effMember.ID,
		member:            effMember,
		resolved:          res,
		autonomy:          memberAutonomy,
		effectiveCwd:      effCwd,
		worktreeBranch:    wtBranch,
		stagedSkills:      staged,
		readOnlySkillDirs: roDirs,
		mcpToken:          tok,
		allowWorktree:     rt.isGitRepo,
		hasHarnessMeta:    hasMeta,
		status:            store.AgentStatusIdle,
		lastIdleAt:        time.Now(),
	}
	if hasSnap {
		ag.providerSessionID = prevSnap.ProviderSessionID
		ag.lastBackend = prevSnap.LastProviderBackend
		ag.usage = prevSnap.AgentUsage
		ag.turnsCompleted = prevSnap.TurnsCompleted
		ag.turnsInScope = prevSnap.TurnsInCurrentScope
		ag.toolCalls = prevSnap.ToolCalls
		if prevSnap.ProviderSessionID != "" {
			ag.status = store.AgentStatusHibernated
		}
	}

	return ag, nil
}
