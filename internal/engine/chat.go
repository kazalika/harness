package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/mcp"
	"harness/internal/store"
)

// CreateChatParams configures a new Single Chat session.
type CreateChatParams struct {
	Title string

	ContextPaths []string
	Cwd          string
	ProfileSet   string
	Tier         string
	Backend      string
	Model        string
	Effort       string
	PersonaID    string
	Skills       []string
	Autonomy     string
}

// SwitchChatModelParams updates model, backend, persona, or skills on an existing Single Chat.
type SwitchChatModelParams struct {
	ProfileSet string
	Tier       string
	Backend    string
	Model      string
	Effort     string
	PersonaID  *string
	Skills     *[]string
	Autonomy   string
}

// PromoteChatParams configures promoting a Single Chat into a full Team Run.
type PromoteChatParams struct {
	ChatID string
	TeamID string
	Goal   string

	ContextPaths    []string
	Cwd             string
	ProfileSet      string
	Unattended      *bool
	Autonomy        string
	MemberOverrides map[string]store.RunMemberOverride
}

type chatRuntime struct {
	turnMu     sync.Mutex
	skillsRoot string
	configMu   sync.Mutex // serialize session setup with switches, never held during PromptTurn

	mu                   sync.Mutex
	turnID               uint64
	cancelTurn           context.CancelFunc
	session              adapter.AgentSession
	backend              string
	mcpToken             string
	pendingPermReqID     string
	wsRoots              []string
	wsLockReadOnly       bool
	wsUnlock             func()
	wsTurnCtx            context.Context
	pendingNotifications []CuratorNotification
	drainerRunning       bool
	autoWakeupsSinceUser int
}

func (c *chatRuntime) getSession() (adapter.AgentSession, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session, c.backend
}

func (c *chatRuntime) setSession(sess adapter.AgentSession, backend string) {
	c.mu.Lock()
	old := c.session
	c.session = sess
	c.backend = backend
	c.mu.Unlock()
	if old != nil && old != sess {
		_ = old.Close()
	}
}

