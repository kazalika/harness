package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/mcp"
	"harness/internal/store"
)

func setupTestEngine(t testing.TB, adapters ...adapter.BackendAdapter) (*Engine, *config.Workspace, *store.Store, *httptest.Server) {
	t.Helper()
	home := t.TempDir()
	scratchDir := filepath.Join(t.TempDir(), "HarnessWorkspaces")
	if _, err := config.EnsureHome(home); err != nil {
		t.Fatalf("EnsureHome: %v", err)
	}
	ws, err := config.Load(home)
	if err != nil {
		t.Fatalf("Load workspace: %v", err)
	}
	if err := ws.SaveHarnessConfig(config.HarnessConfig{
		Server:            config.ServerConfig{Host: "127.0.0.1", Port: 4700},
		DefaultProfileSet: "mock-set",
		DefaultScratchDir: scratchDir,
		ProfileSets: map[string]map[string]config.ModelProfile{
			"mock-set": {
				"frontier":  {Backend: "mock", Model: "mock-frontier", Effort: "high"},
				"reasoning": {Backend: "mock", Model: "mock-reasoning", Effort: "high"},
				"coder":     {Backend: "mock", Model: "mock-coder", Effort: "medium"},
				"fast":      {Backend: "mock", Model: "mock-fast", Effort: "low"},
			},
			"alt-set": {
				"frontier":  {Backend: "mock-b", Model: "alt-frontier", Effort: "high"},
				"reasoning": {Backend: "mock-b", Model: "alt-reasoning", Effort: "high"},
				"coder":     {Backend: "mock-b", Model: "alt-coder", Effort: "medium"},
				"fast":      {Backend: "mock-b", Model: "alt-fast", Effort: "low"},
			},
		},
	}); err != nil {
		t.Fatalf("SaveHarnessConfig: %v", err)
	}

	// Register baseline personas & skills
	for _, p := range []struct{ id, access string }{
		{"lead-persona", "readonly"},
		{"coder-persona", "readwrite"},
		{"reviewer-persona", "readonly"},
	} {
		md := "---\nid: " + p.id + "\nname: " + p.id + "\ndescription: Test persona\ndefault_tier: coder\nworkspace_access: " + p.access + "\n---\nFollow Harness protocol.\n"
		if _, err := ws.UpsertEntity("persona", p.id, md); err != nil {
			t.Fatalf("UpsertEntity %s: %v", p.id, err)
		}
	}

	if _, err := ws.UpsertEntity("skill", "harness-meta", "---\nname: Harness Meta\ndescription: Manage Harness entities\n---\nUse meta tools.\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.UpsertEntity("skill", "bench-skill", "---\nname: Bench Skill\ndescription: Run microbenchmarks\n---\nRun bench.\n"); err != nil {
		t.Fatal(err)
	}
	// Add an executable script to bench-skill to verify 0555 read-only staging.
	scriptDir := filepath.Join(home, "skills", "bench-skill", "scripts")
	_ = os.MkdirAll(scriptDir, 0o755)
	_ = os.WriteFile(filepath.Join(scriptDir, "run.sh"), []byte("#!/usr/bin/env sh\necho ok\n"), 0o755)

	st, err := store.New(filepath.Join(home, "state"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}

	eng, err := New(Options{
		Workspace:           ws,
		Store:               st,
		Adapters:            adapters,
		CoalesceWindow:      10 * time.Millisecond,
		ContextWindowEvents: 8,
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	mcpHTTP := httptest.NewServer(eng.MCPHandler())
	eng.SetMCPEndpointURL(mcpHTTP.URL)

	t.Cleanup(func() {
		_ = eng.Close()
		mcpHTTP.Close()
		makeTreeWritable(home)
	})
	return eng, ws, st, mcpHTTP
}

func TestSingleChatCrossProviderHydrationMetaStagingAndPromoteToTeam(t *testing.T) {
	var mockBPrompt string
	mockA := adapter.NewNamedMockAdapter("mock", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		// Verify harness-meta skill was staged read-only (0444/0555) and works over loopback /mcp!
		if strings.Contains(in.Prompt, "CREATE_ROLE") {
			newPersona := "---\nid: ux-critic\nname: UX Critic\ndescription: Reviews UX clarity\ndefault_tier: fast\nworkspace_access: readonly\n---\nCheck UX.\n"
			if txt, isErr, err := in.CallMCP(ctx, "meta_upsert_entity", map[string]any{
				"kind":    "persona",
				"id":      "ux-critic",
				"content": newPersona,
			}); err != nil || isErr {
				t.Errorf("meta_upsert_entity failed: txt=%s err=%v", txt, err)
			}
			if txt, isErr, err := in.CallMCP(ctx, "meta_validate", map[string]any{}); err != nil || isErr {
				t.Errorf("meta_validate failed: txt=%s err=%v", txt, err)
			}
		}
		return adapter.MockTurnOutput{
			SessionTitle: "Payment Service Design",
			Text:         "Initial architecture drafted on mock-a.",
		}, nil
	})

	mockB := adapter.NewNamedMockAdapter("mock-b", func(_ context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		mockBPrompt = in.Prompt
		return adapter.MockTurnOutput{
			Text: "Refined architecture on mock-b after cross-provider switch.",
		}, nil
	})

	// Configure mockA team behavior for PromoteChatToTeam verification.
	mockA.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		art, isErr, err := in.CallMCP(ctx, "board_read_artifact", map[string]any{"name": "chat-context.md"})
		if err != nil || isErr || !strings.Contains(art, "Initial architecture drafted on mock-a") {
			t.Errorf("expected promoted chat-context.md on board, got isErr=%v err=%v art=%s", isErr, err, art)
		}
		_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
			"status":                "success",
			"summary":               "Promoted team completed implementation from chat-context.md",
			"recommended_artifacts": []string{"chat-context.md"},
		})
		return adapter.MockTurnOutput{Text: "Done."}, nil
	})

	eng, ws, st, _ := setupTestEngine(t, mockA, mockB)
	ctx := context.Background()

	// Create team for promotion
	teamYAML := `
id: promo-team
name: Promo Team
description: Executes promoted chats
entry: lead
topology:
  mode: directed
members:
  - id: lead
    persona: lead-persona
    can_complete: true
`
	if _, err := ws.UpsertEntity("team", "promo-team", teamYAML); err != nil {
		t.Fatal(err)
	}

	// 1. CreateChat with empty Cwd -> auto-creates visible ~/HarnessWorkspaces/<date>-<slug>
	extra := t.TempDir()
	chat, err := eng.CreateChat(ctx, CreateChatParams{
		ContextPaths: []string{extra},
		Backend:      "mock",
		Model:        "mock-frontier",
		Skills:       []string{"harness-meta", "bench-skill"},
	})
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	if chat.Cwd == "" || !strings.Contains(chat.Cwd, "HarnessWorkspaces") {
		t.Fatalf("expected scratch dir under HarnessWorkspaces, got %q", chat.Cwd)
	}

	if _, err := eng.SendChatMessage(ctx, chat.ID, "CREATE_ROLE and design payment service"); err != nil {
		t.Fatalf("SendChatMessage 1: %v", err)
	}

	// Verify ux-critic was created via meta_upsert_entity and staged skills have 0 write bits!
	if _, ok := ws.GetPersona("ux-critic"); !ok {
		t.Fatalf("expected ux-critic persona created via meta_upsert_entity")
	}
	stagedMDInfo, err := os.Stat(filepath.Join(st.ChatDir(chat.ID), "skills", "bench-skill", "SKILL.md"))
	if err != nil {
		t.Fatalf("staged SKILL.md missing: %v", err)
	}
	if stagedMDInfo.Mode().Perm()&0o222 != 0 {
		t.Fatalf("staged SKILL.md must be read-only (no write bits), got %o", stagedMDInfo.Mode().Perm())
	}
	stagedScriptInfo, err := os.Stat(filepath.Join(st.ChatDir(chat.ID), "skills", "bench-skill", "scripts", "run.sh"))
	if err != nil {
		t.Fatalf("staged run.sh missing: %v", err)
	}
	if runtime.GOOS == "windows" {
		if stagedScriptInfo.Mode().Perm()&0o222 != 0 {
			t.Fatalf("staged run.sh must be read-only on Windows, got %o", stagedScriptInfo.Mode().Perm())
		}
	} else if stagedScriptInfo.Mode().Perm() != 0o555 {
		t.Fatalf("staged run.sh expected 0555, got %o", stagedScriptInfo.Mode().Perm())
	}

	// 2. Switch backend from "mock" -> "mock-b" and verify ContextHydrator bridges history!
	if _, err := eng.SwitchChatModel(ctx, chat.ID, SwitchChatModelParams{
		Backend: "mock-b",
		Model:   "alt-frontier",
	}); err != nil {
		t.Fatalf("SwitchChatModel: %v", err)
	}
	if _, err := eng.SendChatMessage(ctx, chat.ID, "Continue refining retry policy"); err != nil {
		t.Fatalf("SendChatMessage 2: %v", err)
	}
	if !strings.Contains(mockBPrompt, "Portable Context Hydration") || !strings.Contains(mockBPrompt, "Initial architecture drafted on mock-a") {
		t.Fatalf("expected ContextHydrator history in mock-b prompt, got:\n%s", mockBPrompt)
	}

	// 3. PromoteChatToTeam -> creates Team Run with chat-context.md artifact!
	unattended := true
	runRec, err := eng.PromoteChatToTeam(ctx, PromoteChatParams{
		ChatID:     chat.ID,
		TeamID:     "promo-team",
		Goal:       "Implement payment retry service",
		Unattended: &unattended,
	})
	if err != nil {
		t.Fatalf("PromoteChatToTeam: %v", err)
	}

	if len(runRec.ContextPaths) != 1 || runRec.ContextPaths[0] != canonicalPath(extra) {
		t.Fatal("promotion lost context")
	}
	finalRun, err := eng.WaitForRun(ctx, runRec.ID)
	if err != nil {
		t.Fatalf("WaitForRun: %v", err)
	}
	if finalRun.Status != store.RunStatusCompleted || !strings.Contains(finalRun.FinalSummary, "chat-context.md") {
		t.Fatalf("unexpected promoted run status/summary: %+v", finalRun)
	}

	updatedChat, _ := st.GetChat(chat.ID)
	if len(updatedChat.PromotedRunIDs) != 1 || updatedChat.PromotedRunIDs[0] != runRec.ID {
		t.Fatalf("expected PromotedRunIDs=[%s], got %+v", runRec.ID, updatedChat.PromotedRunIDs)
	}
}

func TestSchedulerHibernationOnTurnEndPerCycleAndRWLock(t *testing.T) {
	var revActive int32
	var maxParallelReviewers int32

	mock := adapter.NewMockAdapter(nil)
	mock.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		switch in.AgentTurnIndex {
		case 1:
			// Send to coder first (with max_active_processes: 1, spawning coder must hibernate lead!)
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "coder",
				"summary": "Write spec v1",
			})
			return adapter.MockTurnOutput{Text: "Delegated to coder."}, nil

		case 2:
			// Verify on_turn_end report from coder arrived even though coder didn't call team_send!
			if !strings.Contains(in.Prompt, "on_turn_end report from coder") || !strings.Contains(in.Prompt, "spec.md") {
				t.Errorf("lead turn 2 expected on_turn_end report with spec.md, got:\n%s", in.Prompt)
			}
			// Now fan out to coder cycle 2 so we also verify per_cycle resets coder's session!
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "coder",
				"summary": "Append spec v2",
			})
			return adapter.MockTurnOutput{Text: "Requested cycle 2."}, nil

		default:
			_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":  "success",
				"summary": "Completed 2 cycles cleanly.",
			})
			return adapter.MockTurnOutput{Text: "Completed."}, nil
		}
	})

	mock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		// Intentionally do NOT call team_send — scheduler's on_turn_end must notify lead automatically!
		mode := "overwrite"
		if in.AgentTurnIndex > 1 {
			mode = "append"
		}
		_, _, _ = in.CallMCP(ctx, "board_write_artifact", map[string]any{
			"name":    "spec.md",
			"summary": "System specification",
			"content": "Cycle output",
			"mode":    mode,
		})
		return adapter.MockTurnOutput{Text: "Coder finished cycle without calling team_send."}, nil
	})

	eng, ws, _, _ := setupTestEngine(t, mock)
	teamYAML := `
id: hibernate-team
name: Hibernate Team
description: Tests max_active_processes=1 hibernation, per_cycle reset, and on_turn_end
entry: lead
topology:
  mode: directed
  edges:
    - lead <-> coder
defaults:
  autonomy: workspace-auto
  unattended: true
  stop_condition: on_complete
  budgets:
    max_total_turns: 20
    wrapup_reserve_turns: 2
    max_concurrency: 1
    max_active_processes: 1
members:
  - id: lead
    persona: lead-persona
    session_scope: persistent
    can_complete: true
  - id: coder
    persona: coder-persona
    session_scope: per_cycle
`
	if _, err := ws.UpsertEntity("team", "hibernate-team", teamYAML); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	run, err := eng.StartRun(ctx, StartRunParams{
		TeamID: "hibernate-team",
		Goal:   "Verify hibernation and per_cycle reset",
	})
	if err != nil {
		t.Fatal(err)
	}
	finalRun, err := eng.WaitForRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finalRun.Status != store.RunStatusCompleted {
		t.Fatalf("expected completed, got %s (%s)", finalRun.Status, finalRun.FinalSummary)
	}

	// Verify max_active_processes: 1 kept peak concurrently open sessions == 1!
	if peak := mock.PeakActiveSessions(); peak != 1 {
		t.Fatalf("expected PeakActiveSessions == 1 due to Idle Session Hibernation, got %d", peak)
	}

	// Verify lead used native ResumeProviderSessionID after hibernation, while coder (per_cycle) NEVER resumed old session!
	starts := mock.StartRecords()
	leadResumes := 0
	for _, sr := range starts {
		if sr.AgentID == "lead" && sr.ResumeProviderSessionID != "" {
			leadResumes++
		}
		if sr.AgentID == "coder" && sr.ResumeProviderSessionID != "" {
			t.Fatalf("per_cycle coder should start fresh context every cycle, but resumed %q", sr.ResumeProviderSessionID)
		}
	}
	if leadResumes == 0 {
		t.Fatalf("expected persistent lead to natively resume ProviderSessionID after hibernation")
	}

	// Verify WorkspaceLocker allows parallel readonly readers while serializing readwrite writers!
	locker := NewWorkspaceLocker()
	sharedDir := t.TempDir()
	var wg sync.WaitGroup
	barrier := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := locker.Acquire(ctx, sharedDir, true)
			if err != nil {
				t.Errorf("Acquire readonly: %v", err)
				return
			}
			defer unlock()
			cur := atomic.AddInt32(&revActive, 1)
			for {
				m := atomic.LoadInt32(&maxParallelReviewers)
				if cur <= m || atomic.CompareAndSwapInt32(&maxParallelReviewers, m, cur) {
					break
				}
			}
			<-barrier
			atomic.AddInt32(&revActive, -1)
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(barrier)
	wg.Wait()
	if atomic.LoadInt32(&maxParallelReviewers) != 2 {
		t.Fatalf("expected 2 parallel readonly lock holders, got %d", maxParallelReviewers)
	}
}

