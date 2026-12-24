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
	"harness/internal/store"
)

var (
	ErrInvalidCLIBackend     = errors.New("unsupported CLI backend (allowed: agy, codex)")
	ErrCLIUpdateInProgress   = errors.New("CLI update is already in progress for this backend")
	ErrCLIUpdateNotSupported = errors.New("backend adapter does not support CLI updates")
)

// CLIUpdateBusyError indicates that active turns prevent safe in-place CLI update.
type CLIUpdateBusyError struct {
	Backend     string
	ActiveTurns int
	Actors      []string
}

func (e *CLIUpdateBusyError) Error() string {
	return fmt.Sprintf("cannot update %s CLI while %d active turn(s) are running (%s)", e.Backend, e.ActiveTurns, strings.Join(e.Actors, ", "))
}

// CLIUpdateBlockedError indicates that the CLI binary is missing or managed by an external package manager.
type CLIUpdateBlockedError struct {
	Info adapter.CLIInstallInfo
}

func (e *CLIUpdateBlockedError) Error() string {
	if !e.Info.Installed {
		return fmt.Sprintf("%s CLI is not installed", e.Info.Backend)
	}
	if e.Info.UpgradeHint != "" {
		return fmt.Sprintf("%s CLI is managed by %s (%s); upgrade with: %s", e.Info.Backend, e.Info.ManagedBy, e.Info.Origin, e.Info.UpgradeHint)
	}
	return fmt.Sprintf("%s CLI cannot be auto-updated (origin: %s)", e.Info.Backend, e.Info.Origin)
}

// CLIProviderStatus combines installation provenance with live engine concurrency state.
type CLIProviderStatus struct {
	adapter.CLIInstallInfo
	ActiveTurns int      `json:"active_turns"`
	Actors      []string `json:"actors,omitempty"`
	Updating    bool     `json:"updating"`
}

// CLIUpdateResult summarizes the post-update state after a successful `<cli> update`.
type CLIUpdateResult struct {
	Backend            string                 `json:"backend"`
	Info               adapter.CLIInstallInfo `json:"info"`
	Doctor             adapter.BackendHealth  `json:"doctor"`
	Models             []adapter.ModelInfo    `json:"models"`
	HibernatedSessions int                    `json:"hibernated_sessions"`
}

type backendGate struct {
	activeTurns int
	updating    bool
	doneCh      chan struct{}
}

type cliUpdateCoordinator struct {
	mu    sync.Mutex
	gates map[string]*backendGate
}

func (c *cliUpdateCoordinator) gateLocked(backend string) *backendGate {
	if c.gates == nil {
		c.gates = make(map[string]*backendGate)
	}
	g, ok := c.gates[backend]
	if !ok {
		g = &backendGate{}
		c.gates[backend] = g
	}
	return g
}

// tryBeginUpdate atomically transitions backend to updating=true only when no update
// is running and zero backend turns are active.
func (c *cliUpdateCoordinator) tryBeginUpdate(backend string) (started bool, alreadyUpdating bool, activeTurns int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.gateLocked(backend)
	if g.updating {
		return false, true, g.activeTurns
	}
	if g.activeTurns > 0 {
		return false, false, g.activeTurns
	}
	g.updating = true
	g.doneCh = make(chan struct{})
	return true, false, 0
}

func (c *cliUpdateCoordinator) finishUpdate(backend string) {
	c.mu.Lock()
	g := c.gates[backend]
	var done chan struct{}
	if g != nil && g.updating {
		g.updating = false
		done = g.doneCh
		g.doneCh = nil
	}
	c.mu.Unlock()
	if done != nil {
		close(done)
	}
}

func (c *cliUpdateCoordinator) isUpdating(backend string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.gates[backend]
	return g != nil && g.updating
}

func (c *cliUpdateCoordinator) waitUpdate(ctx context.Context, backend string) error {
	for {
		c.mu.Lock()
		g := c.gates[backend]
		if g == nil || !g.updating {
			c.mu.Unlock()
			return nil
		}
		waitCh := g.doneCh
		c.mu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *cliUpdateCoordinator) tryAcquireTurn(backend string) (func(), bool) {
	c.mu.Lock()
	g := c.gateLocked(backend)
	if g.updating {
		c.mu.Unlock()
		return nil, false
	}
	g.activeTurns++
	c.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if g.activeTurns > 0 {
				g.activeTurns--
			}
			c.mu.Unlock()
		})
	}, true
}

