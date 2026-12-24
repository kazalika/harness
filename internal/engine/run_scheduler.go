package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/mcp"
	"harness/internal/store"
)

// InitialArtifact describes a pre-populated board artifact created before entry starts (e.g. chat-context.md).
type InitialArtifact struct {
	Name    string
	Summary string
	Content string
}

// StartRunParams configures launching a new Team Run.
type StartRunParams struct {
	TeamID             string
	Goal               string
	SourceChatID       string
	OrchestratedByChat bool `json:"orchestrated_by_chat,omitempty"`

	ContextPaths     []string
	Cwd              string
	ProfileSet       string
	Unattended       *bool
	Autonomy         string
	MemberOverrides  map[string]store.RunMemberOverride
	MaxWallTime      string // Optional CLI override (e.g. --duration 4h)
	MaxTotalTurns    int    // Optional override
	InitialArtifacts []InitialArtifact
}

type queuedMessage struct {
	MessageID    string    `json:"message_id"`
	From         string    `json:"from"`
	To           string    `json:"to"`
	Priority     string    `json:"priority"` // "high" | "normal"
	Summary      string    `json:"summary"`
	ArtifactRefs []string  `json:"artifact_refs,omitempty"`
	IsAutoReturn bool      `json:"is_auto_return,omitempty"`
	QueuedAt     time.Time `json:"queued_at"`
}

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

type activeTurnObservation struct {
	cancel            context.CancelFunc
	calledSend        bool
	calledCompleteRun bool
	calledAskUser     bool
	artifactsWritten  []string
}

type pendingRunCompletion struct {
	agentID              string
	status               string
	summary              string
	recommendedArtifacts []string
}

type agentRuntime struct {
	id                string
	member            config.TeamMember
	resolved          *config.ResolvedMember
	autonomy          adapter.AutonomyMode
	effectiveCwd      string
	worktreeBranch    string
	stagedSkills      []StagedSkill
	readOnlySkillDirs []string
	mcpToken          string
	allowWorktree     bool
	hasHarnessMeta    bool
	status            string
	currentTool       string
	providerSessionID string
	lastBackend       string
	usage             store.AgentUsage
	turnsCompleted    int
	turnsInScope      int
	toolCalls         int
	lastOutput        string
	session           adapter.AgentSession
	inTurn            bool
	lastIdleAt        time.Time
	currentSlot       *turnSlot
	currentObs        *activeTurnObservation
	pendingQuestionCh chan string
	pendingPermReqID  string
}

type runRuntime struct {
	sourceChatID             string
	orchestratedByChat       bool
	engine                   *Engine
	runID                    string
	team                     *config.Team
	entryID                  string
	goal                     string
	profileSet               string
	ContextPaths, FocusFiles []string
	baseCwd                  string
	isGitRepo                bool
	unattended               bool
	autonomy                 adapter.AutonomyMode
	stopCondition            config.StopCondition
	budgets                  config.TeamBudgets
	startedAt                time.Time
	priorWallTimeMs          int64

	sem        chan struct{}
	notifyCh   chan struct{}
	doneCh     chan struct{}
	doneOnce   sync.Once
	turnWg     sync.WaitGroup
	cancelLoop context.CancelFunc

	mu                    sync.Mutex
	status                store.RunStatus
	quotaPauseReason      string
	pendingCompletion     *pendingRunCompletion
	cancelCompletionTimer func()
	wrappingUp            bool
	wrapupReason          string
	wrapupTurnsUsed       int
	totalTurns            int
	totalToolCalls        int
	roundBaseTurns        int
	roundBaseToolCalls    int
	isFollowUpRound       bool
	peerSendsInRound      int
	lastTurnAgentID       string
	idleNudges            int
	agents                map[string]*agentRuntime
	memberOrder           []string
	inboxes               map[string][]queuedMessage
	pairCounts            map[string]int
	frozenPairs           map[string]bool
	knownGitHeads         map[string]string
	watchedGitDirs        map[string]bool
	msgSeq                atomic.Int64
}

func pairKey(a, b string) string {
	if a < b {
		return a + "|" + b
	}
	return b + "|" + a
}