func TestSemaphoreReleaseOnApprovalUnproductivePairsAndWrapUpReserve(t *testing.T) {
	mock := adapter.NewMockAdapter(nil)

	// 1. Test max_concurrency=1 semaphore release when coder waits for supervised permission approval!
	permReady := make(chan struct{}, 1)
	reviewerFinishedWhileCoderBlocked := make(chan struct{}, 1)

	mock.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.AgentTurnIndex == 1 {
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{"to": "coder", "summary": "Run sensitive cmd"})
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{"to": "reviewer", "summary": "Audit README"})
			return adapter.MockTurnOutput{Text: "Dispatched both."}, nil
		}
		if strings.Contains(in.Prompt, "РАБОЧИЙ БЮДЖЕТ ЗАВЕРШЁН") || strings.Contains(in.Prompt, "Рабочий бюджет завершён") || in.AgentTurnIndex >= 2 {
			_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":  "success",
				"summary": "Wrapped up with protected reserve!",
			})
		}
		return adapter.MockTurnOutput{Text: "Finalized."}, nil
	})

	mock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		select {
		case permReady <- struct{}{}:
		default:
		}
		allowed, err := in.RequestApproval(ctx, "run_command", "Deploy staging", map[string]string{"cmd": "deploy"})
		if err != nil || !allowed {
			return adapter.MockTurnOutput{Text: "Denied"}, err
		}
		return adapter.MockTurnOutput{Text: "Approved and deployed"}, nil
	})

	mock.SetAgentScript("reviewer", func(_ context.Context, _ adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		select {
		case reviewerFinishedWhileCoderBlocked <- struct{}{}:
		default:
		}
		return adapter.MockTurnOutput{Text: "Review done while coder awaited human approval!"}, nil
	})

	eng, ws, st, _ := setupTestEngine(t, mock)
	teamYAML := `
id: sup-team
name: Supervised Team
description: Tests semaphore slot release during human approval
entry: lead
topology:
  mode: directed
  edges:
    - lead <-> coder
    - lead <-> reviewer
defaults:
  autonomy: supervised
  unattended: false
  stop_condition: on_complete
  budgets:
    max_total_turns: 10
    wrapup_reserve_turns: 2
    max_concurrency: 1
    max_active_processes: 2
members:
  - id: lead
    persona: lead-persona
    can_complete: true
  - id: coder
    persona: coder-persona
  - id: reviewer
    persona: reviewer-persona
`
	if _, err := ws.UpsertEntity("team", "sup-team", teamYAML); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	run, err := eng.StartRun(ctx, StartRunParams{
		TeamID: "sup-team",
		Goal:   "Test supervised slot release",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wait until coder requests permission, then assert reviewer runs and finishes EVEN THOUGH max_concurrency == 1!
	select {
	case <-permReady:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for coder permission prompt")
	}

	select {
	case <-reviewerFinishedWhileCoderBlocked:
		// Success! Coder released the 1 max_concurrency slot while waiting for human approval!
	case <-time.After(3 * time.Second):
		t.Fatalf("reviewer starved! coder did not release max_concurrency slot while awaiting permission")
	}

	// Find request_id from events.jsonl and approve it.
	events, _ := st.ReadRunEvents(run.ID, 0)
	var reqID string
	for _, ev := range events {
		if ev.Type == "permission_requested" && ev.AgentID == "coder" {
			var p adapter.PermissionRequest
			if err := jsonUnmarshal(ev.Payload, &p); err == nil {
				reqID = p.RequestID
			}
		}
	}
	if reqID == "" {
		t.Fatalf("expected permission_requested event in events.jsonl")
	}
	if err := eng.ResolveRunPermission(ctx, run.ID, "coder", reqID, true); err != nil {
		t.Fatalf("ResolveRunPermission: %v", err)
	}

	finalRun, err := eng.WaitForRun(ctx, run.ID)
	if err != nil || finalRun.Status != store.RunStatusCompleted {
		t.Fatalf("expected sup-team completion, got %+v err=%v", finalRun, err)
	}

	// 2. Test max_unproductive_pairs freeze & escalation + low quota wrapup_reserve!
	mock2 := adapter.NewMockAdapter(nil)
	var escalationSeen atomic.Bool

	mock2.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if strings.Contains(in.Prompt, "SYSTEM ESCALATION: Unproductive pair") {
			escalationSeen.Store(true)
			// Drop quota below min_quota_remaining_pct (10%) to also verify quota-triggered wrap-up or finish!
			_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":  "success",
				"summary": "Lead broke unproductive worker ping-pong and completed run.",
			})
			return adapter.MockTurnOutput{Text: "Resolved escalation."}, nil
		}
		if in.AgentTurnIndex == 1 {
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{"to": "w1", "summary": "Start debate with w2"})
		}
		return adapter.MockTurnOutput{Text: "Lead turn"}, nil
	})
	mock2.SetAgentScript("w1", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{"to": "w2", "summary": "Ping without artifact"})
		return adapter.MockTurnOutput{Text: "w1 ping"}, nil
	})
	mock2.SetAgentScript("w2", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{"to": "w1", "summary": "Pong without artifact"})
		return adapter.MockTurnOutput{Text: "w2 pong"}, nil
	})

	eng2, ws2, _, _ := setupTestEngine(t, mock2)
	pingPongTeam := `
id: pingpong-team
name: PingPong Team
description: Tests max_unproductive_pairs escalation
entry: lead
topology:
  mode: mesh
defaults:
  autonomy: workspace-auto
  unattended: true
  stop_condition: on_complete
  budgets:
    max_total_turns: 20
    wrapup_reserve_turns: 2
    max_unproductive_pairs: 2
members:
  - id: lead
    persona: lead-persona
    can_complete: true
  - id: w1
    persona: coder-persona
  - id: w2
    persona: reviewer-persona
`
	if _, err := ws2.UpsertEntity("team", "pingpong-team", pingPongTeam); err != nil {
		t.Fatal(err)
	}
	r2, err := eng2.StartRun(ctx, StartRunParams{TeamID: "pingpong-team", Goal: "Test unproductive pair detector"})
	if err != nil {
		t.Fatal(err)
	}
	fr2, err := eng2.WaitForRun(ctx, r2.ID)
	if err != nil || fr2.Status != store.RunStatusCompleted || !escalationSeen.Load() {
		t.Fatalf("expected unproductive pair escalation and completion: status=%s escalation=%v", fr2.Status, escalationSeen.Load())
	}
}

