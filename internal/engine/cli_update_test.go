package engine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/store"
)

type fakeCLIUpdaterAdapter struct {
	name            string
	info            adapter.CLIInstallInfo
	updateStarted   chan struct{}
	updateRelease   chan struct{}
	updateErr       error
	updateCalls     atomic.Int32
	cacheInvalidCnt atomic.Int32
	models          []adapter.ModelInfo

	mu              sync.Mutex
	turnStarted     chan struct{}
	turnRelease     chan struct{}
	closedCount     atomic.Int32
	inUpdate        atomic.Int32
	inBackend       atomic.Int32
	overlapDetected atomic.Bool
	sessionStarts   atomic.Int32
	turnRuns        atomic.Int32
}

func (f *fakeCLIUpdaterAdapter) Name() string { return f.name }

func (f *fakeCLIUpdaterAdapter) Doctor(_ context.Context) (adapter.BackendHealth, error) {
	return adapter.BackendHealth{Backend: f.name, Ready: true, Version: f.info.CurrentVersion, Authenticated: true}, nil
}

func (f *fakeCLIUpdaterAdapter) ListModels(_ context.Context) ([]adapter.ModelInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]adapter.ModelInfo, len(f.models))
	copy(out, f.models)
	return out, nil
}

func (f *fakeCLIUpdaterAdapter) QueryQuota(_ context.Context) (*adapter.QuotaSnapshot, error) {
	return nil, nil
}

func (f *fakeCLIUpdaterAdapter) StartSession(_ context.Context, _ adapter.SessionConfig) (adapter.AgentSession, error) {
	f.sessionStarts.Add(1)
	f.inBackend.Add(1)
	if f.inUpdate.Load() > 0 {
		f.overlapDetected.Store(true)
	}
	f.inBackend.Add(-1)
	return &fakeCLISession{parent: f, sid: f.name + "-sess-1"}, nil
}

func (f *fakeCLIUpdaterAdapter) InspectCLI(_ context.Context) (adapter.CLIInstallInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info, nil
}

func (f *fakeCLIUpdaterAdapter) UpdateCLI(ctx context.Context, onLine func(line string)) error {
	f.inUpdate.Add(1)
	defer f.inUpdate.Add(-1)
	if f.inBackend.Load() > 0 {
		f.overlapDetected.Store(true)
	}
	f.updateCalls.Add(1)
	if onLine != nil {
		onLine("starting " + f.name + " update")
	}
	if f.updateStarted != nil {
		select {
		case f.updateStarted <- struct{}{}:
		default:
		}
	}
	if f.updateRelease != nil {
		select {
		case <-f.updateRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if f.inBackend.Load() > 0 {
		f.overlapDetected.Store(true)
	}
	if f.updateErr != nil {
		return f.updateErr
	}
	f.mu.Lock()
	f.info.CurrentVersion = f.name + " 2.0.0"
	f.models = []adapter.ModelInfo{{ID: f.name + "-v2", DisplayName: "Model V2", Backend: f.name}}
	f.mu.Unlock()
	if onLine != nil {
		onLine("updated to " + f.name + " 2.0.0")
	}
	return nil
}

func (f *fakeCLIUpdaterAdapter) InvalidateModelCache() {
	f.cacheInvalidCnt.Add(1)
}

type fakeCLISession struct {
	parent *fakeCLIUpdaterAdapter
	sid    string
	closed atomic.Bool
}

func (s *fakeCLISession) ProviderSessionID() string { return s.sid }
func (s *fakeCLISession) PromptTurn(ctx context.Context, _ string, _ adapter.StreamHandler) (adapter.TurnResult, error) {
	s.parent.turnRuns.Add(1)
	s.parent.inBackend.Add(1)
	defer s.parent.inBackend.Add(-1)
	if s.parent.inUpdate.Load() > 0 {
		s.parent.overlapDetected.Store(true)
	}
	s.parent.mu.Lock()
	started := s.parent.turnStarted
	release := s.parent.turnRelease
	s.parent.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return adapter.TurnResult{ProviderSessionID: s.sid}, ctx.Err()
		}
	}
	if s.parent.inUpdate.Load() > 0 {
		s.parent.overlapDetected.Store(true)
	}
	return adapter.TurnResult{ProviderSessionID: s.sid, Text: "ok", StopReason: "end_turn"}, nil
}
func (s *fakeCLISession) SetModel(_ context.Context, _, _ string) error   { return nil }
func (s *fakeCLISession) SetAutonomy(_ context.Context, _ adapter.AutonomyMode) error { return nil }
func (s *fakeCLISession) ResolvePermission(_ context.Context, _ string, _ bool) error { return nil }
func (s *fakeCLISession) CancelTurn(_ context.Context) error              { return nil }
func (s *fakeCLISession) Close() error {
	if s.closed.CompareAndSwap(false, true) {
		s.parent.closedCount.Add(1)
	}
	return nil
}