func computeRunSummaryAutonomy(agents map[string]store.AgentStateSnapshot) string {
	var common string
	for _, snap := range agents {
		raw := strings.TrimSpace(snap.Autonomy)
		if raw == "" {
			continue
		}
		norm := string(adapter.NormalizeAutonomyMode(raw))
		if common == "" {
			common = norm
		} else if common != norm {
			return "mixed"
		}
	}
	if common == "" {
		return string(adapter.AutonomyWorkspaceAuto)
	}
	return common
}

func effectiveRunBudgets(team *config.Team, rec *store.RunRecord) config.TeamBudgets {
	budgets := team.Defaults.Budgets
	if rec != nil {
		if strings.TrimSpace(rec.MaxWallTime) != "" {
			budgets.MaxWallTime = strings.TrimSpace(rec.MaxWallTime)
		}
		if rec.MaxTotalTurns > 0 {
			budgets.MaxTotalTurns = rec.MaxTotalTurns
		}
	}
	return budgets
}

func (rt *runRuntime) currentWallTimeMsLocked() int64 {
	elapsed := time.Since(rt.startedAt).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	return rt.priorWallTimeMs + elapsed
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
		agentSnapshots[effMember.ID] = store.AgentStateSnapshot{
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
		_, _ = e.store.AppendRunEvent(runID, "artifact_updated", "system", meta)
	}

	rt, err := e.buildRunRuntime(ctx, rec, team, budgets, nil)
	if err != nil {
		return nil, err
	}

	// Capture starting quota percentage if primary entry adapter supports QueryQuota.
	if entryAg := rt.agents[rt.entryID]; entryAg != nil {
		if ad, exists := e.GetAdapter(entryAg.resolved.Backend); exists {
			if q, qErr := ad.QueryQuota(ctx); qErr == nil && q != nil {
				pct := q.MinRemainingPctForModel(entryAg.resolved.Model)
				_, _ = e.store.MutateRun(runID, func(r *store.RunRecord) error {
					r.Metrics.StartQuotaPct = &pct
					r.Metrics.LastQuotaPct = &pct
					return nil
				})
			}
		}
	}

	_, _ = e.store.AppendRunEvent(runID, "run_started", "system", map[string]any{
		"team_id":    team.ID,
		"entry":      team.Entry,
		"goal":       goal,
		"cwd":        cwd,
		"unattended": unattended,
	})

	initialSummary := fmt.Sprintf("Team Goal:\n%s", goal)
	if len(params.InitialArtifacts) > 0 {
		names := make([]string, 0, len(params.InitialArtifacts))
		for _, a := range params.InitialArtifacts {
			names = append(names, a.Name)
		}
		initialSummary += fmt.Sprintf("\n\nInitial artifacts available on board: %s (use board_read_artifact to inspect).", strings.Join(names, ", "))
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
	if err := rt.enqueueMessage("user", team.Entry, "high", initialSummary, nil, false); err != nil {
		e.caff.release()
		return nil, err
	}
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
		watchedGitDirs:     map[string]bool{rec.Cwd: isGit},
	}

	if isGit {
		rt.knownGitHeads[rec.Cwd] = GitHeadCommit(rec.Cwd)
	}

	for _, m := range team.Members {
		ov, hasOv := rec.MemberOverrides[m.ID]
		effMember, res, err := e.resolveMemberWithOverride(team, m, rec.ProfileSet, ov, hasOv)
		if err != nil {
			return nil, err
		}

		// Ephemeral Read-Only Skill Staging: ONLY skills assigned to this member!
		agentSkillsDir := filepath.Join(runDir, "agents", effMember.ID, "skills")
		staged, roDirs, err := StageAgentSkills(e.ws, agentSkillsDir, res.Skills)
		if err != nil {
			return nil, err
		}

		effCwd := rec.Cwd
		wtBranch := ""
		if res.WorkspaceMode == config.WorkspaceWorktree && isGit {
			wtPath, branch, wtErr := CreateManagedWorktree(ctx, rec.Cwd, runDir, rec.ID, effMember.ID, "")
			if wtErr != nil {
				return nil, fmt.Errorf("create managed worktree for %s: %w", effMember.ID, wtErr)
			}
			effCwd = wtPath
			wtBranch = branch
			rt.watchedGitDirs[wtPath] = true
			rt.knownGitHeads[wtPath] = GitHeadCommit(wtPath)
		}

		hasMeta := hasHarnessMetaSkill(res.Skills)
		tok, err := e.mcpSrv.RegisterAgent(mcp.AgentContext{
			RunID:          rec.ID,
			AgentID:        effMember.ID,
			IsTeamRun:      true,
			CanComplete:    effMember.CanComplete,
			AllowWorktree:  isGit,
			HasHarnessMeta: hasMeta,
		})
		if err != nil {
			return nil, err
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
			allowWorktree:     isGit,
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

		rt.agents[effMember.ID] = ag
		rt.memberOrder = append(rt.memberOrder, effMember.ID)
		if restoredInboxes != nil && len(restoredInboxes[effMember.ID]) > 0 {
			rt.inboxes[effMember.ID] = append([]queuedMessage(nil), restoredInboxes[effMember.ID]...)
		}
	}

	rt.syncAllAgentsToStore()
	return rt, nil
}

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

	// Persist message_queued BEFORE placing in RAM queue for crash recovery!
	if _, err := rt.engine.store.AppendRunEvent(rt.runID, "message_queued", from, qMsg); err != nil {
		return err
	}

	rt.mu.Lock()
	if _, exists := rt.agents[to]; !exists {
		rt.mu.Unlock()
		return fmt.Errorf("unknown recipient agent %q", to)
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

func (rt *runRuntime) schedulerLoop(ctx context.Context) {
	defer func() {
		rt.turnWg.Wait()
		makeTreeWritable(filepath.Join(rt.engine.store.RunDir(rt.runID), "agents"))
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
	if rt.pendingCompletion != nil {
		rt.mu.Unlock()
		return false
	}

	coalesce := rt.engine.coalesceWindow
	now := time.Now()

	type dispatchJob struct {
		ag    *agentRuntime
		batch []queuedMessage
	}
	var jobs []dispatchJob

	activeTurns := 0
	pendingMessages := 0
	waitingHuman := false

	for _, id := range rt.memberOrder {
		ag := rt.agents[id]
		if ag.inTurn {
			activeTurns++
		}
		if ag.status == store.AgentStatusWaitingApproval || ag.status == store.AgentStatusWaitingUser {
			waitingHuman = true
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
			rt.wrapupTurnsUsed++
		}

		claimed := append([]queuedMessage(nil), box...)
		rt.inboxes[id] = nil
		ag.inTurn = true
		activeTurns++
		pendingMessages -= len(claimed)
		jobs = append(jobs, dispatchJob{ag: ag, batch: claimed})
	}

	// Detect complete team silence when nobody is running, waiting on human, or queued.
	shouldNudgeEntry := false
	shouldAutoFinishIdle := false
	shouldWaitUser := false
	lastEntryOut := ""
	waitActorID := rt.entryID
	if len(jobs) == 0 && activeTurns == 0 && pendingMessages == 0 && !waitingHuman && !rt.status.IsTerminal() {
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

	for _, job := range jobs {
		msgIDs := make([]string, 0, len(job.batch))
		for _, m := range job.batch {
			msgIDs = append(msgIDs, m.MessageID)
		}
		_, _ = rt.engine.store.AppendRunEvent(rt.runID, "message_delivered", job.ag.id, map[string]any{
			"agent_id":    job.ag.id,
			"message_ids": msgIDs,
			"count":       len(msgIDs),
		})
		rt.turnWg.Add(1)
		turnCtx, finish, _ := rt.engine.admit(ctx, "@"+job.ag.id)
		go func() { defer finish(); rt.executeAgentTurn(turnCtx, job.ag, job.batch) }()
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
		if roundTurns >= workingMax {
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

func (rt *runRuntime) checkQuotaBeforeTurn(ctx context.Context, ag *agentRuntime) bool {
	if rt.budgets.MinQuotaRemainingPct <= 0 {
		return false
	}
	ad, ok := rt.engine.GetAdapter(ag.resolved.Backend)
	if !ok {
		return false
	}
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	snap, err := ad.QueryQuota(qCtx)
	if err != nil || snap == nil {
		return false
	}
	remPct := snap.MinRemainingPctForModel(ag.resolved.Model)
	_, _ = rt.engine.store.MutateRun(rt.runID, func(r *store.RunRecord) error {
		r.Metrics.LastQuotaPct = &remPct
		return nil
	})
	// With no quota left even a reserve turn cannot run. Let the curator
	// select a different backend or resume after the quota resets.
	if rt.orchestratedByChat && remPct <= 0 {
		if _, err := rt.engine.pauseRunWithStatus(rt.runID, store.RunStatusPausedQuota, "Исчерпана квота модели "+ag.resolved.Model); err != nil {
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

func (rt *runRuntime) executeAgentTurn(runCtx context.Context, ag *agentRuntime, batch []queuedMessage) {
	defer rt.turnWg.Done()
	readonly := ag.resolved.WorkspaceAccess == config.WorkspaceReadOnly
	roots := append(contextDirs(ag.effectiveCwd, rt.ContextPaths, rt.FocusFiles), ag.effectiveCwd)
	slot := newTurnSlot(rt.sem, rt.engine.wsLocks, roots, readonly)
	turnCtx, cancel := context.WithCancel(runCtx)
	defer cancel()
	obs := &activeTurnObservation{cancel: cancel}

	defer func() {
		slot.release()
		rt.mu.Lock()
		ag.inTurn = false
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
		rt.mu.Unlock()

		rt.hibernateExcessIdleSessions("")
		rt.syncAgentToStore(ag)
		rt.wake()
	}()

	// Check subscription quota threshold before acquiring turn slot (during normal phase).
	if !rt.isWrappingUp() && rt.checkQuotaBeforeTurn(runCtx, ag) {
		return
	}

	if err := slot.acquire(runCtx); err != nil {
		return
	}

	// If wrap-up started while this secondary worker was waiting for semaphore/Cwd lock, abort immediately!
	if rt.isWrappingUp() && ag.id != rt.entryID {
		return
	}

	rt.mu.Lock()
	ag.currentSlot = slot
	ag.currentObs = obs
	ag.status = store.AgentStatusThinking
	rt.mu.Unlock()
	rt.syncAgentToStore(ag)

	sess, hydratedBrief, err := rt.prepareAgentSession(runCtx, ag)
	if err != nil {
		if runCtx.Err() != nil && rt.engine.Draining() {
			return
		}
		_, _ = rt.engine.store.AppendRunEvent(rt.runID, "agent_session_error", ag.id, map[string]string{"error": err.Error()})
		rt.finalizeRun(store.RunStatusFailed, "adapter_error", fmt.Sprintf("Agent %s failed to start session: %v", ag.id, err), nil)
		return
	}

	prompt := rt.composeBatchPrompt(ag, batch, hydratedBrief)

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
		ag.session = nil
		ag.providerSessionID = ""
		ag.turnsInScope = 0
	}
	rt.mu.Unlock()

	if closePerCycleSess != nil {
		_ = closePerCycleSess.Close()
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
			"error": turnErr.Error(), "usage": res.Usage, "tool_calls_count": res.ToolCallsCount,
		})
		return
	}

	_, _ = rt.engine.store.AppendRunEvent(rt.runID, "turn_completed", ag.id, map[string]any{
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
	rt.handleOnTurnEnd(ag, batch, obs, res.Text)
}

func (rt *runRuntime) prepareAgentSession(ctx context.Context, ag *agentRuntime) (adapter.AgentSession, string, error) {
	rt.mu.Lock()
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

	prevBackend := ag.lastBackend
	savedSID := ag.providerSessionID
	agAutonomy := ag.autonomy
	agTurns := ag.turnsCompleted
	followUp := rt.isFollowUpRound
	rt.mu.Unlock()
	if agAutonomy == "" {
		agAutonomy = adapter.AutonomyWorkspaceAuto
	}

	if staleSess != nil {
		_ = staleSess.Close()
		if resetReason != "" {
			_, _ = rt.engine.store.AppendRunEvent(rt.runID, "session_reset", ag.id, map[string]string{"reason": resetReason})
		}
	}

	// Enforce Idle Session Hibernation (`max_active_processes`) BEFORE spawning a new CLI process!
	rt.evictIdleSessionForSpawn(ag.id)

	ad, ok := rt.engine.GetAdapter(ag.resolved.Backend)
	if !ok {
		return nil, "", fmt.Errorf("backend adapter %q is not registered", ag.resolved.Backend)
	}

	canNativeResume := rt.engine.hydrator.ShouldNativeResume(prevBackend, ag.resolved.Backend, savedSID, forceReset)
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
		} else if prevBackend != "" && !strings.EqualFold(prevBackend, ag.resolved.Backend) {
			reason = fmt.Sprintf("provider_switch_%s_to_%s", prevBackend, ag.resolved.Backend)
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
		Persona:         ag.resolved.Persona,
		ContextPaths:    rt.ContextPaths,
		FocusFiles:      rt.FocusFiles,
		Cwd:             ag.effectiveCwd,
		WorkspaceAccess: ag.resolved.WorkspaceAccess,
		AllowedPeers:    rt.team.AllowedPeers(ag.id),
		CanComplete:     ag.member.CanComplete,
		AllowWorktree:   ag.allowWorktree,
		HasHarnessMeta:  ag.hasHarnessMeta,
		StagedSkills:    ag.stagedSkills,
	})

	sessCfg := adapter.SessionConfig{
		RunID:                   rt.runID,
		AgentID:                 ag.id,
		AdditionalDirs:          contextDirs(ag.effectiveCwd, rt.ContextPaths, rt.FocusFiles),
		Cwd:                     ag.effectiveCwd,
		ReadOnlySkillDirs:       ag.readOnlySkillDirs,
		Env:                     ag.resolved.Env,
		Model:                   ag.resolved.Model,
		Effort:                  ag.resolved.Effort,
		Autonomy:                agAutonomy,
		Unattended:              rt.unattended,
		WorkspaceAccess:         string(ag.resolved.WorkspaceAccess),
		DisableBuiltinSubagents: true,
		IsolateGlobalMCP:        true,
		ResumeProviderSessionID: resumeID,
		BootstrapBrief:          hydratedBrief,
		SystemPromptAppend:      sysEnvelope,
		CoordinationMCP: &adapter.MCPClientConfig{
			ServerName:  "harness",
			EndpointURL: rt.engine.MCPEndpointURL(),
			BearerToken: ag.mcpToken,
		},
		ExternalMCPs: toAdapterExternalMCPs(ag.resolved.ExternalMCPs),
		OnPermissionRequest: func(_ context.Context, req adapter.PermissionRequest) {
			// Release max_concurrency semaphore AND Cwd lock while blocked awaiting human approval!
			rt.mu.Lock()
			curSlot := ag.currentSlot
			ag.status = store.AgentStatusWaitingApproval
			ag.pendingPermReqID = req.RequestID
			rt.mu.Unlock()
			if curSlot != nil {
				curSlot.release()
			}
			rt.syncAgentToStore(ag)
			rt.notifyCurator(CuratorNotification{Event: "permission_requested", Status: store.AgentStatusWaitingApproval,
				AgentID: ag.id, RequestID: req.RequestID, ToolName: req.ToolName, Summary: req.Title})
		},
		OnPermissionResolved: func(_ string, _ bool) {
			rt.mu.Lock()
			curSlot := ag.currentSlot
			ag.pendingPermReqID = ""
			ag.status = store.AgentStatusThinking
			rt.mu.Unlock()
			rt.syncAgentToStore(ag)
			if curSlot != nil {
				_ = curSlot.acquire(ctx)
			}
		},
	}

	sess, err := ad.StartSession(ctx, sessCfg)
	if err != nil {
		return nil, "", err
	}

	rt.mu.Lock()
	ag.session = sess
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

func (rt *runRuntime) evictIdleSessionForSpawn(spawningAgentID string) {
	maxProcs := rt.budgets.MaxActiveProcesses
	if maxProcs <= 0 {
		return
	}

	for {
		rt.mu.Lock()
		liveCount := 0
		var victim *agentRuntime
		for _, ag := range rt.agents {
			if ag.session != nil {
				liveCount++
				if ag.id != spawningAgentID && !ag.inTurn {
					if victim == nil || ag.lastIdleAt.Before(victim.lastIdleAt) {
						victim = ag
					}
				}
			}
		}
		if liveCount < maxProcs || victim == nil {
			rt.mu.Unlock()
			return
		}
		victimSess := victim.session
		savedSID := victimSess.ProviderSessionID()
		if savedSID != "" {
			victim.providerSessionID = savedSID
		}
		victim.session = nil
		victim.status = store.AgentStatusHibernated
		victimID := victim.id
		finalSID := victim.providerSessionID
		rt.mu.Unlock()

		_ = victimSess.Close()
		rt.syncAgentToStore(victim)
		_, _ = rt.engine.store.AppendRunEvent(rt.runID, "agent_hibernated", victimID, map[string]string{
			"provider_session_id": finalSID,
			"reason":              "max_active_processes",
		})
	}
}

func (rt *runRuntime) hibernateExcessIdleSessions(excludeAgentID string) {
	maxProcs := rt.budgets.MaxActiveProcesses
	if maxProcs <= 0 {
		return
	}

	for {
		rt.mu.Lock()
		liveCount := 0
		var victim *agentRuntime
		for _, ag := range rt.agents {
			if ag.session != nil {
				liveCount++
				if ag.id != excludeAgentID && !ag.inTurn {
					if victim == nil || ag.lastIdleAt.Before(victim.lastIdleAt) {
						victim = ag
					}
				}
			}
		}
		if liveCount <= maxProcs || victim == nil {
			rt.mu.Unlock()
			return
		}
		victimSess := victim.session
		if sid := victimSess.ProviderSessionID(); sid != "" {
			victim.providerSessionID = sid
		}
		victim.session = nil
		victim.status = store.AgentStatusHibernated
		victimID := victim.id
		finalSID := victim.providerSessionID
		rt.mu.Unlock()

		_ = victimSess.Close()
		rt.syncAgentToStore(victim)
		_, _ = rt.engine.store.AppendRunEvent(rt.runID, "agent_hibernated", victimID, map[string]string{
			"provider_session_id": finalSID,
			"reason":              "max_active_processes",
		})
	}
}

func (rt *runRuntime) composeBatchPrompt(ag *agentRuntime, batch []queuedMessage, hydratedBrief string) string {
	artifacts, _ := rt.engine.store.ListArtifacts(rt.runID)

	rt.mu.Lock()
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
		rt.team.AllowedPeers(ag.id),
		turnsLeft,
		ag.effectiveCwd,
		ag.resolved.WorkspaceAccess,
		len(artifacts),
		wrapping,
	)

	var sb strings.Builder
	sb.WriteString(header)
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

func (rt *runRuntime) handleOnTurnEnd(ag *agentRuntime, batch []queuedMessage, obs *activeTurnObservation, finalText string) {
	if ag.id == rt.entryID {
		return
	}
	if obs.calledSend || obs.calledCompleteRun || obs.calledAskUser {
		return
	}
	if rt.isWrappingUp() {
		return
	}

	// Collect unique peer agent senders from this batch.
	seenSenders := make(map[string]bool)
	var peerSenders []string
	for _, m := range batch {
		if m.From != "" && m.From != "user" && m.From != "system" && m.From != ag.id && !seenSenders[m.From] {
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
	if len(obs.artifactsWritten) > 0 {
		artNote = strings.Join(obs.artifactsWritten, ", ")
	}
	autoSummary := fmt.Sprintf("[System on_turn_end report from %s]\nArtifacts updated during turn: %s\nFinal turn summary tail: %s", ag.id, artNote, tail)

	for _, sender := range peerSenders {
		_ = rt.enqueueMessage(ag.id, sender, "normal", autoSummary, obs.artifactsWritten, true)
	}
}

// --- Coordinator Helpers on runRuntime ---

func (rt *runRuntime) listMembersView(callerID string) ([]mcp.MemberStatusView, []string, []store.ArtifactMeta, error) {
	rt.mu.Lock()
	views := make([]mcp.MemberStatusView, 0, len(rt.memberOrder))
	for _, id := range rt.memberOrder {
		ag := rt.agents[id]
		views = append(views, mcp.MemberStatusView{
			ID:           ag.id,
			Persona:      ag.member.Persona,
			Status:       ag.status,
			CurrentTool:  ag.currentTool,
			CanComplete:  ag.member.CanComplete,
			AllowedPeers: rt.team.AllowedPeers(ag.id),
		})
	}
	rt.mu.Unlock()

	artifacts, err := rt.engine.store.ListArtifacts(rt.runID)
	if err != nil {
		return nil, nil, nil, err
	}
	return views, rt.team.AllowedPeers(callerID), artifacts, nil
}

func (rt *runRuntime) handlePeerSend(from, to, summary string, artifactRefs []string) error {
	if !rt.team.CanSend(from, to) {
		return fmt.Errorf("team topology does not allow %q to message %q (allowed peers: %v)", from, to, rt.team.AllowedPeers(from))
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

func (rt *runRuntime) recordDynamicWorktree(agentID, wtPath string) {
	head := GitHeadCommit(wtPath)
	rt.mu.Lock()
	rt.watchedGitDirs[wtPath] = true
	rt.knownGitHeads[wtPath] = head
	if ag := rt.agents[agentID]; ag != nil && ag.worktreeBranch == "" {
		// Record dynamically created worktree on agent state for visibility.
		ag.effectiveCwd = ag.effectiveCwd
	}
	rt.mu.Unlock()
}

func (rt *runRuntime) checkGitCommitProgress() {
	rt.mu.Lock()
	dirs := make([]string, 0, len(rt.watchedGitDirs))
	for d, enabled := range rt.watchedGitDirs {
		if enabled {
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

func (rt *runRuntime) triggerWrapUp(reason string) {
	var sessionsToCancel []adapter.AgentSession

	rt.mu.Lock()
	if rt.wrappingUp || rt.status.IsTerminal() {
		rt.mu.Unlock()
		return
	}
	rt.wrappingUp = true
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

	_, _ = rt.engine.store.MutateRun(rt.runID, func(r *store.RunRecord) error {
		r.Status = store.RunStatusWrappingUp
		r.PauseReason = reason
		return nil
	})
	_, _ = rt.engine.store.AppendRunEvent(rt.runID, "run_wrapping_up", "system", map[string]string{"reason": reason})

	for _, s := range sessionsToCancel {
		_ = s.CancelTurn(context.Background())
	}

	wrapMsg := fmt.Sprintf("Рабочий бюджет завершён (причина: %s). Второстепенные воркеры остановлены. Собери результаты из артефактов на доске и немедленно вызови team_complete_run с итоговым отчётом.", reason)
	_ = rt.enqueueMessage("system", rt.entryID, "high", wrapMsg, nil, true)
}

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
		if ag.session != nil {
			if sid := ag.session.ProviderSessionID(); sid != "" {
				ag.providerSessionID = sid
			}
			sessionsToClose = append(sessionsToClose, ag.session)
			ag.session = nil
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
		if ag.session != nil {
			if sid := ag.session.ProviderSessionID(); sid != "" {
				ag.providerSessionID = sid
			}
			sessionsToClose = append(sessionsToClose, ag.session)
			ag.session = nil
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

func (rt *runRuntime) syncAgentToStore(ag *agentRuntime) {
	rt.mu.Lock()
	snap := rt.snapshotAgentLocked(ag)
	rt.mu.Unlock()

	_, _ = rt.engine.store.MutateRun(rt.runID, func(r *store.RunRecord) error {
		mergeAgentSnapshots(r, map[string]store.AgentStateSnapshot{ag.id: snap})
		return nil
	})
}

func (rt *runRuntime) syncAllAgentsToStore() {
	for _, id := range rt.memberOrder {
		rt.syncAgentToStore(rt.agents[id])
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
	if !exists {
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
		if ag.session != nil {
			if sid := ag.session.ProviderSessionID(); sid != "" {
				ag.providerSessionID = sid
			}
			sessions = append(sessions, ag.session)
			ag.session = nil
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
		_ = rt.enqueueMessage("system", team.Entry, "high", "Run resumed. Review board artifacts and continue executing the goal.", nil, true)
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
			if !exists {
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
		if _, exists := rec.Agents[target]; !exists {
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
		if !exists {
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
		allowWorktree := ag.allowWorktree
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
			newStaged, newRODirs, sErr = StageAgentSkills(e.ws, agentSkillsDir, res.Skills)
			if sErr != nil {
				return nil, sErr
			}
			if newHasMeta != oldHasMeta {
				tok, tErr := e.mcpSrv.RegisterAgent(mcp.AgentContext{
					RunID:          runID,
					AgentID:        agentID,
					IsTeamRun:      true,
					CanComplete:    effMember.CanComplete,
					AllowWorktree:  allowWorktree,
					HasHarnessMeta: newHasMeta,
				})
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
		if rt.status.IsTerminal() {
			rt.mu.Unlock()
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
					ag.mcpToken = newMCPTok
				}
			}
			if needSessionReset {
				oldSess = ag.session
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
				_ = oldSess.Close()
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
				r.MemberOverrides[agentID] = merged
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

// ReconcileInterruptedRuns performs Event-Sourced Crash Recovery on daemon startup (§6.3 ARCHITECTURE.md).
// It scans persisted runs that were left active when the daemon exited, verifies pending message queues
// (`message_queued - message_delivered`) from events.jsonl, and transitions them to `paused_interrupted`.
func (e *Engine) ReconcileInterruptedRuns(_ context.Context) ([]store.RunRecord, error) {
	runs, err := e.store.ListRuns()
	if err != nil {
		return nil, err
	}

	var recovered []store.RunRecord
	for _, r := range runs {
		if r.Status.IsTerminal() || r.Status == store.RunStatusPaused || r.Status == store.RunStatusPausedQuota || r.Status == store.RunStatusPausedInterrupted {
			continue
		}

		e.runsMu.Lock()
		_, isLive := e.runs[r.ID]
		e.runsMu.Unlock()
		if isLive {
			continue
		}

		undelivered, rErr := reconstructUndeliveredInboxes(e.store, r.ID)
		if rErr != nil {
			continue
		}
		pendingCount := countMessages(undelivered)
		if r.Status == store.RunStatusWaitingUser && pendingCount == 0 {
			continue
		}

		updated, uErr := e.store.MutateRun(r.ID, func(rec *store.RunRecord) error {
			rec.Status = store.RunStatusPausedInterrupted
			rec.PauseReason = "daemon_restarted"
			for id, snap := range rec.Agents {
				snap.CurrentTool = ""
				if snap.ProviderSessionID != "" {
					snap.Status = store.AgentStatusHibernated
				} else {
					snap.Status = store.AgentStatusIdle
				}
				rec.Agents[id] = snap
			}
			return nil
		})
		if uErr != nil {
			continue
		}

		_, _ = e.store.AppendRunEvent(r.ID, "run_interrupted_recovered", "system", map[string]any{
			"undelivered_messages": pendingCount,
		})
		recovered = append(recovered, *updated)
	}
	return recovered, nil
}

// ReconstructUndeliveredMessages returns the pending undelivered inbox per agent from events.jsonl (`queued - delivered`).
func ReconstructUndeliveredMessages(st *store.Store, runID string) (map[string][]queuedMessage, error) {
	return reconstructUndeliveredInboxes(st, runID)
}

func reconstructUndeliveredInboxes(st *store.Store, runID string) (map[string][]queuedMessage, error) {
	events, err := st.ReadRunEvents(runID, 0)
	if err != nil {
		return nil, err
	}

	var queuedOrder []queuedMessage
	deliveredSet := make(map[string]bool)

	for _, ev := range events {
		switch ev.Type {
		case "message_queued":
			var q queuedMessage
			if json.Unmarshal(ev.Payload, &q) == nil && q.MessageID != "" {
				queuedOrder = append(queuedOrder, q)
			}
		case "message_delivered":
			var d struct {
				MessageIDs []string `json:"message_ids"`
			}
			if json.Unmarshal(ev.Payload, &d) == nil {
				for _, id := range d.MessageIDs {
					deliveredSet[id] = true
				}
			}
		}
	}

	res := make(map[string][]queuedMessage)
	for _, q := range queuedOrder {
		if !deliveredSet[q.MessageID] {
			res[q.To] = append(res[q.To], q)
		}
	}
	// Preserve priority order (high before normal) within each agent's recovered inbox.
	for agentID, box := range res {
		sort.SliceStable(box, func(i, j int) bool {
			pi := box[i].Priority == "high"
			pj := box[j].Priority == "high"
			if pi != pj {
				return pi
			}
			return false
		})
		res[agentID] = box
	}
	return res, nil
}

func countMessages(boxes map[string][]queuedMessage) int {
	n := 0
	for _, b := range boxes {
		n += len(b)
	}
	return n
}

func IsContextCancel(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