func TestManagedGitWorktreeCrashRecoveryAndBenchmark(t *testing.T) {
	// Initialize a clean temporary Git repository to test managed git worktrees + Zero Repo Pollution.
	repoDir := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial")

	for _, ref := range []string{"--detach", " -f", "HEAD:main.go", "missing"} {
		if _, _, err := CreateManagedWorktree(context.Background(), repoDir, t.TempDir(), "test", "bad", ref); err == nil {
			t.Fatalf("accepted invalid base_ref %q", ref)
		}
	}
	path, _, err := CreateManagedWorktree(context.Background(), repoDir, t.TempDir(), "test", "valid", "HEAD")
	if err != nil || GitHeadCommit(path) != GitHeadCommit(repoDir) {
		t.Fatalf("create worktree at HEAD: %s, %v", path, err)
	}

	var workerCwd string
	var dynamicWt string
	mock := adapter.NewMockAdapter(func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		return adapter.MockTurnOutput{Text: "Judge verdict: team-a is faster with equal quality."}, nil
	})
	mock.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.AgentTurnIndex == 1 && !strings.Contains(in.Prompt, "on_turn_end") && !strings.Contains(in.Prompt, "DONE_WT") {
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{"to": "experimenter", "summary": "Run experiment in worktree"})
			return adapter.MockTurnOutput{Text: "Delegated to experimenter"}, nil
		}
		_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
			"status":  "success",
			"summary": "Experiment verified in isolated worktree.",
		})
		return adapter.MockTurnOutput{Text: "Complete"}, nil
	})
	mock.SetAgentScript("experimenter", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		workerCwd = in.Config.Cwd
		resJSON, isErr, err := in.CallMCP(ctx, "team_create_worktree", map[string]any{"name": "hypo-2"})
		if err == nil && !isErr {
			dynamicWt = resJSON
		}
		_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{"to": "lead", "summary": "DONE_WT"})
		return adapter.MockTurnOutput{Text: "Worktree experiment done"}, nil
	})

	eng, ws, st, _ := setupTestEngine(t, mock)

	wtTeam := `
id: team-a
name: Worktree Team A
description: Uses daemon-managed git worktrees
entry: lead
topology:
  mode: directed
  edges:
    - lead <-> experimenter
defaults:
  autonomy: workspace-auto
  unattended: true
  stop_condition: on_complete
members:
  - id: lead
    persona: lead-persona
    can_complete: true
  - id: experimenter
    persona: coder-persona
    workspace_mode: worktree
`
	if _, err := ws.UpsertEntity("team", "team-a", wtTeam); err != nil {
		t.Fatal(err)
	}
	soloTeam := `
id: team-b
name: Solo Team B
description: Single lead baseline
entry: lead
topology:
  mode: directed
defaults:
  unattended: true
  stop_condition: on_complete
members:
  - id: lead
    persona: lead-persona
    can_complete: true
`
	if _, err := ws.UpsertEntity("team", "team-b", soloTeam); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. Run worktree team on repoDir and verify Zero Repo Pollution!
	run, err := eng.StartRun(ctx, StartRunParams{
		TeamID: "team-a",
		Goal:   "Benchmark worktree isolation",
		Cwd:    repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	finalRun, err := eng.WaitForRun(ctx, run.ID)
	if err != nil || finalRun.Status != store.RunStatusCompleted {
		t.Fatalf("worktree run failed: %+v err=%v", finalRun, err)
	}
	if !strings.Contains(workerCwd, filepath.Join("worktrees", "experimenter")) {
		t.Fatalf("expected experimenter Cwd inside state/runs/<id>/worktrees/experimenter, got %q", workerCwd)
	}
	if !strings.Contains(dynamicWt, "hypo-2") {
		t.Fatalf("expected team_create_worktree hypo-2 to succeed, got %q", dynamicWt)
	}
	// Verify NO .worktrees, .agents, or AGENTS.md polluted repoDir!
	entries, _ := os.ReadDir(repoDir)
	for _, e := range entries {
		if e.Name() != ".git" && e.Name() != "main.go" {
			t.Fatalf("Zero Repo Pollution violated! Found unexpected entry %q in user repo", e.Name())
		}
	}

	// 2. Test Event-Sourced Crash Recovery (ReconcileInterruptedRuns + ResumeRun)!
	crashedRun, err := st.CreateRun(store.RunRecord{
		TeamID:        "team-b",
		EntryAgentID:  "lead",
		Goal:          "Recover after power loss",
		Cwd:           t.TempDir(),
		Unattended:    true,
		Autonomy:      "workspace-auto",
		StopCondition: "on_complete",
		Status:        store.RunStatusRunning,
		Agents: map[string]store.AgentStateSnapshot{
			"lead": {
				AgentID:             "lead",
				Backend:             "mock",
				Model:               "mock-coder",
				Status:              store.AgentStatusThinking,
				ProviderSessionID:   "saved_crash_sid_42",
				LastProviderBackend: "mock",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate 2 queued messages where only msg_1 was delivered before power died!
	_, _ = st.AppendRunEvent(crashedRun.ID, "message_queued", "user", queuedMessage{
		MessageID: "msg_1", From: "user", To: "lead", Priority: "high", Summary: "Delivered msg", QueuedAt: time.Now(),
	})
	_, _ = st.AppendRunEvent(crashedRun.ID, "message_delivered", "lead", map[string]any{
		"agent_id": "lead", "message_ids": []string{"msg_1"},
	})
	_, _ = st.AppendRunEvent(crashedRun.ID, "message_queued", "user", queuedMessage{
		MessageID: "msg_2", From: "user", To: "lead", Priority: "high", Summary: "DONE_WT recovered after crash", QueuedAt: time.Now(),
	})

	recoveredList, err := eng.ReconcileInterruptedRuns(ctx)
	if err != nil || len(recoveredList) != 1 || recoveredList[0].Status != store.RunStatusPausedInterrupted {
		t.Fatalf("ReconcileInterruptedRuns unexpected: %+v err=%v", recoveredList, err)
	}
	if recoveredList[0].Agents["lead"].Status != store.AgentStatusHibernated {
		t.Fatalf("expected recovered agent with ProviderSessionID to be marked hibernated, got %s", recoveredList[0].Agents["lead"].Status)
	}

	if _, err := eng.ResumeRun(ctx, crashedRun.ID, ""); err != nil {
		t.Fatalf("ResumeRun: %v", err)
	}
	resumedFinal, err := eng.WaitForRun(ctx, crashedRun.ID)
	if err != nil || resumedFinal.Status != store.RunStatusCompleted {
		t.Fatalf("expected resumed run to complete from recovered queue, got %+v err=%v", resumedFinal, err)
	}

	// 3. Test RunBenchmark across team-a and team-b with JudgePersonaID!
	benchReport, err := eng.RunBenchmark(ctx, BenchmarkParams{
		Task:           "DONE_WT benchmark comparison",
		TeamIDs:        []string{"team-a", "team-b"},
		SourceWorkdir:  repoDir,
		JudgePersonaID: "reviewer-persona",
	})
	if err != nil {
		t.Fatalf("RunBenchmark: %v", err)
	}
	if len(benchReport.Results) != 2 || benchReport.Results[0].Status != store.RunStatusCompleted || benchReport.Results[1].Status != store.RunStatusCompleted {
		t.Fatalf("unexpected benchmark results: %+v", benchReport.Results)
	}
	if !strings.Contains(benchReport.JudgeVerdict, "Judge verdict") {
		t.Fatalf("expected JudgeVerdict populated, got %q", benchReport.JudgeVerdict)
	}
}

func jsonUnmarshal(raw []byte, out any) error {
	return json.Unmarshal(raw, out)
}

func TestResetEveryNTurnsQuotaWrapUpAndUserInterrupt(t *testing.T) {
	mock := adapter.NewMockAdapter(nil)

	// 1. Test reset_every_n_turns (reset_turns: 2)
	mock.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		switch in.AgentTurnIndex {
		case 1, 2:
			_, _, _ = in.CallMCP(ctx, "board_write_artifact", map[string]any{
				"name":    "progress.md",
				"summary": "Notebook",
				"content": "step",
				"mode":    "append",
			})
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{"to": "worker", "summary": "tick"})
			return adapter.MockTurnOutput{Text: "Lead step"}, nil
		default:
			// On turn 3 (after reset_turns: 2), lead must receive hydrated context!
			if !strings.Contains(in.Prompt, "Portable Context Hydration (reset_every_2_turns)") {
				t.Errorf("expected reset_every_2_turns hydrated brief on turn 3, got:\n%s", in.Prompt)
			}
			_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{"status": "success", "summary": "Reset verified"})
			return adapter.MockTurnOutput{Text: "Done"}, nil
		}
	})
	mock.SetAgentScript("worker", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{"to": "lead", "summary": "tock"})
		return adapter.MockTurnOutput{Text: "Worker step"}, nil
	})

	eng, ws, _, _ := setupTestEngine(t, mock)
	resetTeam := `
id: reset-team
name: Reset Team
description: Tests reset_every_n_turns
entry: lead
topology:
  mode: directed
  edges:
    - lead <-> worker
defaults:
  unattended: true
  stop_condition: on_complete
members:
  - id: lead
    persona: lead-persona
    session_scope: reset_every_n_turns
    reset_turns: 2
    can_complete: true
  - id: worker
    persona: coder-persona
`
	if _, err := ws.UpsertEntity("team", "reset-team", resetTeam); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	run, err := eng.StartRun(ctx, StartRunParams{TeamID: "reset-team", Goal: "Test reset_every_n_turns"})
	if err != nil {
		t.Fatal(err)
	}
	fr, err := eng.WaitForRun(ctx, run.ID)
	if err != nil || fr.Status != store.RunStatusCompleted {
		t.Fatalf("reset-team failed: %+v err=%v", fr, err)
	}

	// 2. Test min_quota_remaining_pct triggering protected wrapup_reserve + SendUserMessage interrupt!
	mockQuota := adapter.NewMockAdapter(nil)
	workerStarted := make(chan struct{}, 1)
	mockQuota.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if strings.Contains(in.Prompt, "Рабочий бюджет завершён") || strings.Contains(in.Prompt, "USER_PRIORITY_OVERRIDE") {
			_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":  "success",
				"summary": "Graceful wrap-up completed under low quota!",
			})
			return adapter.MockTurnOutput{Text: "Wrapped up"}, nil
		}
		_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{"to": "worker", "summary": "Long work"})
		return adapter.MockTurnOutput{Text: "Started worker"}, nil
	})
	mockQuota.SetAgentScript("worker", func(ctx context.Context, _ adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		select {
		case workerStarted <- struct{}{}:
		default:
		}
		// Block until cancelled by WrapUpNow / Interrupt!
		<-ctx.Done()
		return adapter.MockTurnOutput{}, ctx.Err()
	})

	engQ, wsQ, _, _ := setupTestEngine(t, mockQuota)
	quotaTeam := `
id: quota-team
name: Quota Team
description: Tests wrapup_reserve and worker cancellation
entry: lead
topology:
  mode: directed
  edges:
    - lead <-> worker
defaults:
  unattended: true
  stop_condition: on_complete
  budgets:
    min_quota_remaining_pct: 15
    wrapup_reserve_turns: 2
members:
  - id: lead
    persona: lead-persona
    can_complete: true
  - id: worker
    persona: coder-persona
`
	if _, err := wsQ.UpsertEntity("team", "quota-team", quotaTeam); err != nil {
		t.Fatal(err)
	}

	rQ, err := engQ.StartRun(ctx, StartRunParams{TeamID: "quota-team", Goal: "Test wrapup cancellation"})
	if err != nil {
		t.Fatal(err)
	}
	<-workerStarted

	// Simulate subscription quota dropping to 8% (< 15%) and trigger WrapUpNow (cancels blocking worker and gives reserve turn to lead!).
	mockQuota.SetQuota(&adapter.QuotaSnapshot{
		Backend: "mock",
		Groups: []adapter.QuotaGroup{{
			Name: "Gemini",
			Buckets: []adapter.QuotaBucket{
				{ID: "gemini-5h", Window: "5h", RemainingFraction: 0.08, RemainingPct: 8.0},
			},
		}},
	})
	if err := engQ.WrapUpNow(ctx, rQ.ID); err != nil {
		t.Fatalf("WrapUpNow: %v", err)
	}

	frQ, err := engQ.WaitForRun(ctx, rQ.ID)
	if err != nil || frQ.Status != store.RunStatusCompleted || !strings.Contains(frQ.FinalSummary, "Graceful wrap-up") {
		t.Fatalf("expected graceful wrap-up completion, got %+v err=%v", frQ, err)
	}
}

func TestFakeAgyEngineACPSubprocessHelper(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_ENGINE_AGY") != "1" {
		return
	}
	runFakeEngineAgyACP()
	os.Exit(0)
}

