package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/store"
)

// Build a real runtime without a scheduler goroutine. Tests drive each dispatch
// explicitly, so batching and ordering don't depend on the scheduler ticker.
func testRuntime(t testing.TB, n int, budgets config.TeamBudgets) (*runRuntime, *adapter.MockAdapter) {
	t.Helper()
	mock := adapter.NewMockAdapter(nil)
	e, ws, st, _ := setupTestEngine(t, mock)
	e.coalesceWindow = 0
	var team strings.Builder
	team.WriteString(`id: runtime
name: Runtime
description: Offline runtime fixture
entry: lead
topology:
  mode: mesh
members:
  - id: lead
    persona: lead-persona
    can_complete: true
`)
	for i := 1; i < n; i++ {
		fmt.Fprintf(&team, "  - id: worker%d\n    persona: reviewer-persona\n", i)
	}
	if _, err := ws.UpsertEntity("team", "runtime", team.String()); err != nil {
		t.Fatal(err)
	}
	cfg, ok := ws.GetTeam("runtime")
	if !ok {
		t.Fatal("runtime team not loaded")
	}
	rec, err := st.CreateRun(store.RunRecord{TeamID: cfg.ID, EntryAgentID: cfg.Entry, Cwd: t.TempDir(), ProfileSet: "mock-set"})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := e.buildRunRuntime(context.Background(), rec, cfg, budgets, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		rt.turnWg.Wait()
		rt.finalizeRun(store.RunStatusStopped, "cleanup", "", nil)
	})
	return rt, mock
}

func BenchmarkStepDispatch(b *testing.B) {
	for _, n := range []int{20, 30} {
		b.Run(fmt.Sprintf("Coalesce%d", n), func(b *testing.B) {
			rt, _ := testRuntime(b, n, config.TeamBudgets{})
			rt.engine.coalesceWindow = time.Hour
			now := time.Now()
			for _, id := range rt.memberOrder {
				rt.inboxes[id] = []queuedMessage{{Priority: "normal", QueuedAt: now}}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if rt.stepDispatch(context.Background()) {
					b.Fatal("unexpected exit")
				}
			}
			b.StopTimer()
			if countMessages(rt.inboxes) != n {
				b.Fatal("dispatched inside coalescing window")
			}
		})
	}
}

// One op includes durable enqueue, 24 worker turns and one coalesced lead
// turn consuming the automatic replies. No HTTP or provider latency.
func BenchmarkMessageFanout24(b *testing.B) {
	rt, _ := testRuntime(b, 25, config.TeamBudgets{MaxConcurrency: 4, MaxActiveProcesses: 25})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, id := range rt.memberOrder[1:] {
			if err := rt.handlePeerSend(rt.entryID, id, "review", nil); err != nil {
				b.Fatal(err)
			}
		}
		rt.stepDispatch(context.Background())
		rt.turnWg.Wait()
		if got := len(rt.inboxes[rt.entryID]); got != 24 {
			b.Fatalf("got %d replies", got)
		}
		rt.stepDispatch(context.Background())
		rt.turnWg.Wait()
		if rt.totalTurns != (i+1)*25 {
			b.Fatalf("unexpected total turns: %d", rt.totalTurns)
		}
	}
	b.StopTimer()
}

func BenchmarkListMembers25(b *testing.B) {
	rt, _ := testRuntime(b, 25, config.TeamBudgets{})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, _, err := rt.listMembersView(rt.entryID); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
}

func BenchmarkSyncAllAgents25(b *testing.B) {
	rt, _ := testRuntime(b, 25, config.TeamBudgets{})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rt.syncAllAgentsToStore()
	}
	b.StopTimer()
}

func BenchmarkHibernateCycle(b *testing.B) {
	rt, mock := testRuntime(b, 24, config.TeamBudgets{MaxActiveProcesses: 3})
	// Prime the cap. Each measured step rotates one mock session.
	for i := 0; i < b.N+3; i++ {
		if i == 3 {
			b.ResetTimer()
		}
		ag := rt.agents[rt.memberOrder[i%len(rt.memberOrder)]]
		if _, _, err := rt.prepareAgentSession(context.Background(), ag); err != nil {
			b.Fatal(err)
		}
		ag.lastIdleAt = time.Unix(int64(i), 0)
	}
	b.StopTimer()
	if mock.ActiveSessions() != 3 || mock.PeakActiveSessions() != 3 {
		b.Fatal("unexpected live session count")
	}
}

func BenchmarkWorkspaceLocker(b *testing.B) {
	locker := NewWorkspaceLocker()
	root := b.TempDir()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for i := 0; pb.Next(); i++ {
			release, err := locker.Acquire(context.Background(), root, i%4 != 0)
			if err != nil {
				b.Error(err)
				return
			}
			release()
		}
	})
}

func BenchmarkHydrateBrief(b *testing.B) {
	h := NewContextHydrator(12)
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("Events%d", n), func(b *testing.B) {
			events := make([]store.Event, n)
			for i := range events {
				switch i % 10 {
				case 0:
					events[i] = store.Event{Type: "message_queued", AgentID: "lead", Payload: []byte(`{"from":"lead","to":"worker","summary":"review"}`)}
				case 9:
					events[i] = store.Event{Type: "turn_completed", AgentID: "worker", Payload: []byte(`{"text":"review complete"}`)}
				default:
					events[i] = store.Event{Type: "text_delta", AgentID: "worker", Payload: []byte(`{"text":"chunk"}`)}
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if h.BuildHydratedBrief("reset", nil, events, "worker") == "" {
					b.Fatal("empty brief")
				}
			}
		})
	}
}

// Seed a valid journal before opening the first session. Only subsequent
// turns on that live session are timed, including their normal durable writes.
func BenchmarkLiveChat10k(b *testing.B) {
	mock := adapter.NewMockAdapter(nil)
	e, _, st, _ := setupTestEngine(b, mock)
	ctx := context.Background()
	chat, err := e.CreateChat(ctx, CreateChatParams{Backend: "mock", Model: "bench"})
	if err != nil {
		b.Fatal(err)
	}
	var events strings.Builder
	for i := 1; i <= 10000; i++ {
		fmt.Fprintf(&events, "{\"seq\":%d,\"type\":\"text_delta\",\"payload\":{\"text\":\"chunk\"}}\n", i)
	}
	if err := os.WriteFile(filepath.Join(st.ChatDir(chat.ID), "events.jsonl"), []byte(events.String()), 0o600); err != nil {
		b.Fatal(err)
	}
	if _, err := e.SendChatMessage(ctx, chat.ID, "warmup"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.SendChatMessage(ctx, chat.ID, "follow up"); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if len(mock.StartRecords()) != 1 {
		b.Fatal("session was not reused")
	}
}
