package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/mcp"
	"harness/internal/store"
)

// Options configures Engine timing, context hydration, adapters, and loopback MCP endpoint URL.
type Options struct {
	Workspace             *config.Workspace
	Store                 *store.Store
	Adapters              []adapter.BackendAdapter
	MCPEndpointURL        string        // e.g. "http://127.0.0.1:4700/mcp"
	CoalesceWindow        time.Duration // Default 800ms (use e.g. 10ms in unit tests)
	ContextWindowEvents   int           // Default 12 recent events for ContextHydrator
	CompletionGracePeriod time.Duration // Default 5s grace after team_complete_run before forced finalize
}

// SystemDoctorReport aggregates backend readiness and OS/environment checks for `harness doctor`.
type SystemDoctorReport struct {
	HomeDir  string                  `json:"home_dir"`
	Backends []adapter.BackendHealth `json:"backends"`
	GitReady bool                    `json:"git_ready"`
	Warnings []string                `json:"warnings,omitempty"`
}

// Engine unifies Single Chat, Team Run scheduling, MCP coordination, ContextHydrator, and Benchmarks.
type Engine struct {
	drain    drainState
	ws       *config.Workspace
	store    *store.Store
	hydrator *ContextHydrator
	wsLocks  *WorkspaceLocker
	mcpSrv   *mcp.Server
	caff     *caffeinateManager

	mu                    sync.RWMutex
	adapters              map[string]adapter.BackendAdapter
	mcpEndpointURL        string
	coalesceWindow        time.Duration
	completionGracePeriod time.Duration

	lifetime context.Context
	shutdown context.CancelFunc
	wakeupWG sync.WaitGroup
	teamMu   sync.RWMutex

	chatsMu sync.Mutex
	chats   map[string]*chatRuntime

	runsMu sync.Mutex
	wakeMu sync.Mutex
	runs   map[string]*runRuntime
}

// New creates and wires a new Engine instance.
func New(opts Options) (*Engine, error) {
	if opts.Workspace == nil {
		return nil, fmt.Errorf("engine requires config.Workspace")
	}
	if opts.Store == nil {
		return nil, fmt.Errorf("engine requires store.Store")
	}
	coalesce := opts.CoalesceWindow
	if coalesce == 0 {
		coalesce = 800 * time.Millisecond
	} else if coalesce < 0 {
		coalesce = 0
	}

	compGrace := opts.CompletionGracePeriod
	if compGrace <= 0 {
		compGrace = 5 * time.Second
	}

	e := &Engine{
		ws:                    opts.Workspace,
		store:                 opts.Store,
		hydrator:              NewContextHydrator(opts.ContextWindowEvents),
		wsLocks:               NewWorkspaceLocker(),
		caff:                  newCaffeinateManager(),
		adapters:              make(map[string]adapter.BackendAdapter),
		mcpEndpointURL:        strings.TrimSpace(opts.MCPEndpointURL),
		coalesceWindow:        coalesce,
		completionGracePeriod: compGrace,
		chats:                 make(map[string]*chatRuntime),
		runs:                  make(map[string]*runRuntime),
	}

	e.lifetime, e.shutdown = context.WithCancel(context.Background())
	e.mcpSrv = mcp.NewServer(e)

	// Register default adapters if none explicitly passed, then overlay opts.Adapters.
	agyBin := opts.Workspace.BinaryPath("agy")
	codexBin := opts.Workspace.BinaryPath("codex")
	e.RegisterAdapter(adapter.NewAgyAdapter(adapter.AgyConfig{
		BinaryPath: agyBin,
		StateDir:   opts.Store.StateDir(),
	}))
	e.RegisterAdapter(adapter.NewCodexAdapter(adapter.CodexConfig{
		BinaryPath: codexBin,
	}))
	for _, ad := range opts.Adapters {
		if ad != nil {
			e.RegisterAdapter(ad)
		}
	}

	if e.mcpEndpointURL == "" {
		srv := opts.Workspace.EffectiveServer()
		e.mcpEndpointURL = fmt.Sprintf("http://%s:%d/mcp", srv.Host, srv.Port)
	}

	return e, nil
}

// Workspace returns the underlying config.Workspace.
func (e *Engine) Workspace() *config.Workspace {
	return e.ws
}

// Store returns the underlying store.Store.
func (e *Engine) Store() *store.Store {
	return e.store
}

// Hydrator returns the Engine's ContextHydrator.
func (e *Engine) Hydrator() *ContextHydrator {
	return e.hydrator
}

// MCPHandler returns the Streamable HTTP MCP handler to mount at `/mcp`.
func (e *Engine) MCPHandler() http.Handler {
	return e.mcpSrv
}