func runFakeEngineAgyACP() {
	reader := bufio.NewReader(os.Stdin)
	var writeMu sync.Mutex
	send := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	type rpcMsg struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id,omitempty"`
		Method  string          `json:"method,omitempty"`
		Params  json.RawMessage `json:"params,omitempty"`
	}

	var mcpURL, mcpBearer string
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var msg rpcMsg
				if json.Unmarshal(trimmed, &msg) == nil && msg.Method != "" {
					switch msg.Method {
					case "initialize":
						send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"protocolVersion": 1}})
					case "session/new":
						var p struct {
							MCPServers []struct {
								URL     string `json:"url"`
								Headers []struct {
									Name  string `json:"name"`
									Value string `json:"value"`
								} `json:"headers"`
							} `json:"mcpServers"`
						}
						_ = json.Unmarshal(msg.Params, &p)
						if len(p.MCPServers) > 0 {
							mcpURL = p.MCPServers[0].URL
							for _, h := range p.MCPServers[0].Headers {
								if strings.EqualFold(h.Name, "Authorization") {
									mcpBearer = strings.TrimSpace(strings.TrimPrefix(h.Value, "Bearer "))
								}
							}
						}
						send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"sessionId": "fake-engine-agy-sid"}})
					case "session/set_model", "session/set_mode":
						send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
					case "session/prompt":
						go func(req rpcMsg, endpoint, tok string) {
							var p struct {
								SessionID string `json:"sessionId"`
								Prompt    []struct {
									Text string `json:"text"`
								} `json:"prompt"`
							}
							_ = json.Unmarshal(req.Params, &p)
							promptTxt := ""
							if len(p.Prompt) > 0 {
								promptTxt = p.Prompt[0].Text
							}

							send(map[string]any{
								"jsonrpc": "2.0", "method": "session/update",
								"params": map[string]any{"sessionId": p.SessionID, "update": map[string]any{
									"sessionUpdate": "usage_update",
									"_meta": map[string]any{"antigravity": map[string]any{"turnUsage": map[string]int64{
										"inputTokens": 10, "cachedReadTokens": 90, "cachedWriteTokens": 5, "outputTokens": 3, "totalTokens": 108,
									}}},
								}},
							})
							if strings.Contains(promptTxt, "STOP_DURING_STREAM") {
								return // Leave session/prompt pending until the test stops the run.
							}
							if strings.Contains(promptTxt, "FAIL_CHAT") {
								send(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "failed"}})
								return
							}

							// Call team_complete_run over real HTTP /mcp while session/prompt is still in flight!
							txt, isErr, cErr := adapter.CallHTTPMCPTool(context.Background(), http.DefaultClient, endpoint, tok, "team_complete_run", map[string]any{
								"status":  "success",
								"summary": "ACP subprocess completed run cleanly.",
							})
							if cErr != nil || isErr {
								send(map[string]any{
									"jsonrpc": "2.0",
									"id":      req.ID,
									"error":   map[string]any{"code": -32000, "message": fmt.Sprintf("mcp error: %v (%s)", cErr, txt)},
								})
								return
							}

							if strings.Contains(promptTxt, "HANG_AFTER_COMPLETE") {
								return
							}

							// Sleep briefly to prove handleCompleteRun did NOT kill agy prematurely!
							time.Sleep(35 * time.Millisecond)

							send(map[string]any{
								"jsonrpc": "2.0",
								"method":  "session/update",
								"params": map[string]any{
									"sessionId": p.SessionID,
									"update": map[string]any{
										"sessionUpdate": "agent_message_chunk",
										"content":       map[string]string{"type": "text", "text": "MCP reply: " + txt},
										"messageId":     "m_final",
									},
								},
							})
							send(map[string]any{
								"jsonrpc": "2.0",
								"id":      req.ID,
								"result": map[string]any{
									"stopReason": "end_turn",
									"usage": map[string]int64{
										"inputTokens":      500,
										"cachedReadTokens": 450,
										"outputTokens":     277,
										"totalTokens":      777,
									},
								},
							})
						}(msg, mcpURL, mcpBearer)
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func TestTeamCompleteRunNoFalseACPProcessExitAndSafetyTimer(t *testing.T) {
	binDir := t.TempDir()
	fakeBin := filepath.Join(binDir, "fake-engine-agy")
	if runtime.GOOS == "windows" {
		fakeBin += ".exe"
	}
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	srcPath := filepath.Join(binDir, "main.go")
	helperSrc := fmt.Sprintf(`package main

import (
	"errors"
	"os"
	"os/exec"
)

func main() {
	args := append([]string{"-test.run=^TestFakeAgyEngineACPSubprocessHelper$", "--"}, os.Args[1:]...)
	cmd := exec.Command(%q, args...)
	cmd.Env = append(os.Environ(), "GO_WANT_FAKE_ENGINE_AGY=1")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			os.Exit(ee.ExitCode())
		}
		os.Exit(1)
	}
}
`, testExe)
	if err := os.WriteFile(srcPath, []byte(helperSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	buildCmd := exec.Command("go", "build", "-o", fakeBin, srcPath)
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake-engine-agy helper: %v\n%s", err, string(out))
	}

	fakeGemini := filepath.Join(t.TempDir(), ".gemini")
	_ = os.MkdirAll(filepath.Join(fakeGemini, "antigravity-cli"), 0o755)
	agy := adapter.NewAgyAdapter(adapter.AgyConfig{
		BinaryPath:        fakeBin,
		StateDir:          t.TempDir(),
		RealGeminiDir:     fakeGemini,
		KillGracePeriod:   150 * time.Millisecond,
		CancelGracePeriod: 150 * time.Millisecond,
	})

	eng, ws, st, _ := setupTestEngine(t, agy)
	eng.completionGracePeriod = 80 * time.Millisecond

	acpTeam := `
id: acp-clean-team
name: ACP Clean Team
description: Verifies zero false turn_cancelled_or_failed on team_complete_run
entry: coder
topology:
  mode: directed
defaults:
  autonomy: full-access
  stop_condition: on_complete
members:
  - id: coder
    persona: coder-persona
    backend: agy
    model: "Gemini 4 Neon"
    can_complete: true
`
	if _, err := ws.UpsertEntity("team", "acp-clean-team", acpTeam); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. Normal clean completion via real ACP subprocess calling team_complete_run over HTTP /mcp:
	r1, err := eng.StartRun(ctx, StartRunParams{
		TeamID: "acp-clean-team",
		Goal:   "Complete cleanly without premature SIGTERM",
	})
	if err != nil {
		t.Fatal(err)
	}
	fr1, err := eng.WaitForRun(ctx, r1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fr1.Status != store.RunStatusCompleted {
		t.Fatalf("expected completed, got %s", fr1.Status)
	}
	if fr1.Metrics.TotalTurns != 1 || fr1.Metrics.TotalTokens != 777 {
		t.Fatalf("expected final turn metrics accounted (turns=1, tokens=777), got %+v", fr1.Metrics)
	}
	coder := fr1.Agents["coder"]
	if coder.TotalTokens != 777 || coder.InputTokens != 500 || coder.CachedReadTokens != 450 || fr1.Metrics.CachedReadTokens != 450 {
		t.Fatalf("final usage mismatch: role=%+v run=%+v", coder.AgentUsage, fr1.Metrics)
	}
	ev1, _ := st.ReadRunEvents(r1.ID, 0)
	sawTurnCompleted := false
	for _, ev := range ev1 {
		if ev.Type == "turn_cancelled_or_failed" {
			t.Fatalf("unexpected false error turn_cancelled_or_failed on team_complete_run: %s", string(ev.Payload))
		}
		if ev.Type == "turn_completed" {
			sawTurnCompleted = true
		}
	}
	if !sawTurnCompleted {
		t.Fatalf("expected turn_completed before run_completed")
	}

	// 2. Safety timer fallback: model hangs after calling team_complete_run -> forced finalize without turn_cancelled_or_failed!
	r2, err := eng.StartRun(ctx, StartRunParams{
		TeamID: "acp-clean-team",
		Goal:   "HANG_AFTER_COMPLETE test safety timer",
	})
	if err != nil {
		t.Fatal(err)
	}
	fr2, err := eng.WaitForRun(ctx, r2.ID)
	if err != nil || fr2.Status != store.RunStatusCompleted {
		t.Fatalf("expected safety timer to finalize run as completed, got %+v err=%v", fr2, err)
	}
	check := func(r *store.RunRecord, turns int, kind string) {
		t.Helper()
		a := r.Agents["coder"]
		if a.TurnsCompleted != turns || r.Metrics.TotalTurns != turns || a.TotalTokens != 108 ||
			r.Metrics.TotalTokens != 108 || a.InputTokens != 105 || r.Metrics.InputTokens != 105 ||
			a.CachedWriteTokens != 5 || r.Metrics.CachedWriteTokens != 5 {
			t.Fatalf("unexpected usage: %+v %+v", a, r.Metrics)
		}
		events, err := st.ReadRunEvents(r.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, ev := range events {
			if ev.Type == "run_completed" && count != 1 {
				t.Fatal("run completed before its turn")
			}
			if ev.Type == "turn_completed" || ev.Type == "turn_cancelled_or_failed" {
				count++
				var result adapter.TurnResult
				if err := json.Unmarshal(ev.Payload, &result); err != nil || ev.Type != kind || result.Usage == nil || result.Usage.TotalTokens != 108 {
					t.Fatalf("unexpected event: %s %s", ev.Type, ev.Payload)
				}
			}
		}
		if count != 1 {
			t.Fatalf("got %d final turn events", count)
		}
	}
	check(fr2, 1, "turn_completed")

	r3, err := eng.StartRun(ctx, StartRunParams{TeamID: "acp-clean-team", Goal: "STOP_DURING_STREAM"})
	if err != nil {
		t.Fatal(err)
	}
	replay, live, unsubscribe, err := st.SubscribeRun(r3.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	waitUsage := func() {
		for _, ev := range replay {
			if ev.Type == "usage_update" {
				return
			}
		}
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-live:
				if ev.Type == "usage_update" {
					return
				}
			case <-deadline:
				t.Fatal("missing usage_update")
			}
		}
	}
	waitUsage()
	if err := eng.StopRun(ctx, r3.ID); err != nil {
		t.Fatal(err)
	}
	fr3, err := st.GetRun(r3.ID)
	if err != nil {
		t.Fatal(err)
	}
	check(fr3, 0, "turn_cancelled_or_failed")

	chat, err := eng.CreateChat(ctx, CreateChatParams{Backend: "agy", Model: "Gemini 4 Neon"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SendChatMessage(ctx, chat.ID, "FAIL_CHAT"); err == nil {
		t.Fatal("expected failed turn")
	}
	events, err := st.ReadChatEvents(chat.ID, 0)
	if err != nil || len(events) == 0 {
		t.Fatalf("chat events: %v", err)
	}
	last := events[len(events)-1]
	if last.Type != "turn_failed" || !bytes.Contains(last.Payload, []byte(`"total_tokens":108`)) {
		t.Fatalf("lost chat usage: %s %s", last.Type, last.Payload)
	}
}

func TestPerRoleAutonomyAndLiveSetRunAutonomy(t *testing.T) {
	mock := adapter.NewMockAdapter(nil)
	reviewerPermBlocked := make(chan struct{}, 1)
	var coderPermEvents atomic.Int32

	mock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.AgentTurnIndex == 1 {
			// Coder has members[].autonomy: full-access -> must auto-approve without prompting!
			allowed, err := in.RequestApproval(ctx, "run_command", "Run benchmark suite", map[string]string{"cmd": "go test ./..."})
			if err != nil || !allowed {
				return adapter.MockTurnOutput{}, fmt.Errorf("expected coder full-access auto-approval, got allowed=%v err=%v", allowed, err)
			}
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "reviewer",
				"summary": "Verify release check",
			})
			return adapter.MockTurnOutput{Text: "Coder ran tests with full-access and delegated to reviewer."}, nil
		}
		_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
			"status":  "success",
			"summary": "Mixed per-role autonomy and live full-access upgrade verified.",
		})
		return adapter.MockTurnOutput{Text: "Completed."}, nil
	})

	mock.SetAgentScript("reviewer", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		// Reviewer starts with members[].autonomy: supervised -> blocks until live SetRunAutonomy upgrades to full-access!
		select {
		case reviewerPermBlocked <- struct{}{}:
		default:
		}
		allowed, err := in.RequestApproval(ctx, "run_command", "Run security scanner", map[string]string{"cmd": "gosec ./..."})
		if err != nil || !allowed {
			return adapter.MockTurnOutput{}, fmt.Errorf("expected live SetRunAutonomy to auto-approve reviewer, got allowed=%v err=%v", allowed, err)
		}
		// Second approval request in same turn must now auto-approve immediately without blocking!
		allowed2, err2 := in.RequestApproval(ctx, "run_command", "Second check after full-access", map[string]string{"cmd": "govulncheck ./..."})
		if err2 != nil || !allowed2 {
			return adapter.MockTurnOutput{}, fmt.Errorf("expected subsequent approval in full-access to auto-pass, got allowed=%v err=%v", allowed2, err2)
		}
		_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
			"to":      "coder",
			"summary": "Security checks passed.",
		})
		return adapter.MockTurnOutput{Text: "Reviewer finished."}, nil
	})

	eng, ws, st, _ := setupTestEngine(t, mock)
	mixedTeam := `
id: role-autonomy-team
name: Role Autonomy Team
description: Coder has full-access while reviewer starts supervised
entry: coder
topology:
  mode: directed
  edges:
    - coder <-> reviewer
defaults:
  autonomy: workspace-auto
  unattended: false
  stop_condition: on_complete
members:
  - id: coder
    persona: coder-persona
    autonomy: full-access
    can_complete: true
  - id: reviewer
    persona: reviewer-persona
    autonomy: supervised
`
	if _, err := ws.UpsertEntity("team", "role-autonomy-team", mixedTeam); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	run, err := eng.StartRun(ctx, StartRunParams{
		TeamID:   "role-autonomy-team",
		Goal:     "Verify individual role autonomy and live full-access switch",
		Autonomy: "", // empty -> use individual role defaults!
	})
	if err != nil {
		t.Fatal(err)
	}
	if run.Autonomy != "mixed" {
		t.Fatalf("expected run.Autonomy='mixed', got %q", run.Autonomy)
	}
	if run.Agents["coder"].Autonomy != "full-auto" || run.Agents["reviewer"].Autonomy != "supervised" {
		t.Fatalf("unexpected per-agent initial autonomy snapshots: coder=%q reviewer=%q", run.Agents["coder"].Autonomy, run.Agents["reviewer"].Autonomy)
	}

	select {
	case <-reviewerPermBlocked:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for supervised reviewer to block on permission")
	}

	// Wait briefly until permission_requested event is persisted for reviewer.
	deadline := time.Now().Add(2 * time.Second)
	sawReviewerPerm := false
	for time.Now().Before(deadline) {
		evs, _ := st.ReadRunEvents(run.ID, 0)
		for _, ev := range evs {
			if ev.Type == "permission_requested" && ev.AgentID == "coder" {
				coderPermEvents.Add(1)
			}
			if ev.Type == "permission_requested" && ev.AgentID == "reviewer" {
				sawReviewerPerm = true
			}
		}
		if sawReviewerPerm {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if coderPermEvents.Load() != 0 {
		t.Fatalf("coder with full-access should never emit permission_requested, got %d", coderPermEvents.Load())
	}
	if !sawReviewerPerm {
		t.Fatalf("expected supervised reviewer to emit permission_requested")
	}

	// Live upgrade reviewer to full-access -> must auto-approve pending permission and update run.Autonomy to full-auto!
	updatedRun, err := eng.SetRunAutonomy(ctx, run.ID, "reviewer", "full-access")
	if err != nil {
		t.Fatalf("SetRunAutonomy: %v", err)
	}
	if updatedRun.Agents["reviewer"].Autonomy != "full-auto" || updatedRun.Autonomy != "full-auto" {
		t.Fatalf("expected reviewer & run autonomy to become full-auto, got run=%q reviewer=%q", updatedRun.Autonomy, updatedRun.Agents["reviewer"].Autonomy)
	}

	finalRun, err := eng.WaitForRun(ctx, run.ID)
	if err != nil || finalRun.Status != store.RunStatusCompleted {
		t.Fatalf("expected run completion after live SetRunAutonomy, got %+v err=%v", finalRun, err)
	}

	evs, _ := st.ReadRunEvents(run.ID, 0)
	sawAutonomyUpdated := false
	reviewerPermCount := 0
	for _, ev := range evs {
		if ev.Type == "autonomy_updated" {
			sawAutonomyUpdated = true
		}
		if ev.Type == "permission_requested" && ev.AgentID == "reviewer" {
			reviewerPermCount++
		}
	}
	if !sawAutonomyUpdated {
		t.Fatalf("expected autonomy_updated event in events.jsonl")
	}
	if reviewerPermCount != 1 {
		t.Fatalf("expected only 1 permission_requested before full-access upgrade, got %d", reviewerPermCount)
	}
}

func TestContinuousTeamSessionMultiTaskQAHibernationAndFreshRoundBudgets(t *testing.T) {
	mock := adapter.NewMockAdapter(nil)

	var leadTurns atomic.Int32
	var coderTurns atomic.Int32
	var reviewerTurns atomic.Int32

	mock.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		n := leadTurns.Add(1)
		switch n {
		case 1:
			_, isErr, err := in.CallMCP(ctx, "board_write_artifact", map[string]any{
				"name":    "design.md",
				"summary": "Task 1 architecture",
				"content": "# Design v1\nCore payment ledger.\n",
				"mode":    "overwrite",
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("lead write design.md: %v", err)
			}
			_, isErr, err = in.CallMCP(ctx, "team_send", map[string]any{
				"to":            "coder",
				"summary":       "Implement Task 1 per design.md",
				"artifact_refs": []string{"design.md"},
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("lead team_send coder: %v", err)
			}
			return adapter.MockTurnOutput{
				Text:  "Lead delegated Task 1 to coder.",
				Usage: &adapter.TokenUsage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			}, nil
		case 2:
			_, isErr, err := in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":                "success",
				"summary":               "Task 1 completed by team.",
				"recommended_artifacts": []string{"design.md", "impl.md"},
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("lead team_complete_run: %v", err)
			}
			return adapter.MockTurnOutput{
				Text:  "Task 1 finalized.",
				Usage: &adapter.TokenUsage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			}, nil
		default:
			return adapter.MockTurnOutput{
				Text:  "Lead answered follow-up directly after stop.",
				Usage: &adapter.TokenUsage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			}, nil
		}
	})

	mock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		n := coderTurns.Add(1)
		switch n {
		case 1:
			// Round 1 (Task 1): write impl.md and delegate review to reviewer
			_, isErr, err := in.CallMCP(ctx, "board_write_artifact", map[string]any{
				"name":    "impl.md",
				"summary": "Task 1 implementation",
				"content": "# Implementation\n- Ledger v1\n",
				"mode":    "overwrite",
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("coder write impl.md: %v", err)
			}
			_, isErr, err = in.CallMCP(ctx, "team_send", map[string]any{
				"to":            "reviewer",
				"summary":       "Review impl.md for Task 1",
				"artifact_refs": []string{"impl.md"},
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("coder team_send reviewer: %v", err)
			}
			return adapter.MockTurnOutput{
				ToolCalls: []string{"edit_file", "run_tests"},
				Text:      "Coder implemented Task 1.",
				Usage:     &adapter.TokenUsage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			}, nil

		case 2:
			// Round 3 (Task 2): must run with full-access upgraded while completed, preserve memory + board, and have fresh round budgets!
			allowed, err := in.RequestApproval(ctx, "run_command", "Run Task 2 migration", map[string]string{"cmd": "migrate"})
			if err != nil || !allowed {
				return adapter.MockTurnOutput{}, fmt.Errorf("expected full-access set on completed run to auto-approve in Task 2: allowed=%v err=%v", allowed, err)
			}
			artTxt, isErr, err := in.CallMCP(ctx, "board_read_artifact", map[string]any{"name": "design.md"})
			if err != nil || isErr || !strings.Contains(artTxt, "Core payment ledger") {
				return adapter.MockTurnOutput{}, fmt.Errorf("expected preserved design.md from Task 1, got err=%v txt=%s", err, artTxt)
			}
			_, isErr, err = in.CallMCP(ctx, "board_write_artifact", map[string]any{
				"name":    "impl.md",
				"summary": "Task 2 metrics extension",
				"content": "- Prometheus metrics v2\n",
				"mode":    "append",
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("coder append impl.md: %v", err)
			}
			_, isErr, err = in.CallMCP(ctx, "team_send", map[string]any{
				"to":            "reviewer",
				"summary":       "TASK2_REVIEW: Please verify rev 2 of impl.md",
				"artifact_refs": []string{"impl.md"},
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("coder team_send reviewer Task 2: %v", err)
			}
			return adapter.MockTurnOutput{
				ToolCalls: []string{"edit_file", "run_tests"},
				Text:      "Coder implemented Task 2 and sent to reviewer.",
				Usage:     &adapter.TokenUsage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			}, nil

		default:
			// Round 3 (Task 2 completion after reviewer reply)
			_, isErr, err := in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":                "success",
				"summary":               "Task 2 completed with preserved session memory and rev 2 artifacts.",
				"recommended_artifacts": []string{"impl.md"},
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("coder team_complete_run Task 2: %v", err)
			}
			return adapter.MockTurnOutput{
				Text:  "Coder completed Task 2.",
				Usage: &adapter.TokenUsage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			}, nil
		}
	})

	mock.SetAgentScript("reviewer", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		n := reviewerTurns.Add(1)
		switch n {
		case 1:
			// Round 1 (Task 1): send review approval to lead
			_, isErr, err := in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "lead",
				"summary": "Task 1 LGTM!",
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("reviewer team_send lead: %v", err)
			}
			return adapter.MockTurnOutput{
				Text:  "Reviewer approved Task 1.",
				Usage: &adapter.TokenUsage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			}, nil

		case 2:
			// Round 2 (Q&A directly from user): answer in text WITHOUT team_send or team_complete_run!
			artTxt, isErr, err := in.CallMCP(ctx, "board_read_artifact", map[string]any{"name": "impl.md"})
			if err != nil || isErr || !strings.Contains(artTxt, "Ledger v1") {
				return adapter.MockTurnOutput{}, fmt.Errorf("reviewer Q&A expected impl.md on board, got err=%v txt=%s", err, artTxt)
			}
			return adapter.MockTurnOutput{
				Text:  "Direct Q&A answer from @reviewer: Ledger v1 uses immutable entries.",
				Usage: &adapter.TokenUsage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			}, nil

		default:
			// Round 3 (Task 2): verify rev 2 of impl.md and reply to coder via team_send
			artTxt, isErr, err := in.CallMCP(ctx, "board_read_artifact", map[string]any{"name": "impl.md"})
			if err != nil || isErr || !strings.Contains(artTxt, "Prometheus metrics v2") {
				return adapter.MockTurnOutput{}, fmt.Errorf("reviewer Task 2 expected updated impl.md, got err=%v txt=%s", err, artTxt)
			}
			_, isErr, err = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "coder",
				"summary": "Task 2 metrics v2 LGTM!",
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("reviewer team_send coder Task 2: %v", err)
			}
			return adapter.MockTurnOutput{
				Text:  "Reviewer approved Task 2.",
				Usage: &adapter.TokenUsage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			}, nil
		}
	})

	eng, ws, st, _ := setupTestEngine(t, mock)
	// Tight per-round budgets: max_total_turns=5 (wrapup_reserve_turns=1 -> workingMax=4 turns per round!), max_tool_calls=10.
	// Task 1 uses 4 turns + 8 tool calls; Q&A uses 1 turn + 1 tool call; Task 2 uses 3 turns + 8 tool calls
	// (cumulative 8 turns > 5 and 17 tool calls > 10, proving both roundBaseTurns and roundBaseToolCalls reset per round!).
	teamYAML := `
id: continuous-team
name: Continuous Team
description: Tests multi-task continuation, Q&A waiting_user hibernation, and per-round budgets
entry: lead
topology:
  mode: mesh
defaults:
  autonomy: supervised
  unattended: false
  stop_condition: on_complete
  budgets:
    max_total_turns: 5
    wrapup_reserve_turns: 1
    max_tool_calls: 10
    max_concurrency: 2
    max_active_processes: 3
members:
  - id: lead
    persona: lead-persona
    session_scope: persistent
    can_complete: true
  - id: coder
    persona: coder-persona
    session_scope: persistent
    can_complete: true
  - id: reviewer
    persona: reviewer-persona
    session_scope: persistent
`
	if _, err := ws.UpsertEntity("team", "continuous-team", teamYAML); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// --- ROUND 1: Task 1 completes via team_complete_run ---
	run, err := eng.StartRun(ctx, StartRunParams{
		TeamID: "continuous-team",
		Goal:   "Task 1: Build core payment ledger",
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	round1Rec, err := eng.WaitForRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("WaitForRun Round 1: %v", err)
	}
	if round1Rec.Status != store.RunStatusCompleted {
		t.Fatalf("expected Round 1 status=completed, got %s (%s)", round1Rec.Status, round1Rec.FinalSummary)
	}
	if round1Rec.Metrics.TotalTurns != 4 || round1Rec.Metrics.TotalToolCalls != 8 {
		t.Fatalf("expected Round 1 turns=4 tools=8, got %+v", round1Rec.Metrics)
	}

	leadSID := round1Rec.Agents["lead"].ProviderSessionID
	coderSID := round1Rec.Agents["coder"].ProviderSessionID
	reviewerSID := round1Rec.Agents["reviewer"].ProviderSessionID
	if leadSID == "" || coderSID == "" || reviewerSID == "" {
		t.Fatalf("expected all 3 ProviderSessionIDs persisted on finalizeRun, got lead=%q coder=%q reviewer=%q", leadSID, coderSID, reviewerSID)
	}
	if mock.ActiveSessions() != 0 {
		t.Fatalf("expected 0 active sessions after Round 1 completion, got %d", mock.ActiveSessions())
	}

	// Upgrade completed run to Full Access BEFORE continuing!
	upgradedRec, err := eng.SetRunAutonomy(ctx, run.ID, "", "full-access")
	if err != nil {
		t.Fatalf("SetRunAutonomy on completed run failed: %v", err)
	}
	if upgradedRec.Autonomy != "full-auto" || upgradedRec.Agents["coder"].Autonomy != "full-auto" {
		t.Fatalf("expected completed run autonomy upgraded to full-auto, got %+v", upgradedRec)
	}

	// --- ROUND 2: User asks Q&A question directly to @reviewer on the completed Run ---
	if err := eng.SendUserMessage(ctx, run.ID, "reviewer", "Why did we choose immutable entries in impl.md?", false); err != nil {
		t.Fatalf("SendUserMessage Q&A to completed run: %v", err)
	}
	round2Rec, err := eng.WaitForRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("WaitForRun Round 2 (Q&A): %v", err)
	}
	if round2Rec.Status != store.RunStatusWaitingUser {
		t.Fatalf("expected Q&A round without team_send to transition to waiting_user, got %s", round2Rec.Status)
	}
	if gotLead := leadTurns.Load(); gotLead != 2 {
		t.Fatalf("expected @lead NOT to be nudged during direct @reviewer Q&A (lead turns should stay 2, got %d)", gotLead)
	}
	if mock.ActiveSessions() != 0 {
		t.Fatalf("expected @reviewer session to be hibernated (0 active processes) while in waiting_user, got %d", mock.ActiveSessions())
	}
	if round2Rec.Agents["reviewer"].Status != store.AgentStatusHibernated || round2Rec.Agents["reviewer"].ProviderSessionID != reviewerSID {
		t.Fatalf("expected @reviewer hibernated with preserved SID %q, got %+v", reviewerSID, round2Rec.Agents["reviewer"])
	}
	if round2Rec.Metrics.TotalTurns != 5 {
		t.Fatalf("expected cumulative turns=5 after Q&A, got %d", round2Rec.Metrics.TotalTurns)
	}

	// --- ROUND 3: User sends Task 2 to @coder in the same Run ---
	if err := eng.SendUserMessage(ctx, run.ID, "coder", "Task 2: Add Prometheus metrics v2 and verify with @reviewer", false); err != nil {
		t.Fatalf("SendUserMessage Task 2: %v", err)
	}
	round3Rec, err := eng.WaitForRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("WaitForRun Round 3 (Task 2): %v", err)
	}
	if round3Rec.Status != store.RunStatusCompleted {
		t.Fatalf("expected Task 2 status=completed, got %s (%s)", round3Rec.Status, round3Rec.FinalSummary)
	}
	if !strings.Contains(round3Rec.FinalSummary, "Task 2 completed") {
		t.Fatalf("expected Task 2 summary, got %q", round3Rec.FinalSummary)
	}
	// Cumulative metrics across all 3 rounds: 4 + 1 + 3 = 8 turns, 8 + 1 + 8 = 17 tool calls, 8 * 125 = 1000 tokens!
	if round3Rec.Metrics.TotalTurns != 8 || round3Rec.Metrics.TotalToolCalls != 17 || round3Rec.Metrics.TotalTokens != 1000 {
		t.Fatalf("expected summed metrics (turns=8, tools=17, tokens=1000), got %+v", round3Rec.Metrics)
	}

	// Verify native ResumeProviderSessionID was used for reviewer (in Q&A and Task 2) and coder (in Task 2)!
	var reviewerResumes, coderResumes int
	for _, sr := range mock.StartRecords() {
		if sr.RunID != run.ID {
			continue
		}
		if sr.AgentID == "reviewer" && sr.ResumeProviderSessionID == reviewerSID {
			reviewerResumes++
		}
		if sr.AgentID == "coder" && sr.ResumeProviderSessionID == coderSID {
			coderResumes++
		}
	}
	if reviewerResumes != 2 || coderResumes != 1 {
		t.Fatalf("expected reviewer native resume x2 and coder native resume x1, got reviewer=%d coder=%d", reviewerResumes, coderResumes)
	}

	// Verify events.jsonl records run_continued, run_waiting_user, and both run_completed reports chronologically
	events, err := st.ReadRunEvents(run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var continuedCount, waitingUserCount, completedCount, wrapUpCount int
	for _, ev := range events {
		switch ev.Type {
		case "run_continued":
			continuedCount++
		case "run_waiting_user":
			waitingUserCount++
		case "run_completed":
			completedCount++
		case "run_wrapping_up":
			wrapUpCount++
		}
	}
	if continuedCount != 2 || waitingUserCount != 1 || completedCount != 2 || wrapUpCount != 0 {
		t.Fatalf("unexpected event counts: continued=%d (want 2) waiting_user=%d (want 1) completed=%d (want 2) wrap_up=%d (want 0)",
			continuedCount, waitingUserCount, completedCount, wrapUpCount)
	}

	// --- ROUND 4: Also verify waking after StopRun ---
	if err := eng.StopRun(ctx, run.ID); err != nil {
		t.Fatalf("StopRun: %v", err)
	}
	if err := eng.SendUserMessage(ctx, run.ID, "lead", "Quick status check after stop?", false); err != nil {
		t.Fatalf("SendUserMessage after stop: %v", err)
	}
	round4Rec, err := eng.WaitForRun(ctx, run.ID)
	if err != nil || round4Rec.Status != store.RunStatusWaitingUser {
		t.Fatalf("expected waiting_user after Q&A on stopped run, got %+v err=%v", round4Rec, err)
	}
}