func (c *cliUpdateCoordinator) acquireTurn(ctx context.Context, backend string) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		g := c.gateLocked(backend)
		if !g.updating {
			g.activeTurns++
			c.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					c.mu.Lock()
					if g.activeTurns > 0 {
						g.activeTurns--
					}
					c.mu.Unlock()
				})
			}, nil
		}
		waitCh := g.doneCh
		c.mu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// SupportedCLIBackends returns the canonical ordered list of updatable provider CLIs.
func SupportedCLIBackends() []string {
	return []string{"agy", "codex"}
}

func normalizeCLIBackend(raw string) (string, bool) {
	bk := strings.ToLower(strings.TrimSpace(raw))
	switch bk {
	case "agy", "codex":
		return bk, true
	default:
		return "", false
	}
}

// IsCLIUpdating reports whether an in-place CLI update is currently running for backend.
func (e *Engine) IsCLIUpdating(backend string) bool {
	bk, ok := normalizeCLIBackend(backend)
	if !ok {
		return false
	}
	return e.cliUpdate.isUpdating(bk)
}

// WaitCLIUpdate blocks until any in-flight CLI update for backend finishes or ctx is canceled.
// Returns nil immediately when no CLI update is running for backend.
func (e *Engine) WaitCLIUpdate(ctx context.Context, backend string) error {
	bk, ok := normalizeCLIBackend(backend)
	if !ok {
		return nil
	}
	return e.cliUpdate.waitUpdate(ctx, bk)
}

func (e *Engine) acquireBackendTurn(ctx context.Context, backend string) (func(), error) {
	bk, ok := normalizeCLIBackend(backend)
	if !ok {
		return func() {}, nil
	}
	return e.cliUpdate.acquireTurn(ctx, bk)
}

func (e *Engine) tryAcquireBackendTurn(backend string) (func(), bool) {
	bk, ok := normalizeCLIBackend(backend)
	if !ok {
		return func() {}, true
	}
	return e.cliUpdate.tryAcquireTurn(bk)
}

func (e *Engine) wakeAllRuns() {
	e.runsMu.Lock()
	runs := make([]*runRuntime, 0, len(e.runs))
	for _, rt := range e.runs {
		runs = append(runs, rt)
	}
	e.runsMu.Unlock()
	for _, rt := range runs {
		rt.wake()
	}
}

// ActiveTurnsForBackend counts currently executing Single Chat and Team Run turns
// using the given backend ("agy" or "codex") and returns their human-readable actor labels.
func (e *Engine) ActiveTurnsForBackend(backend string) (int, []string) {
	bk := strings.ToLower(strings.TrimSpace(backend))
	if bk == "" {
		return 0, nil
	}

	var actors []string

	// 1. Inspect active Single Chat turns.
	type chatSnap struct {
		id string
		rt *chatRuntime
	}
	e.chatsMu.Lock()
	chatSnaps := make([]chatSnap, 0, len(e.chats))
	for id, rt := range e.chats {
		chatSnaps = append(chatSnaps, chatSnap{id: id, rt: rt})
	}
	e.chatsMu.Unlock()

	for _, cs := range chatSnaps {
		cs.rt.mu.Lock()
		active := cs.rt.cancelTurn != nil
		liveBk := cs.rt.turnBackend
		cs.rt.mu.Unlock()
		if !active || liveBk == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(liveBk), bk) {
			actors = append(actors, "chat:"+cs.id)
		}
	}

	// 2. Inspect active Team Run agent turns.
	type runSnap struct {
		id string
		rt *runRuntime
	}
	e.runsMu.Lock()
	runSnaps := make([]runSnap, 0, len(e.runs))
	for id, rt := range e.runs {
		runSnaps = append(runSnaps, runSnap{id: id, rt: rt})
	}
	e.runsMu.Unlock()

	for _, rs := range runSnaps {
		rs.rt.mu.Lock()
		for _, ag := range rs.rt.agents {
			if !ag.inTurn {
				continue
			}
			matches := strings.EqualFold(strings.TrimSpace(ag.lastBackend), bk) ||
				(ag.resolved != nil && strings.EqualFold(strings.TrimSpace(ag.resolved.Backend), bk))
			if matches {
				actors = append(actors, fmt.Sprintf("run:%s/@%s", rs.id, ag.id))
			}
		}
		rs.rt.mu.Unlock()
	}

	sort.Strings(actors)
	return len(actors), actors
}