// MCPServer returns the underlying MCP coordination server.
func (e *Engine) MCPServer() *mcp.Server {
	return e.mcpSrv
}

// SetMCPEndpointURL updates the loopback `/mcp` URL injected into new/resumed agent sessions.
func (e *Engine) SetMCPEndpointURL(url string) {
	e.mu.Lock()
	e.mcpEndpointURL = strings.TrimSpace(url)
	e.mu.Unlock()
}

// MCPEndpointURL returns the configured `/mcp` URL.
func (e *Engine) MCPEndpointURL() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.mcpEndpointURL
}

// RegisterAdapter registers or replaces a BackendAdapter by Name().
func (e *Engine) RegisterAdapter(ad adapter.BackendAdapter) {
	if ad == nil {
		return
	}
	e.mu.Lock()
	e.adapters[strings.ToLower(strings.TrimSpace(ad.Name()))] = ad
	e.mu.Unlock()
}

// GetAdapter retrieves a registered BackendAdapter by name.
func (e *Engine) GetAdapter(name string) (adapter.BackendAdapter, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	ad, ok := e.adapters[strings.ToLower(strings.TrimSpace(name))]
	return ad, ok
}

// ListAdapters returns all registered adapters sorted by name.
func (e *Engine) ListAdapters() []adapter.BackendAdapter {
	e.mu.RLock()
	defer e.mu.RUnlock()
	names := make([]string, 0, len(e.adapters))
	for k := range e.adapters {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]adapter.BackendAdapter, 0, len(names))
	for _, k := range names {
		out = append(out, e.adapters[k])
	}
	return out
}

// Doctor queries health across all registered BackendAdapters and git availability.
func (e *Engine) Doctor(ctx context.Context) (SystemDoctorReport, error) {
	rep := SystemDoctorReport{
		HomeDir: e.ws.HomeDir,
	}
	for _, ad := range e.ListAdapters() {
		h, err := ad.Doctor(ctx)
		if err != nil {
			h = adapter.BackendHealth{
				Backend: ad.Name(),
				Ready:   false,
				Message: err.Error(),
			}
		}
		rep.Backends = append(rep.Backends, h)
	}
	rep.GitReady = checkGitInstalled(ctx)
	if err := e.ws.ValidateAll(); err != nil {
		rep.Warnings = append(rep.Warnings, err.Error())
	}
	return rep, nil
}

// Close gracefully stops all live chat sessions, active run workers, and macOS caffeinate child processes.
func (e *Engine) Close() error {
	e.BeginDrain(true)
	e.chatsMu.Lock()
	e.shutdown() // Also prevents new wakeupWG.Add calls under chatsMu.
	chatList := make([]*chatRuntime, 0, len(e.chats))
	for _, c := range e.chats {
		chatList = append(chatList, c)
	}
	e.chatsMu.Unlock()

	for _, c := range chatList {
		c.closeSession()
		// Wait for any in-flight SendChatMessage HTTP goroutine on this chat to finish writing.
		c.turnMu.Lock()
		c.turnMu.Unlock()
	}
	e.wakeupWG.Wait()
	for _, c := range chatList {
		c.closeSession()
		c.revokeChatToken(e)
		c.configMu.Lock()
		if c.skillsRoot != "" {
			e.unlockStagedSkills(c.skillsRoot)
		}
		c.configMu.Unlock()
	}

	// StartRun, ResumeRun and SendUserMessage can publish a new scheduler
	// until they return. BeginDrain has already closed admission to this group.
	e.drain.changes.Wait()
	e.runsMu.Lock()
	activeRuns := make([]*runRuntime, 0, len(e.runs))
	for _, rt := range e.runs {
		activeRuns = append(activeRuns, rt)
	}
	e.runsMu.Unlock()

	for _, rt := range activeRuns {
		rt.mu.Lock()
		st := rt.status
		cancel := rt.cancelLoop
		rt.mu.Unlock()
		if st == store.RunStatusWaitingUser || st == store.RunStatusPausedQuota {
			e.mcpSrv.UnregisterRun(rt.runID)
			if cancel != nil {
				cancel()
			}
		} else {
			_ = e.StopRun(context.Background(), rt.runID)
		}
	}
	for _, rt := range activeRuns {
		<-rt.doneCh
	}

	e.caff.closeAll()
	if e.store != nil {
		return e.store.Close()
	}
	return nil
}

// --- mcp.Coordinator Implementation ---