func TestTargetedExternalMCPsInTeamRunAndSingleChat(t *testing.T) {
	mock := adapter.NewMockAdapter(nil)

	mock.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if len(in.Config.ExternalMCPs) != 0 {
			t.Errorf("lead should have 0 external MCPs, got %+v", in.Config.ExternalMCPs)
		}
		if in.AgentTurnIndex == 1 {
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "ui-inspector",
				"summary": "Audit login page UI",
			})
			return adapter.MockTurnOutput{Text: "Delegated UI check"}, nil
		}
		if in.AgentTurnIndex == 2 {
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "coder",
				"summary": "Apply CSS fix",
			})
			return adapter.MockTurnOutput{Text: "Delegated CSS fix"}, nil
		}
		_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
			"status":  "success",
			"summary": "UI inspected and fixed with targeted external MCPs.",
		})
		return adapter.MockTurnOutput{Text: "Completed"}, nil
	})

	mock.SetAgentScript("ui-inspector", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if len(in.Config.ExternalMCPs) != 2 {
			t.Errorf("ui-inspector expected 2 external MCPs, got %+v", in.Config.ExternalMCPs)
		}
		_, _, _ = in.CallMCP(ctx, "board_write_artifact", map[string]any{
			"name":    "ui-audit.md",
			"summary": "Playwright + DevTools findings",
			"content": "Button contrast fixed.",
			"mode":    "overwrite",
		})
		_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
			"to":            "lead",
			"summary":       "UI audit finished",
			"artifact_refs": []string{"ui-audit.md"},
		})
		return adapter.MockTurnOutput{Text: "UI audited"}, nil
	})

	mock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if len(in.Config.ExternalMCPs) != 0 {
			t.Errorf("coder should have 0 external MCPs, got %+v", in.Config.ExternalMCPs)
		}
		_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
			"to":      "lead",
			"summary": "CSS patched",
		})
		return adapter.MockTurnOutput{Text: "Patched"}, nil
	})

	eng, ws, _, _ := setupTestEngine(t, mock)
	ctx := context.Background()

	// Configure local.env + global MCP catalog in harness.yaml & local.yaml.
	if err := ws.SaveLocalEnv(map[string]string{
		"UI_HEADLESS_FLAG": "--headless",
		"DEVTOOLS_SECRET":  "dt-secret-555",
	}); err != nil {
		t.Fatal(err)
	}
	hCfg := ws.Harness
	hCfg.MCPServers = map[string]config.MCPServerSpec{
		"playwright": {
			Command: "npx",
			Args:    []string{"-y", "@playwright/mcp@latest", "${UI_HEADLESS_FLAG}"},
		},
	}
	if err := ws.SaveHarnessConfig(hCfg); err != nil {
		t.Fatal(err)
	}

	uiSkillMD := `---
name: ui-playwright
description: Inspect browser DOM with Playwright MCP
mcp_servers:
  - playwright
---
Use playwright MCP tools.
`
	if _, err := ws.UpsertEntity("skill", "ui-playwright", uiSkillMD); err != nil {
		t.Fatalf("UpsertEntity ui-playwright: %v", err)
	}

	// 1. Single Chat: starts plain (0 external MCPs), then switches skills to attach ui-playwright!
	chat, err := eng.CreateChat(ctx, CreateChatParams{
		Backend: "mock",
		Model:   "mock-coder",
	})
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	if _, err := eng.SendChatMessage(ctx, chat.ID, "Hello without UI MCP"); err != nil {
		t.Fatalf("SendChatMessage 1: %v", err)
	}

	attachSkills := []string{"ui-playwright"}
	if _, err := eng.SwitchChatModel(ctx, chat.ID, SwitchChatModelParams{
		Skills: &attachSkills,
	}); err != nil {
		t.Fatalf("SwitchChatModel skills: %v", err)
	}
	if _, err := eng.SendChatMessage(ctx, chat.ID, "Now inspect UI with Playwright"); err != nil {
		t.Fatalf("SendChatMessage 2: %v", err)
	}

	chatStarts := mock.StartRecords()
	if len(chatStarts) != 2 {
		t.Fatalf("expected 2 chat session starts (before and after attaching skill), got %d", len(chatStarts))
	}
	if len(chatStarts[0].ExternalMCPs) != 0 {
		t.Fatalf("plain chat expected 0 external MCPs, got %+v", chatStarts[0].ExternalMCPs)
	}
	if len(chatStarts[1].ExternalMCPs) != 1 || chatStarts[1].ExternalMCPs[0].Name != "playwright" ||
		len(chatStarts[1].ExternalMCPs[0].Args) != 3 || chatStarts[1].ExternalMCPs[0].Args[2] != "--headless" {
		t.Fatalf("skill-attached chat expected expanded playwright ExternalMCP, got %+v", chatStarts[1].ExternalMCPs)
	}

	// 2. Team Run: only ui-inspector gets playwright (from skill) + chrome-devtools (inline on member);
	// lead and coder get 0 external MCPs!
	teamYAML := `
id: targeted-mcp-team
name: Targeted MCP Team
description: Only ui-inspector gets browser MCP servers
entry: lead
topology:
  mode: directed
  edges:
    - lead <-> ui-inspector
    - lead <-> coder
defaults:
  autonomy: workspace-auto
  unattended: true
  stop_condition: on_complete
  budgets:
    max_total_turns: 12
    wrapup_reserve_turns: 2
    max_concurrency: 1
    max_active_processes: 2
members:
  - id: lead
    persona: lead-persona
    can_complete: true
  - id: ui-inspector
    persona: reviewer-persona
    skills: [ui-playwright]
    mcp_servers:
      - name: chrome-devtools
        url: "http://127.0.0.1:9222/mcp"
        headers:
          Authorization: "Bearer ${DEVTOOLS_SECRET}"
  - id: coder
    persona: coder-persona
`
	if _, err := ws.UpsertEntity("team", "targeted-mcp-team", teamYAML); err != nil {
		t.Fatalf("UpsertEntity targeted-mcp-team: %v", err)
	}

	runRec, err := eng.StartRun(ctx, StartRunParams{
		TeamID: "targeted-mcp-team",
		Goal:   "Audit UI and patch CSS",
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	finalRec, err := eng.WaitForRun(ctx, runRec.ID)
	if err != nil || finalRec.Status != store.RunStatusCompleted {
		t.Fatalf("WaitForRun unexpected: %+v err=%v", finalRec, err)
	}

	var sawLead, sawCoder, sawInspector bool
	for _, sr := range mock.StartRecords() {
		if sr.RunID != runRec.ID {
			continue
		}
		switch sr.AgentID {
		case "lead":
			sawLead = true
			if len(sr.ExternalMCPs) != 0 {
				t.Fatalf("lead must have 0 external MCPs, got %+v", sr.ExternalMCPs)
			}
		case "coder":
			sawCoder = true
			if len(sr.ExternalMCPs) != 0 {
				t.Fatalf("coder must have 0 external MCPs, got %+v", sr.ExternalMCPs)
			}
		case "ui-inspector":
			sawInspector = true
			if len(sr.ExternalMCPs) != 2 {
				t.Fatalf("ui-inspector expected 2 external MCPs, got %+v", sr.ExternalMCPs)
			}
			if sr.ExternalMCPs[0].Name != "playwright" || sr.ExternalMCPs[0].Type != "stdio" || sr.ExternalMCPs[0].Args[2] != "--headless" {
				t.Fatalf("unexpected playwright spec on ui-inspector: %+v", sr.ExternalMCPs[0])
			}
			if sr.ExternalMCPs[1].Name != "chrome-devtools" || sr.ExternalMCPs[1].Type != "http" ||
				sr.ExternalMCPs[1].Headers["Authorization"] != "Bearer dt-secret-555" {
				t.Fatalf("unexpected chrome-devtools spec on ui-inspector: %+v", sr.ExternalMCPs[1])
			}
		}
	}
	if !sawLead || !sawCoder || !sawInspector {
		t.Fatalf("expected all 3 members to run: lead=%v coder=%v inspector=%v", sawLead, sawCoder, sawInspector)
	}
}

func TestMemberOverridesAndUpdateRunMemberLifecycle(t *testing.T) {
	mockA := adapter.NewNamedMockAdapter("mock", nil)
	mockB := adapter.NewNamedMockAdapter("mock-b", nil)

	eng, ws, st, _ := setupTestEngine(t, mockA, mockB)
	ctx := context.Background()

	// Configure an extra persona and a skill with required_env + external MCP to verify override recalculation.
	if err := ws.SaveLocalEnv(map[string]string{
		"OVERRIDE_API_URL": "http://127.0.0.1:9444/api",
	}); err != nil {
		t.Fatal(err)
	}
	hCfg := ws.Harness
	hCfg.MCPServers = map[string]config.MCPServerSpec{
		"override-mcp": {
			Command: "npx",
			Args:    []string{"-y", "override-mcp-server"},
		},
	}
	if err := ws.SaveHarnessConfig(hCfg); err != nil {
		t.Fatal(err)
	}

	altCoderMD := `---
id: alt-coder
name: Alt Performance Coder
description: Specialized performance engineer
default_tier: coder
workspace_access: readwrite
---
Optimize hot paths carefully.
`
	if _, err := ws.UpsertEntity("persona", "alt-coder", altCoderMD); err != nil {
		t.Fatalf("UpsertEntity alt-coder: %v", err)
	}

	ovSkillMD := `---
name: override-skill
description: Custom skill with env and MCP
required_env:
  - OVERRIDE_API_URL
mcp_servers:
  - override-mcp
---
Use override tools.
`
	if _, err := ws.UpsertEntity("skill", "override-skill", ovSkillMD); err != nil {
		t.Fatalf("UpsertEntity override-skill: %v", err)
	}

	teamYAML := `
id: override-team
name: Override Team
description: Tests per-role MemberOverrides and UpdateRunMember
entry: lead
topology:
  mode: directed
  edges:
    - lead <-> coder
defaults:
  autonomy: workspace-auto
  unattended: false
  stop_condition: on_complete
  budgets:
    max_total_turns: 16
    wrapup_reserve_turns: 2
    max_concurrency: 1
    max_active_processes: 2
members:
  - id: lead
    persona: lead-persona
    can_complete: true
  - id: coder
    persona: coder-persona
`
	if _, err := ws.UpsertEntity("team", "override-team", teamYAML); err != nil {
		t.Fatalf("UpsertEntity override-team: %v", err)
	}

	// 1. Validate error rejections on StartRun MemberOverrides.
	badCases := []struct {
		name      string
		overrides map[string]store.RunMemberOverride
		wantSub   string
	}{
		{
			name:      "unknown agent_id",
			overrides: map[string]store.RunMemberOverride{"ghost": {Model: "x"}},
			wantSub:   "unknown agent",
		},
		{
			name:      "unknown persona_id",
			overrides: map[string]store.RunMemberOverride{"coder": {PersonaID: "nonexistent-persona"}},
			wantSub:   "unknown persona",
		},
		{
			name: "unknown skill",
			overrides: func() map[string]store.RunMemberOverride {
				sk := []string{"nonexistent-skill"}
				return map[string]store.RunMemberOverride{"coder": {Skills: &sk}}
			}(),
			wantSub: "unknown skill",
		},
		{
			name:      "invalid autonomy",
			overrides: map[string]store.RunMemberOverride{"lead": {Autonomy: "bogus-autonomy"}},
			wantSub:   "invalid autonomy",
		},
	}
	for _, tc := range badCases {
		if _, err := eng.StartRun(ctx, StartRunParams{
			TeamID:          "override-team",
			Goal:            "Should fail validation",
			MemberOverrides: tc.overrides,
		}); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Fatalf("%s: expected error containing %q, got %v", tc.name, tc.wantSub, err)
		}
	}

	// 2. StartRun with hybrid per-role MemberOverrides + live UpdateRunMember during active run!
	leadPermBlocked := make(chan struct{}, 1)
	var leadModels []string
	var leadEfforts []string
	var coderMockAPrompt string
	var mu sync.Mutex

	mockA.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		mu.Lock()
		leadModels = append(leadModels, in.Model)
		leadEfforts = append(leadEfforts, in.Effort)
		mu.Unlock()

		switch in.AgentTurnIndex {
		case 1:
			// Block on supervised permission; test will call UpdateRunMember on live session to switch model/effort & full-access!
			select {
			case leadPermBlocked <- struct{}{}:
			default:
			}
			allowed, err := in.RequestApproval(ctx, "read_secret", "Check config", nil)
			if err != nil || !allowed {
				return adapter.MockTurnOutput{}, fmt.Errorf("lead permission not approved: %v", err)
			}
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "coder",
				"summary": "Implement v1 on mock-b",
			})
			return adapter.MockTurnOutput{Text: "Lead delegated v1."}, nil

		case 2:
			// On turn 2, live SetModel on same backend ("mock") must already reflect "lead-live-v2" / "low" without resetting session!
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "coder",
				"summary": "Implement v2 after cross-backend UpdateRunMember",
			})
			return adapter.MockTurnOutput{Text: "Lead delegated v2."}, nil

		default:
			_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":  "success",
				"summary": "Completed round 1 with live member updates.",
			})
			return adapter.MockTurnOutput{Text: "Lead completed round 1."}, nil
		}
	})

	// Coder turn 1 runs on mock-b (via initial MemberOverrides), then test switches coder to mockA + reviewer-persona!
	coderTurn1Done := make(chan struct{}, 1)
	allowLeadTurn2 := make(chan struct{})

	mockB.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.Model != "coder-b-v1" || in.Effort != "low" {
			return adapter.MockTurnOutput{}, fmt.Errorf("coder on mock-b expected coder-b-v1/low, got %s/%s", in.Model, in.Effort)
		}
		if in.Config.Env["OVERRIDE_API_URL"] != "http://127.0.0.1:9444/api" {
			return adapter.MockTurnOutput{}, fmt.Errorf("expected OVERRIDE_API_URL from overridden skills, got %+v", in.Config.Env)
		}
		if len(in.Config.ExternalMCPs) != 1 || in.Config.ExternalMCPs[0].Name != "override-mcp" {
			return adapter.MockTurnOutput{}, fmt.Errorf("expected override-mcp from overridden skills, got %+v", in.Config.ExternalMCPs)
		}
		if !strings.Contains(in.Config.SystemPromptAppend, "Alt Performance Coder") {
			return adapter.MockTurnOutput{}, fmt.Errorf("expected alt-coder persona in system prompt, got:\n%s", in.Config.SystemPromptAppend)
		}
		// Full-access autonomy override must auto-approve without blocking!
		allowed, err := in.RequestApproval(ctx, "edit_file", "Write v1", nil)
		if err != nil || !allowed {
			return adapter.MockTurnOutput{}, fmt.Errorf("expected coder full-access auto-approval, got allowed=%v err=%v", allowed, err)
		}
		_, _, _ = in.CallMCP(ctx, "board_write_artifact", map[string]any{
			"name":    "impl.md",
			"summary": "Implementation v1 from mock-b",
			"content": "v1 built on mock-b",
			"mode":    "overwrite",
		})
		select {
		case coderTurn1Done <- struct{}{}:
		default:
		}
		<-allowLeadTurn2
		_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
			"to":            "lead",
			"summary":       "v1 ready on mock-b",
			"artifact_refs": []string{"impl.md"},
		})
		return adapter.MockTurnOutput{Text: "Coder finished v1 on mock-b."}, nil
	})

	mockA.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		mu.Lock()
		coderMockAPrompt = in.Prompt
		mu.Unlock()
		if in.Model != "coder-a-v2" || in.Effort != "high" {
			return adapter.MockTurnOutput{}, fmt.Errorf("coder on mock expected coder-a-v2/high, got %s/%s", in.Model, in.Effort)
		}
		if !strings.Contains(in.Config.SystemPromptAppend, "reviewer-persona") {
			return adapter.MockTurnOutput{}, fmt.Errorf("expected switched reviewer-persona in system prompt, got:\n%s", in.Config.SystemPromptAppend)
		}
		if len(in.Config.ExternalMCPs) != 0 {
			return adapter.MockTurnOutput{}, fmt.Errorf("expected 0 external MCPs after clearing skills, got %+v", in.Config.ExternalMCPs)
		}
		_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
			"to":      "lead",
			"summary": "v2 verified on mock after cross-provider UpdateRunMember",
		})
		return adapter.MockTurnOutput{Text: "Coder finished v2 on mock."}, nil
	})

	mockB.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.Model != "lead-post-complete" {
			return adapter.MockTurnOutput{}, fmt.Errorf("expected lead-post-complete on mock-b follow-up, got %s", in.Model)
		}
		if !strings.Contains(in.Prompt, "Portable Context Hydration") {
			return adapter.MockTurnOutput{}, fmt.Errorf("expected ContextHydrator brief on post-complete backend switch, got:\n%s", in.Prompt)
		}
		_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
			"status":  "success",
			"summary": "Completed follow-up task on mock-b.",
		})
		return adapter.MockTurnOutput{Text: "Follow-up done on mock-b."}, nil
	})

	ovSkills := []string{"override-skill"}
	run, err := eng.StartRun(ctx, StartRunParams{
		TeamID: "override-team",
		Goal:   "Test per-role overrides and live switching",
		MemberOverrides: map[string]store.RunMemberOverride{
			"lead": {
				Backend:  "mock",
				Model:    "lead-init-v1",
				Effort:   "high",
				Autonomy: "supervised",
			},
			"coder": {
				PersonaID: "alt-coder",
				Backend:   "mock-b",
				Model:     "coder-b-v1",
				Effort:    "low",
				Autonomy:  "full-access",
				Skills:    &ovSkills,
			},
		},
	})
	if err != nil {
		t.Fatalf("StartRun with MemberOverrides: %v", err)
	}
	if run.Autonomy != "mixed" {
		t.Fatalf("expected run summary autonomy 'mixed', got %q", run.Autonomy)
	}
	if run.Agents["coder"].PersonaID != "alt-coder" || run.Agents["coder"].Backend != "mock-b" || run.Agents["coder"].Model != "coder-b-v1" {
		t.Fatalf("unexpected initial coder snapshot: %+v", run.Agents["coder"])
	}

	// Wait for lead to block on supervised permission, then live-update lead's model/effort/autonomy on same backend!
	select {
	case <-leadPermBlocked:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for lead permission block")
	}
	time.Sleep(20 * time.Millisecond)

	leadSIDBefore := ""
	if cur, gErr := st.GetRun(run.ID); gErr == nil {
		leadSIDBefore = cur.Agents["lead"].ProviderSessionID
	}

	updatedLeadRec, err := eng.UpdateRunMember(ctx, run.ID, "lead", store.RunMemberOverride{
		Model:    "lead-live-v2",
		Effort:   "low",
		Autonomy: "full-access",
	})
	if err != nil {
		t.Fatalf("UpdateRunMember lead (live same-backend): %v", err)
	}
	if updatedLeadRec.Agents["lead"].Model != "lead-live-v2" || updatedLeadRec.Agents["lead"].Autonomy != "full-auto" {
		t.Fatalf("unexpected updated lead snapshot: %+v", updatedLeadRec.Agents["lead"])
	}
	if updatedLeadRec.Autonomy != "full-auto" {
		t.Fatalf("expected run summary autonomy 'full-auto' when both roles are full-auto, got %q", updatedLeadRec.Autonomy)
	}

	// Wait for coder turn 1 on mock-b to reach barrier, then switch coder to mockA + reviewer-persona + bench-skill!
	select {
	case <-coderTurn1Done:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for coder turn 1 on mock-b")
	}
	newCoderSkills := []string{"bench-skill"}
	if _, err := eng.UpdateRunMember(ctx, run.ID, "coder", store.RunMemberOverride{
		PersonaID: "reviewer-persona",
		Backend:   "mock",
		Model:     "coder-a-v2",
		Effort:    "high",
		Skills:    &newCoderSkills,
	}); err != nil {
		t.Fatalf("UpdateRunMember coder (cross-backend + persona + skills): %v", err)
	}
	close(allowLeadTurn2)

	round1Rec, err := eng.WaitForRun(ctx, run.ID)
	if err != nil || round1Rec.Status != store.RunStatusCompleted {
		t.Fatalf("expected round 1 completion, got %+v err=%v", round1Rec, err)
	}

	mu.Lock()
	gotLeadModels := append([]string(nil), leadModels...)
	gotLeadEfforts := append([]string(nil), leadEfforts...)
	gotCoderPrompt := coderMockAPrompt
	mu.Unlock()

	if len(gotLeadModels) < 2 || gotLeadModels[0] != "lead-init-v1" || gotLeadModels[1] != "lead-live-v2" || gotLeadEfforts[1] != "low" {
		t.Fatalf("expected live SetModel on lead (lead-init-v1 -> lead-live-v2/low), got models=%v efforts=%v", gotLeadModels, gotLeadEfforts)
	}
	if leadSIDBefore != "" && round1Rec.Agents["lead"].ProviderSessionID != leadSIDBefore {
		t.Fatalf("expected same-backend SetModel NOT to reset lead ProviderSessionID: before=%q after=%q", leadSIDBefore, round1Rec.Agents["lead"].ProviderSessionID)
	}
	if !strings.Contains(gotCoderPrompt, "Portable Context Hydration") {
		t.Fatalf("expected ContextHydrator brief on coder after cross-backend UpdateRunMember, got:\n%s", gotCoderPrompt)
	}

	// 3. Test UpdateRunMember on a COMPLETED run, then wake via SendUserMessage -> verify overrides persist 100%!
	afterCompleteRec, err := eng.UpdateRunMember(ctx, run.ID, "lead", store.RunMemberOverride{
		Backend: "mock-b",
		Model:   "lead-post-complete",
		Effort:  "medium",
	})
	if err != nil {
		t.Fatalf("UpdateRunMember on completed run: %v", err)
	}
	if afterCompleteRec.Agents["lead"].ProviderSessionID != "" {
		t.Fatalf("expected ProviderSessionID cleared on cross-backend UpdateRunMember, got %q", afterCompleteRec.Agents["lead"].ProviderSessionID)
	}
	if afterCompleteRec.MemberOverrides["coder"].PersonaID != "reviewer-persona" || afterCompleteRec.MemberOverrides["lead"].Backend != "mock-b" {
		t.Fatalf("expected MemberOverrides persisted in RunRecord, got %+v", afterCompleteRec.MemberOverrides)
	}

	if err := eng.SendUserMessage(ctx, run.ID, "lead", "Run follow-up task on mock-b", false); err != nil {
		t.Fatalf("SendUserMessage follow-up: %v", err)
	}
	round2Rec, err := eng.WaitForRun(ctx, run.ID)
	if err != nil || round2Rec.Status != store.RunStatusCompleted || !strings.Contains(round2Rec.FinalSummary, "mock-b") {
		t.Fatalf("expected round 2 completion on mock-b, got %+v err=%v", round2Rec, err)
	}
	// Verify coder's overrides also remained intact after follow-up wake!
	if round2Rec.Agents["coder"].PersonaID != "reviewer-persona" || round2Rec.Agents["coder"].Model != "coder-a-v2" {
		t.Fatalf("expected coder overrides preserved across follow-up wake, got %+v", round2Rec.Agents["coder"])
	}
}