func (c *chatRuntime) closeSession() {
	c.mu.Lock()
	old := c.session
	c.session = nil
	c.backend = ""
	c.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

func (c *chatRuntime) revokeChatToken(e *Engine) {
	c.mu.Lock()
	token := c.mcpToken
	c.mcpToken = ""
	c.mu.Unlock()
	if token != "" {
		e.mcpSrv.UnregisterToken(token)
	}
}

func (e *Engine) getOrCreateChatRuntime(chatID string) *chatRuntime {
	e.chatsMu.Lock()
	defer e.chatsMu.Unlock()
	rt, ok := e.chats[chatID]
	if !ok {
		rt = &chatRuntime{}
		e.chats[chatID] = rt
	}
	return rt
}

func (e *Engine) resolveChatModelAndPersona(profileSet, tier, backend, model, effort, personaID string, skills []string) (string, string, string, string, []string, *config.Persona) {
	var persona *config.Persona
	if strings.TrimSpace(personaID) != "" {
		if p, ok := e.ws.GetPersona(strings.TrimSpace(personaID)); ok {
			persona = p
		}
	}

	effTier := strings.TrimSpace(tier)
	if effTier == "" && persona != nil && persona.DefaultTier != "" {
		effTier = persona.DefaultTier
	}
	if effTier == "" {
		effTier = config.DefaultTier
	}

	tierProf, hasTier := e.ws.ResolveModelTier(effTier, profileSet)

	effBackend := strings.TrimSpace(backend)
	if effBackend == "" && hasTier && tierProf.Backend != "" {
		effBackend = tierProf.Backend
	}
	if effBackend == "" {
		effBackend = config.DefaultBackend
	}

	effModel := strings.TrimSpace(model)
	if effModel == "" && hasTier && tierProf.Model != "" {
		effModel = tierProf.Model
	}
	if effModel == "" {
		effModel = config.DefaultModel
	}

	effEffort := strings.TrimSpace(effort)
	if effEffort == "" && hasTier && tierProf.Effort != "" {
		effEffort = tierProf.Effort
	}
	if effEffort == "" && persona != nil && persona.DefaultEffort != "" {
		effEffort = persona.DefaultEffort
	}
	if effEffort == "" {
		effEffort = config.DefaultEffort
	}

	effSkills := append([]string(nil), skills...)
	if effSkills == nil && persona != nil && len(persona.SuggestedSkills) > 0 {
		effSkills = append([]string(nil), persona.SuggestedSkills...)
	}

	return effTier, effBackend, effModel, effEffort, effSkills, persona
}

// CreateChat creates a new Single Chat, auto-creating a visible ~/HarnessWorkspaces/<date>-<slug> folder if Cwd is empty.
func (e *Engine) CreateChat(_ context.Context, params CreateChatParams) (*store.ChatRecord, error) {
	title := strings.TrimSpace(params.Title)
	if title == "" {
		title = "New Chat"
	}
	cwd, err := EnsureWorkspaceDir(params.Cwd, e.ws.EffectiveScratchDir(), title)
	if err != nil {
		return nil, err
	}
	paths, files, err := normalizeContext(cwd, params.ContextPaths)
	if err != nil {
		return nil, err
	}

	effTier, effBackend, effModel, effEffort, effSkills, persona := e.resolveChatModelAndPersona(
		params.ProfileSet, params.Tier, params.Backend, params.Model, params.Effort, params.PersonaID, params.Skills,
	)

	rawAutonomy := strings.TrimSpace(params.Autonomy)
	var autonomyMode adapter.AutonomyMode
	if rawAutonomy != "" && !strings.EqualFold(rawAutonomy, "inherit") && !strings.EqualFold(rawAutonomy, "system-default") {
		if !adapter.IsValidAutonomyMode(rawAutonomy) {
			return nil, fmt.Errorf("invalid autonomy mode %q", params.Autonomy)
		}
		autonomyMode = adapter.NormalizeAutonomyMode(rawAutonomy)
	}
	if autonomyMode == "" && persona != nil && persona.DefaultAutonomy != "" {
		autonomyMode = adapter.NormalizeAutonomyMode(string(persona.DefaultAutonomy))
	}
	if autonomyMode == "" {
		autonomyMode = adapter.NormalizeAutonomyMode(string(e.ws.EffectiveDefaultAutonomy()))
	}
	if autonomyMode == "" {
		autonomyMode = adapter.AutonomyWorkspaceAuto
	}

	return e.store.CreateChat(store.ChatRecord{
		Title:        title,
		ContextPaths: paths,
		FocusFiles:   files,
		Cwd:          cwd,
		Backend:      effBackend,
		Model:        effModel,
		Effort:       effEffort,
		Tier:         effTier,
		PersonaID:    strings.TrimSpace(params.PersonaID),
		Skills:       effSkills,
		Autonomy:     string(autonomyMode),
	})
}

// SwitchChatModel switches model, effort, backend, persona, or skills on a Single Chat.
// Same-backend model changes execute live via SetModel; cross-backend switches trigger ContextHydrator on next message.
func (e *Engine) SwitchChatModel(ctx context.Context, chatID string, params SwitchChatModelParams) (*store.ChatRecord, error) {
	rt := e.getOrCreateChatRuntime(chatID)
	rt.configMu.Lock()
	defer rt.configMu.Unlock()

	cur, err := e.store.GetChat(chatID)
	if err != nil {
		return nil, err
	}

	personaID := cur.PersonaID
	if params.PersonaID != nil {
		personaID = strings.TrimSpace(*params.PersonaID)
	}
	skills := cur.Skills
	if params.Skills != nil {
		skills = append([]string(nil), (*params.Skills)...)
	}

	tierInput := params.Tier
	backendInput := params.Backend
	modelInput := params.Model
	effortInput := params.Effort

	// When neither tier, backend, nor model is specified in params, keep existing backend/model and only update changed fields.
	var effTier, effBackend, effModel, effEffort string
	if tierInput == "" && backendInput == "" && modelInput == "" {
		effTier = cur.Tier
		effBackend = cur.Backend
		effModel = cur.Model
		effEffort = cur.Effort
		if effortInput != "" {
			effEffort = effortInput
		}
	} else if tierInput != "" && backendInput == "" && modelInput == "" {
		effTier, effBackend, effModel, effEffort, _, _ = e.resolveChatModelAndPersona(params.ProfileSet, tierInput, "", "", effortInput, personaID, skills)
	} else {
		effTier = tierInput
		if effTier == "" {
			effTier = cur.Tier
		}
		effBackend = backendInput
		if effBackend == "" {
			effBackend = cur.Backend
		}
		effModel = modelInput
		if effModel == "" {
			effModel = cur.Model
		}
		effEffort = effortInput
		if effEffort == "" {
			effEffort = cur.Effort
		}
	}

	rawAutonomy := strings.TrimSpace(params.Autonomy)
	var normAutonomy adapter.AutonomyMode
	if rawAutonomy != "" {
		if strings.EqualFold(rawAutonomy, "inherit") || strings.EqualFold(rawAutonomy, "system-default") {
			normAutonomy = adapter.NormalizeAutonomyMode(string(e.ws.EffectiveDefaultAutonomy()))
			if normAutonomy == "" {
				normAutonomy = adapter.AutonomyWorkspaceAuto
			}
		} else {
			if !adapter.IsValidAutonomyMode(rawAutonomy) {
				return nil, fmt.Errorf("invalid autonomy mode %q", params.Autonomy)
			}
			normAutonomy = adapter.NormalizeAutonomyMode(rawAutonomy)
		}
	}

	backendChanged := !strings.EqualFold(cur.Backend, effBackend)
	personaOrSkillsChanged := personaID != cur.PersonaID || !equalStringSlices(skills, cur.Skills)
	modelOrEffortChanged := !strings.EqualFold(cur.Model, effModel) || !strings.EqualFold(cur.Effort, effEffort) ||
		params.Model != "" || params.Effort != "" || params.Tier != "" || params.Backend != ""
	autonomyChanged := normAutonomy != "" && string(normAutonomy) != cur.Autonomy

	if backendChanged || personaOrSkillsChanged {
		rt.closeSession()
	} else if sess, liveBackend := rt.getSession(); sess != nil && strings.EqualFold(liveBackend, effBackend) {
		if modelOrEffortChanged {
			_ = sess.SetModel(ctx, effModel, effEffort)
		}
		if normAutonomy != "" {
			_ = sess.SetAutonomy(ctx, normAutonomy)
			if normAutonomy == adapter.AutonomyFullAuto {
				rt.mu.Lock()
				reqID := rt.pendingPermReqID
				rt.mu.Unlock()
				if reqID != "" {
					_ = sess.ResolvePermission(ctx, reqID, true)
				}
			}
		}
	}

	updated, err := e.store.MutateChat(chatID, func(rec *store.ChatRecord) error {
		rec.Tier = effTier
		rec.Backend = effBackend
		rec.Model = effModel
		rec.Effort = effEffort
		rec.PersonaID = personaID
		rec.Skills = skills
		if normAutonomy != "" {
			rec.Autonomy = string(normAutonomy)
		}
		if backendChanged {
			// Clear ProviderSessionID so ContextHydrator hydrates conversation history onto the new provider!
			rec.ProviderSessionID = ""
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if !hasHarnessMetaSkill(updated.Skills) {
		rt.revokeChatToken(e)
	}
	if modelOrEffortChanged || backendChanged || personaOrSkillsChanged || !autonomyChanged {
		_, _ = e.store.AppendChatEvent(chatID, "model_switched", "system", map[string]any{
			"backend":         updated.Backend,
			"model":           updated.Model,
			"effort":          updated.Effort,
			"backend_changed": backendChanged,
		})
	}
	if autonomyChanged {
		_, _ = e.store.AppendChatEvent(chatID, "autonomy_updated", "system", map[string]any{
			"autonomy": updated.Autonomy,
		})
	}
	return updated, nil
}

// SendChatMessage executes a user message turn in a Single Chat, streaming events into events.jsonl.
func (e *Engine) SendChatMessage(ctx context.Context, chatID, text string) (*adapter.TurnResult, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, fmt.Errorf("chat message must not be empty")
	}

	rt := e.getOrCreateChatRuntime(chatID)
	rt.turnMu.Lock()
	defer rt.turnMu.Unlock()

	return e.runChatTurnLocked(ctx, rt, chatID, text, true)
}

// runChatTurnLocked is the single executor for human and reactive turns.
// Both callers hold turnMu. The mutex gives exclusion, not FIFO ordering.
// A future inbox should order human messages before this point and coalesce
// only notifications, preserving the wakeup limit and drain reservations.
func (e *Engine) runChatTurnLocked(ctx context.Context, rt *chatRuntime, chatID, text string, human bool) (*adapter.TurnResult, error) {
	if ctx.Value(reservedChat{}) != chatID {
		admitted, finish, err := e.admit(ctx, chatID)
		if err != nil {
			return nil, err
		}
		defer finish()
		ctx = admitted
	}
	if err := e.lifetime.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	rt.mu.Lock()
	rt.turnID++
	id := rt.turnID
	rt.cancelTurn = cancel
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		if rt.turnID == id {
			rt.cancelTurn = nil
		}
		rt.mu.Unlock()
		cancel()
	}()
	stop := context.AfterFunc(e.lifetime, cancel)
	defer stop()

	rt.configMu.Lock()
	preparing := true
	defer func() {
		if preparing {
			rt.configMu.Unlock()
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	chat, err := e.store.GetChat(chatID)
	if err != nil {
		return nil, err
	}

	ad, ok := e.GetAdapter(chat.Backend)
	if !ok {
		return nil, fmt.Errorf("unknown backend adapter %q", chat.Backend)
	}

	sess, liveBackend := rt.getSession()
	reuse := sess != nil && strings.EqualFold(liveBackend, chat.Backend)
	var priorEvents []store.Event
	if !reuse && !e.hydrator.ShouldNativeResume(chat.LastProviderBackend, chat.Backend, chat.ProviderSessionID, false) {
		priorEvents, err = e.store.ReadChatEvents(chatID, 0)
		if err != nil {
			return nil, err
		}
	}

	if human {
		if _, err := e.store.AppendChatEvent(chatID, "user_message", "user", map[string]string{"text": text}); err != nil {
			return nil, err
		}

		rt.mu.Lock()
		rt.autoWakeupsSinceUser = 0
		rt.mu.Unlock()

		// Auto-title chat on first message if title is still "New Chat".
		if chat.TurnCount == 0 && (chat.Title == "" || chat.Title == "New Chat") {
			autoTitle := truncateRunes(text, 48)
			_, _ = e.store.MutateChat(chatID, func(rec *store.ChatRecord) error {
				if rec.Title == "" || rec.Title == "New Chat" {
					rec.Title = autoTitle
				}
				return nil
			})
		}
	}

	var persona *config.Persona
	wsAccess := config.WorkspaceReadWrite
	if chat.PersonaID != "" {
		if p, exists := e.ws.GetPersona(chat.PersonaID); exists {
			persona = p
			if p.WorkspaceAccess != "" {
				wsAccess = p.WorkspaceAccess
			}
		}
	}

	var hydrated bool
	var hydratedBrief string
	if !reuse {
		sess, hydrated, hydratedBrief, err = e.ensureChatSession(ctx, rt, ad, chat, persona, wsAccess, priorEvents)
		if err != nil {
			return nil, err
		}
	}
	preparing = false
	rt.configMu.Unlock()

	promptToSend := text
	if hydrated && hydratedBrief != "" {
		if human {
			promptToSend = hydratedBrief + "\n\n---\n### Current User Message\n" + text
		} else {
			promptToSend = hydratedBrief + "\n\n---\n" + text
		}
	}

	roots := append(contextDirs(chat.Cwd, chat.ContextPaths, chat.FocusFiles), chat.Cwd)
	unlockCwd, err := e.wsLocks.acquireRoots(ctx, roots, wsAccess == config.WorkspaceReadOnly)
	if err != nil {
		return nil, err
	}
	rt.mu.Lock()
	rt.wsRoots, rt.wsLockReadOnly, rt.wsUnlock, rt.wsTurnCtx = roots, wsAccess == config.WorkspaceReadOnly, unlockCwd, ctx
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		unlock := rt.wsUnlock
		rt.wsRoots, rt.wsLockReadOnly, rt.wsUnlock, rt.wsTurnCtx = nil, false, nil, nil
		rt.mu.Unlock()
		if unlock != nil {
			unlock()
		}
	}()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res, turnErr := sess.PromptTurn(ctx, promptToSend, func(ev adapter.StreamEvent) {
		switch ev.Type {
		case adapter.StreamSessionInfo:
			if ev.Title != "" {
				_, _ = e.store.MutateChat(chatID, func(rec *store.ChatRecord) error {
					rec.Title = ev.Title
					return nil
				})
				_, _ = e.store.AppendChatEvent(chatID, "session_info", "assistant", map[string]string{"title": ev.Title})
			}
		case adapter.StreamThoughtDelta:
			_, _ = e.store.AppendChatEvent(chatID, "thought_delta", "assistant", map[string]string{"text": ev.Text})
		case adapter.StreamTextDelta:
			_, _ = e.store.AppendChatEvent(chatID, "text_delta", "assistant", map[string]string{"text": ev.Text})
		case adapter.StreamToolCall:
			_, _ = e.store.AppendChatEvent(chatID, "tool_call", "assistant", ev)
		case adapter.StreamToolCallUpdate:
			_, _ = e.store.AppendChatEvent(chatID, "tool_call_update", "assistant", ev)
		case adapter.StreamPermissionRequested:
			_, _ = e.store.AppendChatEvent(chatID, "permission_requested", "assistant", ev.Permission)
		case adapter.StreamPermissionResolved:
			_, _ = e.store.AppendChatEvent(chatID, "permission_resolved", "assistant", ev)
		case adapter.StreamUsageUpdate:
			_, _ = e.store.AppendChatEvent(chatID, "usage_update", "assistant", ev)
		}
	})

	sid := sess.ProviderSessionID()
	if res.ProviderSessionID != "" {
		sid = res.ProviderSessionID
	}

	_, _ = e.store.MutateChat(chatID, func(rec *store.ChatRecord) error {
		if live, _ := rt.getSession(); sid != "" && live == sess && strings.EqualFold(rec.Backend, chat.Backend) {
			rec.ProviderSessionID = sid
			rec.LastProviderBackend = chat.Backend
		}
		if turnErr == nil {
			rec.TurnCount++
		}
		rec.TotalToolCalls += res.ToolCallsCount
		return nil
	})

	if turnErr != nil {
		if !human && res.Usage == nil && (turnErr == ErrDraining || e.lifetime.Err() != nil) {
			return &res, turnErr
		}
		if _, err := e.store.AppendChatEvent(chatID, "turn_failed", "assistant", map[string]any{
			"error": turnErr.Error(), "usage": res.Usage,
		}); err != nil {
			log.Printf("chat %s: %v", chatID, err)
		}
		return &res, turnErr
	}

	_, _ = e.store.AppendChatEvent(chatID, "assistant_message", "assistant", map[string]any{
		"text":             res.Text,
		"stop_reason":      res.StopReason,
		"tool_calls_count": res.ToolCallsCount,
		"duration_ms":      res.DurationMs,
		"usage":            res.Usage,
	})
	return &res, nil
}

// CancelChatTurn also covers session startup and workspace acquisition.
func (e *Engine) CancelChatTurn(_ context.Context, chatID string) error {
	e.chatsMu.Lock()
	rt, ok := e.chats[chatID]
	e.chatsMu.Unlock()
	if !ok {
		return nil
	}
	// Capture only this turn's context. The session can be reused by the
	// next turn before cancellation runs. Adapters propagate ctx cancellation.
	rt.mu.Lock()
	cancel := rt.cancelTurn
	rt.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// ResolveChatPermission approves or denies an interactive permission request on chatID.
func (e *Engine) ResolveChatPermission(ctx context.Context, chatID, requestID string, allow bool) error {
	e.chatsMu.Lock()
	rt, ok := e.chats[chatID]
	e.chatsMu.Unlock()
	if !ok {
		return fmt.Errorf("chat %q has no active session", chatID)
	}
	sess, _ := rt.getSession()
	if sess == nil {
		return fmt.Errorf("chat %q has no active session", chatID)
	}
	return sess.ResolvePermission(ctx, requestID, allow)
}

// PromoteChatToTeam promotes a Single Chat into a full Team Run, writing the prior dialogue
// into the initial board artifact `chat-context.md` and launching the team with Goal (§7.1 ARCHITECTURE.md).
func (e *Engine) PromoteChatToTeam(ctx context.Context, params PromoteChatParams) (*store.RunRecord, error) {
	chat, err := e.store.GetChat(params.ChatID)
	if err != nil {
		return nil, err
	}
	events, err := e.store.ReadChatEvents(params.ChatID, 0)
	if err != nil {
		return nil, err
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "# Promoted Chat Context: %s\n\n", chat.Title)
	fmt.Fprintf(&sb, "- **Source Chat ID:** `%s`\n", chat.ID)
	fmt.Fprintf(&sb, "- **Workspace:** `%s`\n", chat.Cwd)
	fmt.Fprintf(&sb, "- **Previous Model:** `%s` (`%s`)\n\n", chat.Model, chat.Backend)
	sb.WriteString("## Conversation Transcript\n\n")

	var lastUserMsg string
	for _, ev := range events {
		switch ev.Type {
		case "user_message":
			var p struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && p.Text != "" {
				lastUserMsg = p.Text
				fmt.Fprintf(&sb, "### User\n%s\n\n", p.Text)
			}
		case "assistant_message":
			var p struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && p.Text != "" {
				fmt.Fprintf(&sb, "### Assistant\n%s\n\n", p.Text)
			}
		}
	}

	goal := strings.TrimSpace(params.Goal)
	if goal == "" {
		if lastUserMsg != "" {
			goal = fmt.Sprintf("Continue and execute task from chat %q (see board artifact chat-context.md): %s", chat.Title, truncateRunes(lastUserMsg, 400))
		} else {
			goal = fmt.Sprintf("Execute task from promoted chat %q (see board artifact chat-context.md)", chat.Title)
		}
	}

	cwd := strings.TrimSpace(params.Cwd)
	if cwd == "" {
		cwd = chat.Cwd
	}

	if params.ContextPaths == nil {
		params.ContextPaths = chat.ContextPaths
	}
	runRec, err := e.StartRun(ctx, StartRunParams{
		ContextPaths:    params.ContextPaths,
		TeamID:          params.TeamID,
		Goal:            goal,
		SourceChatID:    chat.ID,
		Cwd:             cwd,
		ProfileSet:      params.ProfileSet,
		Unattended:      params.Unattended,
		Autonomy:        params.Autonomy,
		MemberOverrides: params.MemberOverrides,
		InitialArtifacts: []InitialArtifact{
			{
				Name:    "chat-context.md",
				Summary: fmt.Sprintf("Transcript and context promoted from Single Chat %q", chat.Title),
				Content: sb.String(),
			},
		},
	})
	if err != nil {
		return nil, err
	}

	_, _ = e.store.MutateChat(chat.ID, func(rec *store.ChatRecord) error {
		rec.PromotedRunIDs = append(rec.PromotedRunIDs, runRec.ID)
		return nil
	})
	_, _ = e.store.AppendChatEvent(chat.ID, "chat_promoted_to_team", "system", map[string]string{
		"run_id":  runRec.ID,
		"team_id": params.TeamID,
		"goal":    goal,
	})
	return runRec, nil
}

func (e *Engine) ensureChatSession(
	ctx context.Context,
	rt *chatRuntime,
	ad adapter.BackendAdapter,
	rec *store.ChatRecord,
	persona *config.Persona,
	wsAccess config.WorkspaceAccess,
	priorEvents []store.Event,
) (adapter.AgentSession, bool, string, error) {
	hydrated := false
	hydratedBrief := ""
	canResume := e.hydrator.ShouldNativeResume(rec.LastProviderBackend, rec.Backend, rec.ProviderSessionID, false)
	resumeID := ""
	if canResume {
		resumeID = rec.ProviderSessionID
	} else if len(priorEvents) > 0 {
		hydrated = true
		hydratedBrief = e.hydrator.BuildHydratedBrief("cross_provider_or_session_recovery", nil, priorEvents, "")
	}

	skillsRoot := filepath.Join(e.store.ChatDir(rec.ID), "skills")
	rt.skillsRoot = skillsRoot
	staged, roSkillDirs, err := e.stageSkills(skillsRoot, rec.Skills)
	if err != nil {
		return nil, false, "", err
	}

	skillEnv, _ := e.ws.ResolveSkillEnv(rec.Skills)
	extMCPs, mcpErr := e.ws.ResolveExternalMCPs(rec.Skills, nil)
	if mcpErr != nil {
		return nil, false, "", mcpErr
	}
	hasMeta := hasHarnessMetaSkill(rec.Skills)

	// Single Chat sets CoordinationMCP = nil (0 extra MCP tokens!) UNLESS harness-meta skill is attached.
	var mcpCfg *adapter.MCPClientConfig
	if hasMeta {
		rt.mu.Lock()
		tok := rt.mcpToken
		rt.mu.Unlock()
		if tok == "" {
			var tErr error
			tok, tErr = e.mcpSrv.RegisterAgent(mcp.AgentContext{
				ChatID:         rec.ID,
				AgentID:        "chat",
				IsTeamRun:      false,
				HasHarnessMeta: true,
			})
			if tErr != nil {
				return nil, false, "", tErr
			}
			rt.mu.Lock()
			rt.mcpToken = tok
			rt.mu.Unlock()
		}
		mcpCfg = &adapter.MCPClientConfig{
			ServerName:  "harness",
			EndpointURL: e.MCPEndpointURL(),
			BearerToken: tok,
		}
	}

	sysEnvelope := e.hydrator.BuildSystemEnvelope(SystemEnvelopeInput{
		IsTeamRun:       false,
		RoleID:          "assistant",
		Persona:         persona,
		ContextPaths:    rec.ContextPaths,
		FocusFiles:      rec.FocusFiles,
		Cwd:             rec.Cwd,
		WorkspaceAccess: wsAccess,
		HasHarnessMeta:  hasMeta,
		StagedSkills:    staged,
	})

	autonomy := adapter.NormalizeAutonomyMode(rec.Autonomy)
	if autonomy == "" {
		autonomy = adapter.NormalizeAutonomyMode(string(e.ws.EffectiveDefaultAutonomy()))
	}
	if autonomy == "" {
		autonomy = adapter.AutonomyWorkspaceAuto
	}

	newSess, sErr := ad.StartSession(ctx, adapter.SessionConfig{
		AgentID:                 "chat",
		AdditionalDirs:          contextDirs(rec.Cwd, rec.ContextPaths, rec.FocusFiles),
		Cwd:                     rec.Cwd,
		ReadOnlySkillDirs:       roSkillDirs,
		Env:                     skillEnv,
		Model:                   rec.Model,
		Effort:                  rec.Effort,
		Autonomy:                autonomy,
		WorkspaceAccess:         string(wsAccess),
		IsolateGlobalMCP:        false,
		ResumeProviderSessionID: resumeID,
		BootstrapBrief:          hydratedBrief,
		SystemPromptAppend:      sysEnvelope,
		CoordinationMCP:         mcpCfg,
		ExternalMCPs:            toAdapterExternalMCPs(extMCPs),
		OnPermissionRequest: func(_ context.Context, req adapter.PermissionRequest) {
			rt.mu.Lock()
			rt.pendingPermReqID = req.RequestID
			rt.mu.Unlock()
		},
		OnPermissionResolved: func(_ string, _ bool) {
			rt.mu.Lock()
			rt.pendingPermReqID = ""
			rt.mu.Unlock()
		},
	})
	if sErr != nil {
		return nil, false, "", sErr
	}
	if err := ctx.Err(); err != nil {
		if closeErr := newSess.Close(); closeErr != nil {
			log.Printf("chat %s: close canceled session: %v", rec.ID, closeErr)
		}
		return nil, false, "", err
	}
	rt.setSession(newSess, rec.Backend)
	return newSess, hydrated, hydratedBrief, nil
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// CuratorNotification is persisted immediately and batched for the next chat turn.
type CuratorNotification struct {
	RunID                string   `json:"run_id"`
	TeamID               string   `json:"team_id"`
	TeamName             string   `json:"team_name,omitempty"`
	Event                string   `json:"event"`
	Status               string   `json:"status"`
	Summary              string   `json:"summary,omitempty"`
	Question             string   `json:"question,omitempty"`
	AgentID              string   `json:"agent_id,omitempty"`
	RequestID            string   `json:"request_id,omitempty"`
	ToolName             string   `json:"tool_name,omitempty"`
	RecommendedArtifacts []string `json:"recommended_artifacts,omitempty"`
}

func (rt *runRuntime) notifyCurator(n CuratorNotification) {
	if rt.orchestratedByChat && rt.sourceChatID != "" {
		n.RunID, n.TeamID, n.TeamName = rt.runID, rt.team.ID, rt.team.Name
		rt.engine.notifyCuratorChat(rt.sourceChatID, n)
	}
}

func (e *Engine) notifyCuratorChat(chatID string, n CuratorNotification) {
	if chatID == "" || e.lifetime.Err() != nil {
		return
	}
	if _, err := e.store.GetChat(chatID); err != nil {
		return
	}
	if _, err := e.store.AppendChatEvent(chatID, "curator_run_update", "system", n); err != nil {
		log.Printf("curator %s: record update: %v", chatID, err)
		return
	}
	rt := e.getOrCreateChatRuntime(chatID)
	e.chatsMu.Lock()
	defer e.chatsMu.Unlock()
	if e.lifetime.Err() != nil {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.pendingNotifications = append(rt.pendingNotifications, n)
	if !rt.drainerRunning {
		rt.drainerRunning = true
		e.wakeupWG.Add(1)
		go e.drainCuratorWakeups(chatID, rt)
	}
}

func (e *Engine) drainCuratorWakeups(chatID string, rt *chatRuntime) {
	defer e.wakeupWG.Done()
	for {
		rt.turnMu.Lock()
		rt.mu.Lock()
		batch := rt.pendingNotifications
		rt.pendingNotifications = nil
		limited := rt.autoWakeupsSinceUser >= 8
		if len(batch) == 0 || limited || e.lifetime.Err() != nil {
			rt.drainerRunning = false
			rt.mu.Unlock()
			if len(batch) > 0 && limited && e.lifetime.Err() == nil {
				if _, err := e.store.AppendChatEvent(chatID, "system_notice", "system", map[string]string{"text": "После 8 автоматических ходов Куратор ждёт сообщения пользователя."}); err != nil {
					log.Printf("curator %s: %v", chatID, err)
				}
			}
			rt.turnMu.Unlock()
			return
		}
		rt.autoWakeupsSinceUser++
		rt.mu.Unlock()

		var res *adapter.TurnResult
		data, err := json.Marshal(batch)
		if err == nil {
			prompt := "[Уведомление Harness о запущенных командах]\n" + string(data)
			res, err = e.runChatTurnLocked(e.lifetime, rt, chatID, prompt, false)
		}
		if res == nil && err != nil && err != ErrDraining && e.lifetime.Err() == nil {
			if _, writeErr := e.store.AppendChatEvent(chatID, "turn_failed", "assistant", map[string]string{"error": err.Error()}); writeErr != nil {
				log.Printf("curator %s: %v", chatID, writeErr)
			}
		}
		rt.turnMu.Unlock()
	}
}