// HibernateIdleSessionsForBackend closes idle (non-active-turn) CLI sessions for backend
// across all chats and team runs so subsequent turns pick up an upgraded binary and new models.
// Active turns are NEVER interrupted or closed.
func (e *Engine) HibernateIdleSessionsForBackend(backend string) int {
	bk := strings.ToLower(strings.TrimSpace(backend))
	if bk == "" {
		return 0
	}
	closed := 0

	// 1. Hibernate idle Single Chat sessions for backend.
	e.chatsMu.Lock()
	chatList := make([]*chatRuntime, 0, len(e.chats))
	for _, rt := range e.chats {
		chatList = append(chatList, rt)
	}
	e.chatsMu.Unlock()

	for _, rt := range chatList {
		rt.mu.Lock()
		var sess adapter.AgentSession
		if rt.turnBackend == "" && rt.session != nil && strings.EqualFold(strings.TrimSpace(rt.backend), bk) {
			sess = rt.session
			rt.session = nil
			rt.backend = ""
		}
		rt.mu.Unlock()
		if sess != nil {
			_ = sess.Close()
			closed++
		}
	}

	// 2. Hibernate idle Team Run agent sessions for backend.
	e.runsMu.Lock()
	runList := make([]*runRuntime, 0, len(e.runs))
	for _, rt := range e.runs {
		runList = append(runList, rt)
	}
	e.runsMu.Unlock()

	type victim struct {
		ag   *agentRuntime
		sess adapter.AgentSession
		id   string
		sid  string
	}
	for _, rt := range runList {
		var victims []victim
		rt.mu.Lock()
		for _, ag := range rt.agents {
			if ag.inTurn || ag.session == nil {
				continue
			}
			matches := strings.EqualFold(strings.TrimSpace(ag.lastBackend), bk) ||
				(ag.resolved != nil && strings.EqualFold(strings.TrimSpace(ag.resolved.Backend), bk))
			if !matches {
				continue
			}
			sess := ag.detachSessionLocked()
			if !rt.status.IsTerminal() && ag.status != store.AgentStatusWaitingUser {
				ag.status = store.AgentStatusHibernated
			}
			victims = append(victims, victim{
				ag:   ag,
				sess: sess,
				id:   ag.id,
				sid:  ag.providerSessionID,
			})
		}
		rt.mu.Unlock()

		for _, v := range victims {
			_ = v.sess.Close()
			rt.syncAgentToStore(v.ag)
			_, _ = rt.engine.store.AppendRunEvent(rt.runID, "agent_hibernated", v.id, map[string]string{
				"provider_session_id": v.sid,
				"reason":              "cli_update",
			})
			closed++
		}
	}

	return closed
}

// InspectCLIs inspects installation provenance, version, and live concurrency status
// for all supported provider CLIs ("agy", "codex").
func (e *Engine) InspectCLIs(ctx context.Context) []CLIProviderStatus {
	backends := SupportedCLIBackends()
	out := make([]CLIProviderStatus, 0, len(backends))
	for _, bk := range backends {
		st := CLIProviderStatus{
			CLIInstallInfo: adapter.CLIInstallInfo{
				Backend: bk,
				Origin:  adapter.CLIOriginUnknown,
			},
			Updating: e.cliUpdate.isUpdating(bk),
		}
		if ad, ok := e.GetAdapter(bk); ok {
			if up, ok := ad.(adapter.CLIUpdater); ok {
				if info, err := up.InspectCLI(ctx); err == nil {
					st.CLIInstallInfo = info
				}
			}
		}
		count, actors := e.ActiveTurnsForBackend(bk)
		st.ActiveTurns = count
		st.Actors = actors
		out = append(out, st)
	}
	return out
}

// CLIUpdateHandle holds an exclusive per-backend update lock and a drain ticket
// acquired after passing install-origin and zero-active-turns guards. Callers MUST invoke Release().
type CLIUpdateHandle struct {
	engine      *Engine
	backend     string
	ad          adapter.BackendAdapter
	updater     adapter.CLIUpdater
	hibernated  int
	admitCtx    context.Context
	finishDrain func()
	release     sync.Once
}

// Release frees the per-backend update lock, wakes waiting runs, and releases the drain ticket.
// Safe to call multiple times.
func (h *CLIUpdateHandle) Release() {
	if h == nil {
		return
	}
	h.release.Do(func() {
		h.engine.cliUpdate.finishUpdate(h.backend)
		h.engine.wakeAllRuns()
		if h.finishDrain != nil {
			h.finishDrain()
		}
	})
}

// HibernatedSessions returns the number of idle sessions hibernated before updating.
func (h *CLIUpdateHandle) HibernatedSessions() int {
	if h == nil {
		return 0
	}
	return h.hibernated
}