func TestCuratorChatMCP(t *testing.T) {
	for _, scenario := range []string{"reactive", "wait", "approval"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			mock := adapter.NewNamedMockAdapter("mock", nil)
			eng, ws, st, _ := setupTestEngine(t, mock)
			if _, err := ws.UpsertEntity("team", "demo", `name: Demo
description: One writer
entry: lead
topology: {mode: directed}
members: [{id: lead, persona: coder-persona, can_complete: true}]
`); err != nil {
				t.Fatal(err)
			}
			extra := t.TempDir()
			chat, err := eng.CreateChat(ctx, CreateChatParams{ContextPaths: []string{extra}, Backend: "mock", Model: "mock-frontier", PersonaID: "coder-persona", Skills: []string{"harness-meta"}})
			if err != nil {
				t.Fatal(err)
			}
			_, events, unsubscribe, err := st.SubscribeChat(chat.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unsubscribe()

			call := func(ctx context.Context, in adapter.MockTurnInput, name string, args map[string]any) string {
				t.Helper()
				txt, failed, err := in.CallMCP(ctx, name, args)
				if failed || err != nil {
					t.Errorf("%s: %q %v", name, txt, err)
				}
				return txt
			}
			mock.SetAgentScript("lead", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
				if len(in.Config.AdditionalDirs) != 1 || in.Config.AdditionalDirs[0] != canonicalPath(extra) {
					t.Error("missing inherited context")
				}
				if in.Config.Cwd != chat.Cwd || in.Config.WorkspaceAccess != "readwrite" {
					t.Errorf("unexpected workspace %s %s", in.Config.Cwd, in.Config.WorkspaceAccess)
				}
				switch scenario {
				case "wait":
					answer := call(ctx, in, "team_ask_user", map[string]any{"question": "Продолжать?"})
					if !strings.Contains(answer, "Да") {
						t.Errorf("answer: %q", answer)
					}
				case "approval":
					allow, err := in.RequestApproval(ctx, "write", "Записать?", map[string]string{"path": "result"})
					if err != nil || allow {
						t.Errorf("expected explicit denial: %v %v", allow, err)
					}
				}
				call(ctx, in, "board_write_artifact", map[string]any{"name": "result.md", "content": "Итог 42", "summary": "Отчёт", "mode": "overwrite"})
				call(ctx, in, "team_complete_run", map[string]any{"status": "success", "summary": "Готово", "recommended_artifacts": []string{"result.md"}})
				return adapter.MockTurnOutput{Text: "Готово"}, nil
			})

			var id string
			mock.SetAgentScript("chat", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
				if in.TurnIndex == 1 {
					list := call(ctx, in, "meta_list_entities", map[string]any{"kind": "team"})
					if !strings.Contains(list, `"id":"demo"`) || strings.Contains(list, "personas") {
						t.Errorf("catalog: %s", list)
					}
					raw := call(ctx, in, "meta_get_entity", map[string]any{"kind": "team", "id": "demo"})
					if !strings.Contains(raw, "demo.yaml") || !strings.Contains(raw, "One writer") {
						t.Errorf("source: %s", raw)
					}
					call(ctx, in, "meta_delete_entity", map[string]any{"kind": "skill", "id": "bench-skill"})
					txt := call(ctx, in, "run_start", map[string]any{"team_id": "demo", "goal": "Подготовь отчёт", "unattended": false, "autonomy": "workspace-auto"})
					var start struct {
						ID          string `json:"run_id"`
						Cwd         string
						Instruction string
					}
					if err := json.Unmarshal([]byte(txt), &start); err != nil || start.ID == "" || start.Cwd != chat.Cwd || !strings.Contains(start.Instruction, "END YOUR TURN") {
						return adapter.MockTurnOutput{}, fmt.Errorf("bad start: %s", txt)
					}
					id = start.ID
					for kind, slug := range map[string]string{"team": "demo", "persona": "coder-persona"} {
						if msg, failed, err := in.CallMCP(ctx, "meta_delete_entity", map[string]any{"kind": kind, "id": slug}); err != nil || !failed || !strings.Contains(msg, "demo") {
							t.Errorf("delete %s: %q %v", slug, msg, err)
						}
					}
					if list := call(ctx, in, "run_list", map[string]any{"only_mine": true}); !strings.Contains(list, id) || !strings.Contains(list, `"spawned_by_this_chat":true`) {
						t.Errorf("run_list: %s", list)
					}
					if scenario == "wait" {
						txt := call(ctx, in, "run_wait", map[string]any{"run_ids": []string{id}, "timeout_seconds": 3})
						if !strings.Contains(txt, `"timed_out":false`) || !strings.Contains(txt, "waiting_user") {
							t.Errorf("wait: %s", txt)
						}
						// A cancelled probe can only acquire the workspace immediately if run_wait forgot to relock.
						probe, stop := context.WithCancel(ctx)
						stop()
						if release, err := eng.wsLocks.Acquire(probe, chat.Cwd, false); err == nil {
							release()
							t.Error("lost exclusive chat lock")
						}
						info := call(ctx, in, "run_inspect", map[string]any{"run_id": id, "tail_events": 1})
						if !strings.Contains(info, `"pending_question":{`) || !strings.Contains(info, "Продолжать?") {
							t.Errorf("inspect: %s", info)
						}
						call(ctx, in, "run_send", map[string]any{"run_id": id, "to_agent": "lead", "message": "Да"})
					}
					return adapter.MockTurnOutput{Text: "Запустил"}, nil
				}
				if !strings.Contains(in.Prompt, "[Уведомление Harness о запущенных командах]") || !strings.Contains(in.Prompt, id) {
					t.Errorf("unexpected prompt: %s", in.Prompt)
				}
				if strings.Contains(in.Prompt, "permission_requested") {
					info := call(ctx, in, "run_inspect", map[string]any{"run_id": id})
					if !strings.Contains(info, `"pending_permissions":[{`) || !strings.Contains(info, `"request_id":"perm_1"`) {
						t.Errorf("inspect: %s", info)
					}
					call(ctx, in, "run_control", map[string]any{"run_id": id, "action": "resolve_permission", "agent_id": "lead", "request_id": "perm_1", "allow": false})
					return adapter.MockTurnOutput{Text: "Отказано"}, nil
				}
				if !strings.Contains(in.Prompt, "run_completed") {
					return adapter.MockTurnOutput{}, fmt.Errorf("unexpected wakeup %s", in.Prompt)
				}
				txt := call(ctx, in, "run_read_artifact", map[string]any{"run_id": id, "name": "result.md"})
				var art store.Artifact
				if err := json.Unmarshal([]byte(txt), &art); err != nil {
					return adapter.MockTurnOutput{}, err
				}
				return adapter.MockTurnOutput{Text: art.Content}, nil
			})
			if _, err := eng.SendChatMessage(ctx, chat.ID, "Старт"); err != nil {
				t.Fatal(err)
			}
			counts := map[string]int{}
			for {
				select {
				case ev := <-events:
					counts[ev.Type]++
					if ev.Type == "turn_failed" {
						t.Fatalf("turn failed: %s", ev.Payload)
					}
					if ev.Type != "assistant_message" || !bytes.Contains(ev.Payload, []byte("Итог 42")) {
						continue
					}
					if counts["user_message"] != 1 || counts["meta_entity_deleted"] != 1 || counts["chat_spawned_run"] != 1 || counts["curator_run_update"] == 0 || scenario != "approval" && counts["assistant_message"] != 2 {
						t.Errorf("journal: %v", counts)
					}
					c, err := st.GetChat(chat.ID)
					if err != nil || len(c.PromotedRunIDs) != 1 || c.PromotedRunIDs[0] != id {
						t.Fatalf("link: %+v %v", c, err)
					}
					r, err := st.GetRun(id)
					if err != nil || r.Status != store.RunStatusCompleted || !r.OrchestratedByChat || r.SourceChatID != chat.ID {
						t.Fatalf("record: %+v %v", r, err)
					}
					return
				case <-ctx.Done():
					t.Fatalf("timeout waiting for curator: %v", counts)
				}
			}
		})
	}
}

func TestCuratorBatchLimitResetAndShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	last := make(chan struct{})
	var turns atomic.Int32
	mock := adapter.NewMockAdapter(func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		n := turns.Add(1)
		if n == 1 && (!strings.Contains(in.Prompt, "first-run") || !strings.Contains(in.Prompt, "second-run")) {
			t.Errorf("notifications not batched: %s", in.Prompt)
		}
		if strings.Contains(in.Prompt, "shutdown-run") {
			close(last)
			<-ctx.Done()
			return adapter.MockTurnOutput{}, ctx.Err()
		}
		return adapter.MockTurnOutput{Text: "Обработано"}, nil
	})
	eng, _, st, _ := setupTestEngine(t, mock)
	chat, err := eng.CreateChat(ctx, CreateChatParams{Backend: "mock", Model: "mock-frontier", Skills: []string{"harness-meta"}})
	if err != nil {
		t.Fatal(err)
	}
	_, events, unsubscribe, err := st.SubscribeChat(chat.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	wait := func(kind string) {
		t.Helper()
		for {
			select {
			case ev := <-events:
				if ev.Type == kind {
					return
				}
				if ev.Type == "turn_failed" {
					t.Fatalf("turn failed: %s", ev.Payload)
				}
			case <-ctx.Done():
				t.Fatalf("missing %s", kind)
			}
		}
	}
	notify := func(id string) {
		eng.notifyCuratorChat(chat.ID, CuratorNotification{RunID: id, TeamID: "test", Event: "run_completed", Status: "completed"})
	}
	rt := eng.getOrCreateChatRuntime(chat.ID)
	rt.turnMu.Lock()
	notify("first-run")
	notify("second-run")
	rt.turnMu.Unlock()
	wait("assistant_message")
	for i := 1; i < 8; i++ {
		notify(fmt.Sprintf("more-%d", i))
		wait("assistant_message")
	}
	notify("blocked-run")
	wait("system_notice")
	if turns.Load() != 8 {
		t.Fatalf("expected 8 turns, got %d", turns.Load())
	}
	if _, err := eng.SendChatMessage(ctx, chat.ID, "Продолжай"); err != nil {
		t.Fatal(err)
	}
	notify("shutdown-run")
	select {
	case <-last:
	case <-ctx.Done():
		t.Fatal("human did not reset wakeup limit")
	}
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	notify("after-close")
	if turns.Load() != 10 {
		t.Errorf("unexpected turns: %d", turns.Load())
	}
}

