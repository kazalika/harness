package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/store"
)

func TestRuntimeBudgetIncludesDispatchedTurns(t *testing.T) {
	rt, _ := testRuntime(t, 4, config.TeamBudgets{MaxTotalTurns: 2, WrapupReserveTurns: 1, MaxConcurrency: 1})
	for _, id := range rt.memberOrder[1:] {
		if err := rt.enqueueMessage("user", id, "high", "start", nil, false); err != nil {
			t.Fatal(err)
		}
	}
	rt.stepDispatch(context.Background())
	rt.turnWg.Wait()
	if rt.totalTurns != 1 {
		t.Fatalf("completed %d worker turns with one working turn left", rt.totalTurns)
	}
}

func TestRuntimeRecoverBeforeSlot(t *testing.T) {
	rt, _ := testRuntime(t, 2, config.TeamBudgets{MaxConcurrency: 1})
	if err := rt.enqueueMessage("user", "worker1", "high", "start", nil, false); err != nil {
		t.Fatal(err)
	}
	rt.sem <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt.stepDispatch(ctx)
	cancel()
	rt.turnWg.Wait()
	<-rt.sem
	boxes, err := ReconstructUndeliveredMessages(rt.engine.store, rt.runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(boxes["worker1"]) != 1 {
		t.Fatal("lost message while waiting for the execution slot")
	}
}

func TestRuntimeNoAutomaticReplyLoop(t *testing.T) {
	rt, _ := testRuntime(t, 3, config.TeamBudgets{})
	rt.handleOnTurnEnd(rt.agents["worker1"], []queuedMessage{{From: "worker2"}}, &activeTurnObservation{}, "done")
	report := rt.inboxes["worker2"]
	if len(report) != 1 || !report[0].IsAutoReturn {
		t.Fatal("missing automatic report")
	}
	rt.handleOnTurnEnd(rt.agents["worker2"], report, &activeTurnObservation{}, "received")
	if len(rt.inboxes["worker1"]) != 0 {
		t.Fatal("automatic report generated another automatic report")
	}
}

func TestRuntimeConcurrentPeerSendAtTurnEnd(t *testing.T) {
	rt, _ := testRuntime(t, 2, config.TeamBudgets{})
	ag := rt.agents["worker1"]
	obs := &activeTurnObservation{calledAskUser: true}
	ag.currentObs = obs
	done := make(chan error, 1)
	go func() { done <- rt.handlePeerSend(ag.id, rt.entryID, "done", nil) }()
	rt.handleOnTurnEnd(ag, nil, obs, "done")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeRevokeOldMemberToken(t *testing.T) {
	rt, _ := testRuntime(t, 2, config.TeamBudgets{})
	e := rt.engine
	e.runs[rt.runID] = rt
	defer delete(e.runs, rt.runID)
	update := func(skills ...string) {
		t.Helper()
		if _, err := e.UpdateRunMember(context.Background(), rt.runID, rt.entryID, store.RunMemberOverride{Skills: &skills}); err != nil {
			t.Fatal(err)
		}
	}
	update("harness-meta")
	token := rt.agents[rt.entryID].mcpToken
	if reg, ok := e.mcpSrv.LookupToken(token); !ok || !reg.HasHarnessMeta {
		t.Fatal("expected meta registration")
	}
	update()
	if _, ok := e.mcpSrv.LookupToken(token); ok {
		t.Fatal("previous meta registration survived skill removal")
	}
}

func TestRuntimeLateChatResultAfterSwitch(t *testing.T) {
	mock := adapter.NewMockAdapter(nil)
	e, _, st, _ := setupTestEngine(t, mock, adapter.NewNamedMockAdapter("mock-b", nil))
	ctx := context.Background()
	chat, err := e.CreateChat(ctx, CreateChatParams{Backend: "mock", Model: "first"})
	if err != nil {
		t.Fatal(err)
	}
	mock.SetDefaultScript(func(context.Context, adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		_, err := e.SwitchChatModel(ctx, chat.ID, SwitchChatModelParams{Backend: "mock-b", Model: "second"})
		return adapter.MockTurnOutput{}, err
	})
	if _, err := e.SendChatMessage(ctx, chat.ID, "test"); err != nil {
		t.Fatal(err)
	}
	rec, err := st.GetChat(chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Backend != "mock-b" || rec.ProviderSessionID != "" {
		t.Fatalf("backend %s inherited old session %q", rec.Backend, rec.ProviderSessionID)
	}
}

func TestRuntimeEmptySkillAssignment(t *testing.T) {
	_, ws, _, _ := setupTestEngine(t, adapter.NewMockAdapter(nil))
	root := filepath.Join(t.TempDir(), "skills")
	t.Cleanup(func() { makeTreeWritable(root) })
	for _, skills := range [][]string{{"bench-skill"}, nil} {
		if _, _, err := StageAgentSkills(ws, root, skills); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "bench-skill", "SKILL.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected removed skill to be absent, got %v", err)
	}
}

func TestRuntimeScratchDirectoriesUnique(t *testing.T) {
	root := t.TempDir()
	seen := make(map[string]bool)
	for i := 0; i < 101; i++ {
		dir, err := EnsureWorkspaceDir("", root, "repeat")
		if err != nil {
			t.Fatal(err)
		}
		if seen[dir] {
			t.Fatalf("reused %s", dir)
		}
		seen[dir] = true
	}
}

type stoppingMock struct {
	*adapter.MockAdapter
	rt *runRuntime
}

func (m stoppingMock) StartSession(ctx context.Context, cfg adapter.SessionConfig) (adapter.AgentSession, error) {
	sess, err := m.MockAdapter.StartSession(ctx, cfg)
	// The adapter has started, but the engine hasn't published its session yet.
	m.rt.finalizeRun(store.RunStatusStopped, "stop", "", nil)
	return sess, err
}

func TestRuntimeStopDuringSessionStart(t *testing.T) {
	rt, mock := testRuntime(t, 2, config.TeamBudgets{})
	rt.engine.RegisterAdapter(stoppingMock{mock, rt})
	if err := rt.enqueueMessage("user", rt.entryID, "high", "start", nil, false); err != nil {
		t.Fatal(err)
	}
	rt.stepDispatch(context.Background())
	rt.turnWg.Wait()
	if sess := rt.agents[rt.entryID].session; sess != nil {
		t.Cleanup(func() {
			if err := sess.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	if mock.ActiveSessions() != 0 || rt.totalTurns != 0 {
		t.Fatalf("after stop: %d live sessions, %d completed turns", mock.ActiveSessions(), rt.totalTurns)
	}
}

func TestRuntimeWrapUpDoesNotReplayDiscardedWork(t *testing.T) {
	rt, _ := testRuntime(t, 2, config.TeamBudgets{})
	if err := rt.enqueueMessage("user", "worker1", "normal", "cancelled task", nil, false); err != nil {
		t.Fatal(err)
	}
	rt.triggerWrapUp("budget")
	boxes, err := ReconstructUndeliveredMessages(rt.engine.store, rt.runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(boxes["worker1"]) != 0 {
		t.Fatal("discarded secondary work would be replayed on follow-up")
	}
}

func TestRuntimeStagingLeavesOtherPathsAlone(t *testing.T) {
	e, _, st, _ := setupTestEngine(t, adapter.NewMockAdapter(nil))
	dir := st.RunDir("test")
	outside := filepath.Join(dir, "worktrees", "test")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(outside, "script")
	if err := os.WriteFile(script, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "agents", "test", "skills")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(script, filepath.Join(root, "link")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on Windows without elevation: %v", err)
		}
		t.Fatal(err)
	}
	if err := os.Link(script, filepath.Join(root, "hardlink")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.stageSkills(root, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "agents", "other")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.stageSkills(filepath.Join(dir, "agents", "other", "skills"), []string{"bench-skill"}); err == nil {
		t.Fatal("accepted symlinked parent")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
		t.Fatalf("changed worktree file to %o", info.Mode().Perm())
	}
}

func TestRuntimeFailedInitialization(t *testing.T) {
	rt, _ := testRuntime(t, 2, config.TeamBudgets{})
	e := rt.engine
	_, err := e.StartRun(context.Background(), StartRunParams{
		TeamID: rt.team.ID, Goal: "test", Cwd: t.TempDir(),
		InitialArtifacts: []InitialArtifact{{Name: "../invalid.md"}},
	})
	if err == nil {
		t.Fatal("invalid initial artifact accepted")
	}
	runs, err := e.store.ListRuns()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || len(e.runs) != 0 {
		t.Fatalf("runs on disk %d, active %d", len(runs), len(e.runs))
	}
	for _, r := range runs {
		if r.ID != rt.runID && (r.Status != store.RunStatusFailed || r.CompletedAt == nil) {
			t.Fatalf("unfinished record after failed initialization: %s", r.Status)
		}
	}
}

func TestRuntimeApprovalUsesCurrentTurn(t *testing.T) {
	rt, mock := testRuntime(t, 2, config.TeamBudgets{MaxConcurrency: 1})
	ag := rt.agents[rt.entryID]
	mock.SetDefaultScript(func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.TurnIndex == 1 {
			return adapter.MockTurnOutput{}, nil
		}
		req := adapter.PermissionRequest{RequestID: "test"}
		in.Config.OnPermissionRequest(ctx, req)
		if len(rt.sem) != 0 {
			t.Error("approval did not release slot")
		}
		if in.TurnIndex == 3 {
			rt.mu.Lock()
			cancel := ag.currentObs.cancel
			rt.mu.Unlock()
			cancel()
		}
		in.Config.OnPermissionResolved(req.RequestID, true)
		if in.TurnIndex == 2 {
			if len(rt.sem) != 1 || ctx.Err() != nil {
				t.Error("second turn failed to reacquire slot")
			}
			lock := rt.engine.wsLocks.getLock(canonicalPath(ag.effectiveCwd))
			lock.mu.Lock()
			held := lock.activeReads > 0 || lock.activeWrite
			lock.mu.Unlock()
			if !held {
				t.Error("second turn failed to reacquire workspace")
			}
		}
		return adapter.MockTurnOutput{}, ctx.Err()
	})
	for i := 0; i < 3; i++ {
		if err := rt.enqueueMessage("user", ag.id, "high", "start", nil, false); err != nil {
			t.Fatal(err)
		}
		rt.stepDispatch(context.Background())
		rt.turnWg.Wait()
	}
	if len(mock.StartRecords()) != 1 || mock.ActiveSessions() != 0 || len(rt.sem) != 0 || rt.totalTurns != 2 {
		t.Fatalf("starts %d, active %d, slots %d, turns %d", len(mock.StartRecords()), mock.ActiveSessions(), len(rt.sem), rt.totalTurns)
	}
}

type startingMock struct {
	*adapter.MockAdapter
	started chan struct{}
	resume  chan struct{}
}

func (m startingMock) StartSession(ctx context.Context, cfg adapter.SessionConfig) (adapter.AgentSession, error) {
	close(m.started)
	select {
	case <-m.resume:
		return m.MockAdapter.StartSession(ctx, cfg)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestRuntimeUpdateDuringStart(t *testing.T) {
	rt, mock := testRuntime(t, 2, config.TeamBudgets{})
	e := rt.engine
	e.runs[rt.runID] = rt
	defer delete(e.runs, rt.runID)
	gate := startingMock{mock, make(chan struct{}), make(chan struct{})}
	e.RegisterAdapter(gate)
	if err := rt.enqueueMessage("user", rt.entryID, "high", "start", nil, false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rt.stepDispatch(ctx)
	select {
	case <-gate.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err := e.UpdateRunMember(ctx, rt.runID, rt.entryID, store.RunMemberOverride{Model: "changed"})
	close(gate.resume)
	rt.turnWg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if mock.ActiveSessions() != 0 || rt.totalTurns != 0 || len(rt.inboxes[rt.entryID]) != 1 {
		t.Fatal("stale session published or queued message lost on role change")
	}
	e.RegisterAdapter(mock)
	rt.stepDispatch(ctx)
	rt.turnWg.Wait()
	if records := mock.StartRecords(); len(records) != 2 || records[1].Model != "changed" || rt.totalTurns != 1 {
		t.Fatal("expected one completed turn with updated model")
	}
}

func TestRuntimeWrapUpWhileWaitingForSlot(t *testing.T) {
	rt, _ := testRuntime(t, 2, config.TeamBudgets{MaxConcurrency: 1})
	ctx := context.Background()
	if err := rt.enqueueMessage("user", "worker1", "high", "old", nil, false); err != nil {
		t.Fatal(err)
	}
	rt.sem <- struct{}{}
	rt.stepDispatch(ctx)
	rt.triggerWrapUp("budget")
	<-rt.sem
	rt.turnWg.Wait()
	if err := rt.engine.sendUserMessageActive(ctx, rt, rt.runID, "worker1", "new", false); err != nil {
		t.Fatal(err)
	}
	boxes, err := ReconstructUndeliveredMessages(rt.engine.store, rt.runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(boxes[rt.entryID]) != 1 || len(boxes["worker1"]) != 1 || boxes["worker1"][0].Summary != "new" {
		t.Fatalf("unexpected recovered queues: %+v", boxes)
	}
}