// BeginCLIUpdate validates preconditions, acquires a drain ticket and the exclusive
// per-backend update gate (atomically verifying 0 active turns on backend), and
// hibernates idle sessions for backend.
func (e *Engine) BeginCLIUpdate(ctx context.Context, backend string) (*CLIUpdateHandle, error) {
	bk, ok := normalizeCLIBackend(backend)
	if !ok {
		return nil, ErrInvalidCLIBackend
	}
	ad, ok := e.GetAdapter(bk)
	if !ok {
		return nil, ErrInvalidCLIBackend
	}
	up, ok := ad.(adapter.CLIUpdater)
	if !ok {
		return nil, ErrCLIUpdateNotSupported
	}

	admitCtx, finishDrain, err := e.admit(e.lifetime, "cli_update:"+bk)
	if err != nil {
		return nil, err
	}

	okHold := false
	gateAcquired := false
	defer func() {
		if !okHold {
			if gateAcquired {
				e.cliUpdate.finishUpdate(bk)
				e.wakeAllRuns()
			}
			finishDrain()
		}
	}()

	if e.cliUpdate.isUpdating(bk) {
		return nil, ErrCLIUpdateInProgress
	}

	info, err := up.InspectCLI(ctx)
	if err != nil {
		return nil, err
	}
	if !info.Installed || !info.CanAutoUpdate {
		return nil, &CLIUpdateBlockedError{Info: info}
	}

	started, alreadyUpdating, gateActive := e.cliUpdate.tryBeginUpdate(bk)
	if alreadyUpdating {
		return nil, ErrCLIUpdateInProgress
	}
	if !started {
		count, actors := e.ActiveTurnsForBackend(bk)
		if count < gateActive {
			count = gateActive
		}
		return nil, &CLIUpdateBusyError{
			Backend:     bk,
			ActiveTurns: count,
			Actors:      actors,
		}
	}
	gateAcquired = true

	// Secondary check covers synthetic or legacy active turns not registered through the gate.
	if count, actors := e.ActiveTurnsForBackend(bk); count > 0 {
		return nil, &CLIUpdateBusyError{
			Backend:     bk,
			ActiveTurns: count,
			Actors:      actors,
		}
	}

	hibernated := e.HibernateIdleSessionsForBackend(bk)

	okHold = true
	return &CLIUpdateHandle{
		engine:      e,
		backend:     bk,
		ad:          ad,
		updater:     up,
		hibernated:  hibernated,
		admitCtx:    admitCtx,
		finishDrain: finishDrain,
	}, nil
}

// Run executes the CLI updater command, invalidates adapter model caches, and refreshes
// Doctor() + ListModels() on success.
func (h *CLIUpdateHandle) Run(ctx context.Context, onLine func(line string)) (CLIUpdateResult, error) {
	if h == nil {
		return CLIUpdateResult{}, fmt.Errorf("nil CLIUpdateHandle")
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	if h.admitCtx != nil {
		stop := context.AfterFunc(h.admitCtx, cancelRun)
		defer stop()
	}

	if h.hibernated > 0 && onLine != nil {
		onLine(fmt.Sprintf("Гибернировано спящих сессий %s: %d", h.backend, h.hibernated))
	}

	if err := h.updater.UpdateCLI(runCtx, onLine); err != nil {
		return CLIUpdateResult{}, err
	}

	if inv, ok := h.ad.(adapter.ModelCacheInvalidator); ok {
		inv.InvalidateModelCache()
	}

	postCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	info, _ := h.updater.InspectCLI(postCtx)
	doc, docErr := h.ad.Doctor(postCtx)
	if docErr != nil {
		doc = adapter.BackendHealth{
			Backend: h.backend,
			Ready:   false,
			Message: docErr.Error(),
		}
	}
	models, _ := h.ad.ListModels(postCtx)
	if models == nil {
		models = []adapter.ModelInfo{}
	}

	return CLIUpdateResult{
		Backend:            h.backend,
		Info:               info,
		Doctor:             doc,
		Models:             models,
		HibernatedSessions: h.hibernated,
	}, nil
}

// UpdateBackendCLI is a convenience wrapper around BeginCLIUpdate + Run + Release.
func (e *Engine) UpdateBackendCLI(ctx context.Context, backend string, onLine func(line string)) (CLIUpdateResult, error) {
	h, err := e.BeginCLIUpdate(ctx, backend)
	if err != nil {
		return CLIUpdateResult{}, err
	}
	defer h.Release()
	return h.Run(ctx, onLine)
}