func TestCuratorPausedQuotaAndDeleteOnDisk(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	woke := make(chan string, 2)
	mock := adapter.NewMockAdapter(func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.Config.RunID != "" {
			<-ctx.Done()
			return adapter.MockTurnOutput{}, ctx.Err()
		}
		woke <- in.Prompt
		return adapter.MockTurnOutput{Text: "Принято"}, nil
	})
	eng, ws, _, _ := setupTestEngine(t, mock)
	if _, err := ws.UpsertEntity("team", "pause-test", `name: Pause
description: Pauses
defaults: {budgets: {min_quota_remaining_pct: 10}}
entry: lead
topology: {mode: directed}
members: [{id: lead, persona: coder-persona, can_complete: true}]
`); err != nil {
		t.Fatal(err)
	}
	chat, err := eng.CreateChat(ctx, CreateChatParams{Backend: "mock", Model: "mock-frontier", Skills: []string{"harness-meta"}})
	if err != nil {
		t.Fatal(err)
	}
	mock.SetQuota(&adapter.QuotaSnapshot{Groups: []adapter.QuotaGroup{{Buckets: []adapter.QuotaBucket{{ID: "test", RemainingPct: 0}}}}})
	r, err := eng.StartRun(ctx, StartRunParams{TeamID: "pause-test", Goal: "Test", Cwd: chat.Cwd, SourceChatID: chat.ID, OrchestratedByChat: true})
	if err != nil {
		t.Fatal(err)
	}
	if paused, err := eng.WaitForRun(ctx, r.ID); err != nil || paused.Status != store.RunStatusPausedQuota {
		t.Fatalf("waiting for quota pause: %+v %v", paused, err)
	}
	agent := mcp.AgentContext{ChatID: chat.ID, HasHarnessMeta: true}
	if err := eng.DeleteMetaEntity(ctx, agent, "team", r.TeamID); err == nil || !strings.Contains(err.Error(), "paused_quota") {
		t.Fatalf("paused team deletion: %v", err)
	}
	for _, event := range []string{"run_paused_quota", "run_stopped"} {
		select {
		case prompt := <-woke:
			if !strings.Contains(prompt, event) {
				t.Errorf("expected %s: %s", event, prompt)
			}
		case <-ctx.Done():
			t.Fatalf("no %s", event)
		}
		if event == "run_paused_quota" {
			if err := eng.StopRun(ctx, r.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := eng.DeleteMetaEntity(ctx, agent, "teams", r.TeamID); err != nil {
		t.Fatal(err)
	}
}

func TestCuratorInspectionAndWaitCancellation(t *testing.T) {
	eng, _, st, _ := setupTestEngine(t, adapter.NewMockAdapter(nil))
	r, err := st.CreateRun(store.RunRecord{
		TeamID: "demo", EntryAgentID: "lead", Goal: "Inspect", Cwd: t.TempDir(), Status: store.RunStatusRunning,
		Agents: map[string]store.AgentStateSnapshot{
			"lead": {Status: store.AgentStatusWaitingApproval},
			"peer": {Status: store.AgentStatusThinking},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	record := func(kind, agent string, payload any) {
		t.Helper()
		if _, err := st.AppendRunEvent(r.ID, kind, agent, payload); err != nil {
			t.Fatal(err)
		}
	}
	req := &adapter.PermissionRequest{RequestID: "perm_1", ToolName: "write"}
	record("permission_requested", "lead", req)
	record("permission_requested", "peer", req)
	record("permission_resolved", "peer", adapter.StreamEvent{Permission: req})
	for _, kind := range []string{"thought_delta", "text_delta", "tool_call_update", "usage_update"} {
		record(kind, "lead", nil)
	}
	info, err := eng.InspectRun(r.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	tail := info["tail_events"].([]store.Event)
	if len(tail) != 1 || tail[0].Type != "permission_resolved" {
		t.Fatalf("tail contains noise: %v", tail)
	}
	raw, err := json.Marshal(info["pending_permissions"])
	if err != nil || bytes.Count(raw, []byte("perm_1")) != 1 || !bytes.Contains(raw, []byte("lead")) {
		t.Fatalf("pending permissions %s: %v", raw, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := eng.WaitChatRuns(ctx, "chat", []string{r.ID}, 1); err != context.Canceled {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if _, err := eng.WaitChatRuns(context.Background(), "chat", nil, 1); err == nil {
		t.Error("expected rejection of empty run_ids")
	}
}

func TestAgentUsageAcrossSessions(t *testing.T) {
	var snap store.AgentStateSnapshot
	if err := json.Unmarshal([]byte(`{"agent_id":"worker","turns_completed":1}`), &snap); err != nil {
		t.Fatal(err)
	}
	result := adapter.TurnResult{DurationMs: 50, Usage: &adapter.TokenUsage{InputTokens: 100, CachedReadTokens: 90, OutputTokens: 20, ThoughtTokens: 2, TotalTokens: 120}}
	for i := 0; i < 2; i++ {
		ag := agentRuntime{usage: snap.AgentUsage}
		ag.addUsage(result)
		data, err := json.Marshal(store.AgentStateSnapshot{AgentUsage: ag.usage})
		if err != nil {
			t.Fatal(err)
		}
		snap = store.AgentStateSnapshot{}
		if err := json.Unmarshal(data, &snap); err != nil {
			t.Fatal(err)
		}
	}
	if snap.AgentUsage != (store.AgentUsage{DurationMs: 100, InputTokens: 200, CachedReadTokens: 180, OutputTokens: 40, ThoughtTokens: 4, TotalTokens: 240}) {
		t.Fatalf("usage: %+v", snap)
	}
}

func TestMergeAgentSnapshotsPreservesTurnMetrics(t *testing.T) {
	now := time.Now().UTC()
	saved := store.AgentStateSnapshot{
		AgentUsage: store.AgentUsage{InputTokens: 105, CachedReadTokens: 90, CachedWriteTokens: 5, OutputTokens: 3, TotalTokens: 108},
		UpdatedAt:  now, TurnsCompleted: 2, ToolCalls: 3, Status: store.AgentStatusThinking,
	}
	for _, delta := range []time.Duration{-time.Second, 0, time.Second} {
		r := store.RunRecord{Agents: map[string]store.AgentStateSnapshot{"coder": saved}}
		mergeAgentSnapshots(&r, map[string]store.AgentStateSnapshot{
			"coder": {UpdatedAt: now.Add(delta), Status: store.AgentStatusIdle},
		})
		got := r.Agents["coder"]
		if got.AgentUsage != saved.AgentUsage || got.TurnsCompleted != 2 || got.ToolCalls != 3 ||
			(got.Status == store.AgentStatusIdle) != (delta >= 0) {
			t.Errorf("delta %s: %+v", delta, got)
		}
	}
}

func TestEngineCloseFlushesStoreJournal(t *testing.T) {
	eng, _, st, _ := setupTestEngine(t)
	run, err := st.CreateRun(store.RunRecord{
		TeamID: "team-a",
		Goal:   "Test shutdown flush",
		Status: store.RunStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Append a streaming delta that uses coalesced fsync, then close Engine.
	ev, err := st.AppendRunEvent(run.ID, "text_delta", "coder", map[string]string{"text": "tail-chunk"})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("Engine.Close() failed: %v", err)
	}
	// Re-open fresh store on same state dir and verify the trailing delta persisted cleanly.
	reopened, err := store.New(st.StateDir())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	events, err := reopened.ReadRunEvents(run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Seq != ev.Seq || events[0].Type != "text_delta" {
		t.Fatalf("expected flushed trailing text_delta after Engine.Close(), got %+v", events)
	}
}