func newCLIUpdateTestEngine(t *testing.T, adapters ...adapter.BackendAdapter) *Engine {
	t.Helper()
	home := t.TempDir()
	if _, err := config.EnsureHome(home); err != nil {
		t.Fatalf("EnsureHome: %v", err)
	}
	ws, err := config.Load(home)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.New(home)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	eng, err := New(Options{
		Workspace:      ws,
		Store:          st,
		Adapters:       adapters,
		CoalesceWindow: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func TestCLIUpdateBlocksActiveTurnHibernatesIdleAndRefreshesCatalog(t *testing.T) {
	agyAd := &fakeCLIUpdaterAdapter{
		name: "agy",
		info: adapter.CLIInstallInfo{
			Backend:        "agy",
			Installed:      true,
			BinaryPath:     "/srv/u/.local/bin/agy",
			ResolvedPath:   "/srv/u/.local/bin/agy",
			CurrentVersion: "agy 1.0.0",
			Origin:         adapter.CLIOriginStandalone,
			ManagedBy:      "standalone",
			CanAutoUpdate:  true,
			UpgradeHint:    "agy update",
		},
		models: []adapter.ModelInfo{{ID: "agy-v1", DisplayName: "Model V1", Backend: "agy"}},
	}
	codexAd := &fakeCLIUpdaterAdapter{
		name: "codex",
		info: adapter.CLIInstallInfo{
			Backend:        "codex",
			Installed:      true,
			BinaryPath:     "/opt/homebrew/bin/codex",
			ResolvedPath:   "/opt/homebrew/Cellar/codex/0.179.0/bin/codex",
			CurrentVersion: "codex 0.179.0",
			Origin:         adapter.CLIOriginHomebrew,
			ManagedBy:      "Homebrew",
			CanAutoUpdate:  false,
			UpgradeHint:    "brew upgrade codex",
		},
	}

	eng := newCLIUpdateTestEngine(t, agyAd, codexAd)

	// 1. Create an idle agy chat and complete one turn so its session stays live & idle.
	idleChat, err := eng.CreateChat(context.Background(), CreateChatParams{
		Title:   "Idle Chat",
		Cwd:     t.TempDir(),
		Backend: "agy",
		Model:   "agy-v1",
	})
	if err != nil {
		t.Fatalf("CreateChat idle: %v", err)
	}
	if _, err := eng.SendChatMessage(context.Background(), idleChat.ID, "hello"); err != nil {
		t.Fatalf("SendChatMessage idle: %v", err)
	}

	// 2. Start a second agy chat that blocks inside PromptTurn.
	activeChat, err := eng.CreateChat(context.Background(), CreateChatParams{
		Title:   "Active Chat",
		Cwd:     t.TempDir(),
		Backend: "agy",
		Model:   "agy-v1",
	})
	if err != nil {
		t.Fatalf("CreateChat active: %v", err)
	}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	agyAd.mu.Lock()
	agyAd.turnStarted = started
	agyAd.turnRelease = release
	agyAd.mu.Unlock()

	turnDone := make(chan error, 1)
	go func() {
		_, err := eng.SendChatMessage(context.Background(), activeChat.ID, "working")
		turnDone <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for active chat turn to start")
	}

	// 3. ActiveTurnsForBackend must detect the running turn and block BeginCLIUpdate!
	cnt, actors := eng.ActiveTurnsForBackend("agy")
	if cnt != 1 || len(actors) != 1 || actors[0] != "chat:"+activeChat.ID {
		t.Fatalf("ActiveTurnsForBackend(agy) = (%d, %v), want 1 active chat", cnt, actors)
	}
	if _, err := eng.BeginCLIUpdate(context.Background(), "agy"); err == nil {
		t.Fatal("expected CLIUpdateBusyError while turn is active")
	} else {
		var busy *CLIUpdateBusyError
		if !errors.As(err, &busy) || busy.ActiveTurns != 1 {
			t.Fatalf("expected *CLIUpdateBusyError with ActiveTurns=1, got %T %v", err, err)
		}
	}

	// 4. Hibernating idle sessions MUST close ONLY the idle chat session and NEVER touch the active turn!
	closed := eng.HibernateIdleSessionsForBackend("agy")
	if closed != 1 {
		t.Fatalf("HibernateIdleSessionsForBackend(agy) = %d, want 1", closed)
	}
	if agyAd.closedCount.Load() != 1 {
		t.Fatalf("expected exactly 1 closed session, got %d", agyAd.closedCount.Load())
	}

	// 5. Package-managed codex must be rejected with CLIUpdateBlockedError.
	if _, err := eng.BeginCLIUpdate(context.Background(), "codex"); err == nil {
		t.Fatal("expected CLIUpdateBlockedError for Homebrew codex")
	} else {
		var blocked *CLIUpdateBlockedError
		if !errors.As(err, &blocked) || blocked.Info.UpgradeHint != "brew upgrade codex" {
			t.Fatalf("unexpected blocked error: %T %v", err, err)
		}
	}

	// 6. Release active turn; now update succeeds, hibernates activeChat's now-idle session, invalidates cache, refreshes models.
	close(release)
	if err := <-turnDone; err != nil {
		t.Fatalf("active chat turn failed: %v", err)
	}
	agyAd.mu.Lock()
	agyAd.turnStarted = nil
	agyAd.turnRelease = nil
	agyAd.mu.Unlock()

	var lines []string
	res, err := eng.UpdateBackendCLI(context.Background(), "agy", func(line string) {
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatalf("UpdateBackendCLI(agy) failed: %v", err)
	}
	if res.HibernatedSessions != 1 {
		t.Fatalf("expected 1 hibernated idle session, got %d", res.HibernatedSessions)
	}
	if agyAd.cacheInvalidCnt.Load() != 1 {
		t.Fatalf("expected InvalidateModelCache called once, got %d", agyAd.cacheInvalidCnt.Load())
	}
	if res.Info.CurrentVersion != "agy 2.0.0" || len(res.Models) != 1 || res.Models[0].ID != "agy-v2" {
		t.Fatalf("unexpected update result: %+v", res)
	}
	if len(lines) < 2 {
		t.Fatalf("expected streamed log lines, got %#v", lines)
	}
}

func TestCLIUpdateConcurrentLockRaceFree(t *testing.T) {
	agyAd := &fakeCLIUpdaterAdapter{
		name: "agy",
		info: adapter.CLIInstallInfo{
			Backend:        "agy",
			Installed:      true,
			BinaryPath:     "/srv/u/.local/bin/agy",
			ResolvedPath:   "/srv/u/.local/bin/agy",
			CurrentVersion: "agy 1.0.0",
			Origin:         adapter.CLIOriginStandalone,
			CanAutoUpdate:  true,
		},
		updateStarted: make(chan struct{}, 2),
		updateRelease: make(chan struct{}),
	}
	eng := newCLIUpdateTestEngine(t, agyAd)

	var wg sync.WaitGroup
	var okCount, conflictCount atomic.Int32
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, err := eng.BeginCLIUpdate(context.Background(), "agy")
			if err != nil {
				if errors.Is(err, ErrCLIUpdateInProgress) {
					conflictCount.Add(1)
				}
				return
			}
			okCount.Add(1)
			defer h.Release()
			_, _ = h.Run(context.Background(), nil)
		}()
	}

	select {
	case <-agyAd.updateStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for winner to start update")
	}
	// Let contending goroutines observe the lock.
	time.Sleep(30 * time.Millisecond)
	close(agyAd.updateRelease)
	wg.Wait()

	if okCount.Load() != 1 || conflictCount.Load() != 3 {
		t.Fatalf("expected 1 winner and 3 conflicts, got ok=%d conflict=%d", okCount.Load(), conflictCount.Load())
	}
}

func TestCLIUpdateTeamRunActiveTurnAndIdleHibernation(t *testing.T) {
	agyAd := &fakeCLIUpdaterAdapter{
		name: "agy",
		info: adapter.CLIInstallInfo{
			Backend:        "agy",
			Installed:      true,
			BinaryPath:     "/srv/u/.local/bin/agy",
			ResolvedPath:   "/srv/u/.local/bin/agy",
			CurrentVersion: "agy 1.0.0",
			Origin:         adapter.CLIOriginStandalone,
			CanAutoUpdate:  true,
		},
	}
	eng := newCLIUpdateTestEngine(t, agyAd)

	runRec, err := eng.store.CreateRun(store.RunRecord{
		TeamID:       "pair",
		TeamName:     "Pair",
		Goal:         "test",
		EntryAgentID: "lead",
		Cwd:          t.TempDir(),
		Status:       store.RunStatusRunning,
		Agents: map[string]store.AgentStateSnapshot{
			"lead":    {AgentID: "lead", Backend: "agy", Status: store.AgentStatusIdle},
			"worker":  {AgentID: "worker", Backend: "agy", Status: store.AgentStatusThinking},
			"waiting": {AgentID: "waiting", Backend: "agy", Status: store.AgentStatusWaitingUser},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	idleSess := &fakeCLISession{parent: agyAd, sid: "lead-sid"}
	busySess := &fakeCLISession{parent: agyAd, sid: "worker-sid"}
	waitingSess := &fakeCLISession{parent: agyAd, sid: "waiting-sid"}
	rt := &runRuntime{
		engine: eng,
		runID:  runRec.ID,
		status: store.RunStatusRunning,
		agents: map[string]*agentRuntime{
			"lead": {
				id:                "lead",
				resolved:          &config.ResolvedMember{Backend: "agy"},
				lastBackend:       "agy",
				providerSessionID: "lead-sid",
				session:           idleSess,
				inTurn:            false,
				status:            store.AgentStatusIdle,
			},
			"worker": {
				id:                "worker",
				resolved:          &config.ResolvedMember{Backend: "agy"},
				lastBackend:       "agy",
				providerSessionID: "worker-sid",
				session:           busySess,
				inTurn:            true,
				status:            store.AgentStatusThinking,
			},
			"waiting": {
				id:                "waiting",
				resolved:          &config.ResolvedMember{Backend: "agy"},
				lastBackend:       "agy",
				providerSessionID: "waiting-sid",
				session:           waitingSess,
				inTurn:            false,
				status:            store.AgentStatusWaitingUser,
			},
		},
	}

	eng.runsMu.Lock()
	eng.runs[runRec.ID] = rt
	eng.runsMu.Unlock()
	t.Cleanup(func() {
		eng.runsMu.Lock()
		delete(eng.runs, runRec.ID)
		eng.runsMu.Unlock()
	})

	// Active worker turn blocks CLI update.
	cnt, actors := eng.ActiveTurnsForBackend("agy")
	if cnt != 1 || len(actors) != 1 || actors[0] != "run:"+runRec.ID+"/@worker" {
		t.Fatalf("ActiveTurnsForBackend(agy) = (%d, %v), want 1 team worker", cnt, actors)
	}

	// Hibernating idle sessions closes lead (idle) + waiting (waiting_user), preserving worker (inTurn)
	// AND preserving waiting's AgentStatusWaitingUser status!
	closed := eng.HibernateIdleSessionsForBackend("agy")
	if closed != 2 {
		t.Fatalf("HibernateIdleSessionsForBackend(agy) = %d, want 2", closed)
	}
	if !idleSess.closed.Load() {
		t.Fatal("expected idle team agent session to be closed")
	}
	if !waitingSess.closed.Load() {
		t.Fatal("expected waiting_user team agent idle session to be closed")
	}
	if busySess.closed.Load() {
		t.Fatal("active team agent session MUST NOT be closed")
	}
	rt.mu.Lock()
	leadStatus := rt.agents["lead"].status
	leadSID := rt.agents["lead"].providerSessionID
	waitingStatus := rt.agents["waiting"].status
	waitingSID := rt.agents["waiting"].providerSessionID
	workerSess := rt.agents["worker"].session
	rt.mu.Unlock()
	if leadStatus != store.AgentStatusHibernated || leadSID != "lead-sid" {
		t.Fatalf("unexpected hibernated lead state: status=%q sid=%q", leadStatus, leadSID)
	}
	if waitingStatus != store.AgentStatusWaitingUser || waitingSID != "waiting-sid" {
		t.Fatalf("waiting_user status must be preserved on hibernation: status=%q sid=%q", waitingStatus, waitingSID)
	}
	if workerSess != busySess {
		t.Fatal("active worker session was unexpectedly detached")
	}
}

func TestCLIUpdateBlocksMidUpdateChatTurnAndWaitCLIUpdate(t *testing.T) {
	agyAd := &fakeCLIUpdaterAdapter{
		name: "agy",
		info: adapter.CLIInstallInfo{
			Backend:        "agy",
			Installed:      true,
			BinaryPath:     "/srv/u/.local/bin/agy",
			ResolvedPath:   "/srv/u/.local/bin/agy",
			CurrentVersion: "agy 1.0.0",
			Origin:         adapter.CLIOriginStandalone,
			CanAutoUpdate:  true,
		},
		updateStarted: make(chan struct{}, 1),
		updateRelease: make(chan struct{}),
	}
	codexAd := &fakeCLIUpdaterAdapter{
		name: "codex",
		info: adapter.CLIInstallInfo{
			Backend:        "codex",
			Installed:      true,
			BinaryPath:     "/srv/u/.local/bin/codex",
			ResolvedPath:   "/srv/u/.local/bin/codex",
			CurrentVersion: "codex 1.0.0",
			Origin:         adapter.CLIOriginStandalone,
			CanAutoUpdate:  true,
		},
	}
	eng := newCLIUpdateTestEngine(t, agyAd, codexAd)

	agyChat, err := eng.CreateChat(context.Background(), CreateChatParams{
		Title:   "Agy Waiting Chat",
		Cwd:     t.TempDir(),
		Backend: "agy",
		Model:   "agy-v1",
	})
	if err != nil {
		t.Fatalf("CreateChat agy: %v", err)
	}
	agyCancelChat, err := eng.CreateChat(context.Background(), CreateChatParams{
		Title:   "Agy Cancel Chat",
		Cwd:     t.TempDir(),
		Backend: "agy",
		Model:   "agy-v1",
	})
	if err != nil {
		t.Fatalf("CreateChat agy cancel: %v", err)
	}
	codexChat, err := eng.CreateChat(context.Background(), CreateChatParams{
		Title:   "Codex Independent Chat",
		Cwd:     t.TempDir(),
		Backend: "codex",
		Model:   "codex-v1",
	})
	if err != nil {
		t.Fatalf("CreateChat codex: %v", err)
	}

	// Start in-flight CLI update for agy.
	h, err := eng.BeginCLIUpdate(context.Background(), "agy")
	if err != nil {
		t.Fatalf("BeginCLIUpdate: %v", err)
	}
	updateDone := make(chan error, 1)
	go func() {
		defer h.Release()
		_, runErr := h.Run(context.Background(), nil)
		updateDone <- runErr
	}()
	select {
	case <-agyAd.updateStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for UpdateCLI to start")
	}

	if !eng.IsCLIUpdating("agy") || eng.IsCLIUpdating("codex") {
		t.Fatalf("unexpected IsCLIUpdating state: agy=%v codex=%v", eng.IsCLIUpdating("agy"), eng.IsCLIUpdating("codex"))
	}

	// WaitCLIUpdate respects context cancellation while updating.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer shortCancel()
	if err := eng.WaitCLIUpdate(shortCtx, "agy"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitCLIUpdate(shortCtx) = %v, want context.DeadlineExceeded", err)
	}
	if err := eng.WaitCLIUpdate(context.Background(), "codex"); err != nil {
		t.Fatalf("WaitCLIUpdate(codex) = %v, want nil", err)
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- eng.WaitCLIUpdate(context.Background(), "agy")
	}()

	// Attempt a Single Chat turn on agy while UpdateCLI is in progress.
	agyTurnDone := make(chan error, 1)
	go func() {
		_, turnErr := eng.SendChatMessage(context.Background(), agyChat.ID, "hello after update")
		agyTurnDone <- turnErr
	}()

	// Attempt a cancelable Single Chat turn on agy; cancelling ctx must abort waiting immediately.
	cancelCtx, cancelTurn := context.WithCancel(context.Background())
	cancelTurnDone := make(chan error, 1)
	go func() {
		_, turnErr := eng.SendChatMessage(cancelCtx, agyCancelChat.ID, "abort me")
		cancelTurnDone <- turnErr
	}()
	time.Sleep(30 * time.Millisecond)
	cancelTurn()
	select {
	case err := <-cancelTurnDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiting chat turn = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled waiting chat turn did not exit promptly")
	}

	// Independent codex chat MUST NOT be blocked by agy update.
	if _, err := eng.SendChatMessage(context.Background(), codexChat.ID, "codex runs freely"); err != nil {
		t.Fatalf("SendChatMessage(codex) during agy update failed: %v", err)
	}

	// Verify agy backend has NEVER been launched while UpdateCLI is still running.
	time.Sleep(40 * time.Millisecond)
	if agyAd.sessionStarts.Load() != 0 || agyAd.turnRuns.Load() != 0 {
		t.Fatalf("agy backend launched mid-update! starts=%d turns=%d", agyAd.sessionStarts.Load(), agyAd.turnRuns.Load())
	}
	if agyAd.overlapDetected.Load() {
		t.Fatal("detected concurrent overlap between UpdateCLI and backend turn")
	}

	// Release UpdateCLI; waiting WaitCLIUpdate and agy chat turn must now resume and succeed!
	close(agyAd.updateRelease)
	if err := <-updateDone; err != nil {
		t.Fatalf("UpdateCLI failed: %v", err)
	}
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("WaitCLIUpdate returned %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WaitCLIUpdate did not unblock after Release")
	}
	select {
	case err := <-agyTurnDone:
		if err != nil {
			t.Fatalf("waiting agy chat turn failed after update: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("waiting agy chat turn did not resume after Release")
	}
	if agyAd.sessionStarts.Load() != 1 || agyAd.turnRuns.Load() != 1 {
		t.Fatalf("expected exactly 1 agy session start & turn after Release, got starts=%d turns=%d", agyAd.sessionStarts.Load(), agyAd.turnRuns.Load())
	}
	if agyAd.overlapDetected.Load() {
		t.Fatal("overlap detected between UpdateCLI and chat turn")
	}
}

func TestCLIUpdateBlocksMidUpdateTeamRunAndWakesOnRelease(t *testing.T) {
	agyAd := &fakeCLIUpdaterAdapter{
		name: "agy",
		info: adapter.CLIInstallInfo{
			Backend:        "agy",
			Installed:      true,
			BinaryPath:     "/srv/u/.local/bin/agy",
			ResolvedPath:   "/srv/u/.local/bin/agy",
			CurrentVersion: "agy 1.0.0",
			Origin:         adapter.CLIOriginStandalone,
			CanAutoUpdate:  true,
		},
		updateStarted: make(chan struct{}, 1),
		updateRelease: make(chan struct{}),
	}
	eng := newCLIUpdateTestEngine(t, agyAd)

	// Register a minimal persona + single-member team using backend "agy".
	personaMD := `---
id: coder
name: Coder
description: Minimal test persona
default_tier: coder
---
You are a minimal test persona.
`
	if _, err := eng.ws.UpsertEntity("persona", "coder", personaMD); err != nil {
		t.Fatalf("UpsertEntity persona: %v", err)
	}
	teamYAML := `id: solo-agy
name: Solo Agy
entry: lead
members:
  - id: lead
    persona: coder
    backend: agy
    model: agy-v1
    can_complete: true
`
	if _, err := eng.ws.UpsertEntity("team", "solo-agy", teamYAML); err != nil {
		t.Fatalf("UpsertEntity team: %v", err)
	}

	h, err := eng.BeginCLIUpdate(context.Background(), "agy")
	if err != nil {
		t.Fatalf("BeginCLIUpdate: %v", err)
	}
	updateDone := make(chan error, 1)
	go func() {
		defer h.Release()
		_, runErr := h.Run(context.Background(), nil)
		updateDone <- runErr
	}()
	select {
	case <-agyAd.updateStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for UpdateCLI to start")
	}

	// Start a team run targeting agy while agy update is in progress.
	runTurnStarted := make(chan struct{}, 1)
	agyAd.mu.Lock()
	agyAd.turnStarted = runTurnStarted
	agyAd.mu.Unlock()

	runRec, err := eng.StartRun(context.Background(), StartRunParams{
		TeamID: "solo-agy",
		Goal:   "run after cli update",
		Cwd:    t.TempDir(),
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	// Wait longer than coalesceWindow (5ms) + scheduler tick (25ms); team turn MUST NOT start during update.
	select {
	case <-runTurnStarted:
		t.Fatal("team run agent launched mid-UpdateCLI!")
	case <-time.After(80 * time.Millisecond):
	}
	if agyAd.sessionStarts.Load() != 0 || agyAd.turnRuns.Load() != 0 || agyAd.overlapDetected.Load() {
		t.Fatalf("unexpected backend activity during UpdateCLI: starts=%d turns=%d overlap=%v",
			agyAd.sessionStarts.Load(), agyAd.turnRuns.Load(), agyAd.overlapDetected.Load())
	}

	// Release UpdateCLI; Release() must wake the run immediately and execute the queued team turn!
	close(agyAd.updateRelease)
	if err := <-updateDone; err != nil {
		t.Fatalf("UpdateCLI failed: %v", err)
	}
	select {
	case <-runTurnStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("team run did not wake and dispatch turn after CLIUpdateHandle.Release")
	}

	_ = eng.StopRun(context.Background(), runRec.ID)
	if agyAd.overlapDetected.Load() {
		t.Fatal("overlap detected between UpdateCLI and team run turn")
	}
}

func TestCLIUpdateTOCTOURaceMutualExclusion(t *testing.T) {
	agyAd := &fakeCLIUpdaterAdapter{
		name: "agy",
		info: adapter.CLIInstallInfo{
			Backend:        "agy",
			Installed:      true,
			BinaryPath:     "/srv/u/.local/bin/agy",
			ResolvedPath:   "/srv/u/.local/bin/agy",
			CurrentVersion: "agy 1.0.0",
			Origin:         adapter.CLIOriginStandalone,
			CanAutoUpdate:  true,
		},
	}
	eng := newCLIUpdateTestEngine(t, agyAd)

	var chats []*store.ChatRecord
	for i := 0; i < 3; i++ {
		c, err := eng.CreateChat(context.Background(), CreateChatParams{
			Title:   "Race Chat",
			Cwd:     t.TempDir(),
			Backend: "agy",
			Model:   "agy-v1",
		})
		if err != nil {
			t.Fatalf("CreateChat %d: %v", i, err)
		}
		chats = append(chats, c)
	}

	var wg sync.WaitGroup
	var updatesOK, turnsOK atomic.Int32

	// 3 concurrent chat senders racing with 2 concurrent CLI updaters.
	for _, c := range chats {
		chatID := c.ID
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				if _, err := eng.SendChatMessage(context.Background(), chatID, "ping"); err == nil {
					turnsOK.Add(1)
				}
			}
		}()
	}
	for u := 0; u < 2; u++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				h, err := eng.BeginCLIUpdate(context.Background(), "agy")
				if err != nil {
					time.Sleep(time.Millisecond)
					continue
				}
				_, _ = h.Run(context.Background(), nil)
				h.Release()
				updatesOK.Add(1)
			}
		}()
	}
	wg.Wait()

	if agyAd.overlapDetected.Load() {
		t.Fatal("TOCTOU overlap detected between BeginCLIUpdate/UpdateCLI and backend turn execution!")
	}
	if turnsOK.Load() != 45 {
		t.Fatalf("expected all 45 chat turns to complete, got %d", turnsOK.Load())
	}
	if updatesOK.Load() == 0 {
		t.Log("all update attempts observed busy turns, verifying one clean post-storm update")
		if _, err := eng.UpdateBackendCLI(context.Background(), "agy", nil); err != nil {
			t.Fatalf("post-storm UpdateBackendCLI failed: %v", err)
		}
	}
}

func TestCLIUpdateDrainHoldsGracefulWaitAndCancelsOnForce(t *testing.T) {
	t.Run("graceful_drain_waits_for_release", func(t *testing.T) {
		agyAd := &fakeCLIUpdaterAdapter{
			name: "agy",
			info: adapter.CLIInstallInfo{
				Backend:        "agy",
				Installed:      true,
				BinaryPath:     "/srv/u/.local/bin/agy",
				ResolvedPath:   "/srv/u/.local/bin/agy",
				CurrentVersion: "agy 1.0.0",
				Origin:         adapter.CLIOriginStandalone,
				CanAutoUpdate:  true,
			},
			updateStarted: make(chan struct{}, 1),
			updateRelease: make(chan struct{}),
		}
		eng := newCLIUpdateTestEngine(t, agyAd)

		h, err := eng.BeginCLIUpdate(context.Background(), "agy")
		if err != nil {
			t.Fatalf("BeginCLIUpdate: %v", err)
		}
		updateDone := make(chan error, 1)
		go func() {
			defer h.Release()
			_, runErr := h.Run(context.Background(), nil)
			updateDone <- runErr
		}()
		select {
		case <-agyAd.updateStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for UpdateCLI to start")
		}

		// Drain ticket must appear in ActiveTurns().
		active := eng.ActiveTurns()
		found := false
		for _, a := range active {
			if a == "cli_update:agy" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("ActiveTurns() = %v, expected cli_update:agy", active)
		}

		// Graceful drain MUST NOT cancel UpdateCLI and MUST wait until Release().
		eng.BeginDrain(false)
		shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer shortCancel()
		if err := eng.WaitDrained(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitDrained during active CLI update = %v, want context.DeadlineExceeded", err)
		}

		// New CLI update attempts during drain must fail with ErrDraining.
		if _, err := eng.BeginCLIUpdate(context.Background(), "agy"); !errors.Is(err, ErrDraining) {
			t.Fatalf("BeginCLIUpdate during drain = %v, want ErrDraining", err)
		}

		// Finish CLI update; WaitDrained must now unblock cleanly.
		close(agyAd.updateRelease)
		if err := <-updateDone; err != nil {
			t.Fatalf("UpdateCLI failed under graceful drain: %v", err)
		}
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer waitCancel()
		if err := eng.WaitDrained(waitCtx); err != nil {
			t.Fatalf("WaitDrained after CLIUpdateHandle.Release = %v, want nil", err)
		}
	})

	t.Run("force_drain_cancels_inflight_update", func(t *testing.T) {
		agyAd := &fakeCLIUpdaterAdapter{
			name: "agy",
			info: adapter.CLIInstallInfo{
				Backend:        "agy",
				Installed:      true,
				BinaryPath:     "/srv/u/.local/bin/agy",
				ResolvedPath:   "/srv/u/.local/bin/agy",
				CurrentVersion: "agy 1.0.0",
				Origin:         adapter.CLIOriginStandalone,
				CanAutoUpdate:  true,
			},
			updateStarted: make(chan struct{}, 1),
			updateRelease: make(chan struct{}),
		}
		eng := newCLIUpdateTestEngine(t, agyAd)

		h, err := eng.BeginCLIUpdate(context.Background(), "agy")
		if err != nil {
			t.Fatalf("BeginCLIUpdate: %v", err)
		}
		updateDone := make(chan error, 1)
		go func() {
			defer h.Release()
			_, runErr := h.Run(context.Background(), nil)
			updateDone <- runErr
		}()
		select {
		case <-agyAd.updateStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for UpdateCLI to start")
		}

		eng.BeginDrain(true)
		select {
		case err := <-updateDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("forced drain UpdateCLI err = %v, want context.Canceled", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("forced drain did not cancel in-flight UpdateCLI")
		}
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer waitCancel()
		if err := eng.WaitDrained(waitCtx); err != nil {
			t.Fatalf("WaitDrained after forced drain = %v, want nil", err)
		}
	})
}