func (e *Engine) getActiveRun(runID string) (*runRuntime, error) {
	e.runsMu.Lock()
	rt, ok := e.runs[runID]
	e.runsMu.Unlock()
	if !ok {
		return nil, fmt.Errorf("run %q is not currently active", runID)
	}
	return rt, nil
}

func (e *Engine) ListTeamMembers(_ context.Context, agent mcp.AgentContext) ([]mcp.MemberStatusView, []string, []store.ArtifactMeta, error) {
	rt, err := e.getActiveRun(agent.RunID)
	if err != nil {
		return nil, nil, nil, err
	}
	return rt.listMembersView(agent.AgentID)
}

func (e *Engine) SendTeamMessage(_ context.Context, agent mcp.AgentContext, to, summary string, artifactRefs []string) error {
	rt, err := e.getActiveRun(agent.RunID)
	if err != nil {
		return err
	}
	return rt.handlePeerSend(agent.AgentID, to, summary, artifactRefs)
}

func (e *Engine) WriteBoardArtifact(_ context.Context, agent mcp.AgentContext, name, summary, content, mode string, expectedRevision *int) (store.ArtifactMeta, error) {
	board, err := e.store.Artifacts(agent.RunID)
	if err != nil {
		return store.ArtifactMeta{}, err
	}
	meta, err := board.WriteArtifactBy(agent.AgentID, name, summary, content, mode, expectedRevision)
	if err != nil {
		return store.ArtifactMeta{}, err
	}
	_, _ = e.store.AppendRunEvent(agent.RunID, "artifact_updated", agent.AgentID, meta)

	if rt, rErr := e.getActiveRun(agent.RunID); rErr == nil {
		rt.noteArtifactWritten(agent.AgentID, meta.Name)
	}
	return meta, nil
}

func (e *Engine) ReadBoardArtifact(_ context.Context, agent mcp.AgentContext, name string) (store.Artifact, error) {
	return e.store.ReadArtifact(agent.RunID, name)
}

func (e *Engine) CreateTeamWorktree(ctx context.Context, agent mcp.AgentContext, name, baseRef string) (string, string, error) {
	rt, err := e.getActiveRun(agent.RunID)
	if err != nil {
		return "", "", err
	}
	wtPath, branch, err := CreateManagedWorktree(ctx, rt.baseCwd, e.store.RunDir(agent.RunID), agent.RunID, name, baseRef)
	if err != nil {
		return "", "", err
	}
	_, _ = e.store.AppendRunEvent(agent.RunID, "worktree_created", agent.AgentID, map[string]string{
		"name":          name,
		"worktree_path": wtPath,
		"branch":        branch,
	})
	rt.recordDynamicWorktree(wtPath)
	return wtPath, branch, nil
}

func (e *Engine) AskUserQuestion(ctx context.Context, agent mcp.AgentContext, question string) (string, error) {
	rt, err := e.getActiveRun(agent.RunID)
	if err != nil {
		return "", err
	}
	return rt.handleAskUser(ctx, agent.AgentID, question)
}

func (e *Engine) CompleteTeamRun(_ context.Context, agent mcp.AgentContext, status, summary string, recommendedArtifacts []string) error {
	rt, err := e.getActiveRun(agent.RunID)
	if err != nil {
		return err
	}
	return rt.handleCompleteRun(agent.AgentID, status, summary, recommendedArtifacts)
}

func (e *Engine) UpsertMetaEntity(_ context.Context, agent mcp.AgentContext, kind, id, content string) (string, error) {
	path, err := e.ws.UpsertEntity(kind, id, content)
	if err != nil {
		return "", err
	}
	payload := map[string]string{"kind": kind, "id": id, "path": path}
	if agent.IsTeamRun && agent.RunID != "" {
		_, _ = e.store.AppendRunEvent(agent.RunID, "meta_entity_upserted", agent.AgentID, payload)
	} else if agent.ChatID != "" {
		_, _ = e.store.AppendChatEvent(agent.ChatID, "meta_entity_upserted", "assistant", payload)
	}
	return path, nil
}

func (e *Engine) ValidateMetaConfigs(_ context.Context, _ mcp.AgentContext) ([]config.ValidationIssue, error) {
	issues := e.ws.ValidateReport()
	if len(issues) > 0 {
		var verr *config.ValidationError
		err := e.ws.ValidateAll()
		if errors.As(err, &verr) {
			return verr.Issues, nil
		}
		return issues, nil
	}
	return []config.ValidationIssue{}, nil
}

func hasHarnessMetaSkill(skills []string) bool {
	for _, s := range skills {
		if strings.TrimSpace(s) == "harness-meta" {
			return true
		}
	}
	return false
}
