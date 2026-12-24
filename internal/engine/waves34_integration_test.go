package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/mcp"
	"harness/internal/store"
)

// TestWaves34CrossTrackIntegration verifies the integrated seams between Track 1
// (paginated journal, gzip rotation, checkpointing, process reservation),
// Track 2 (atomic rename retry), and Track 3 (persistent topology, live add/remove,
// and scoped temporary MCP helpers).
func TestWaves34CrossTrackIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	mock := adapter.NewMockAdapter(nil)
	workerStarted := make(chan string, 1)
	workerStopped := make(chan struct{})
	helperDone := make(chan struct{})

	mock.SetAgentScript("lead", func(turn context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.AgentTurnIndex == 1 {
			if msg, bad, err := in.CallMCP(turn, "team_spawn_member", map[string]any{
				"role_id":      "temp_helper",
				"persona":      "reviewer-persona",
				"scope":        "temporary",
				"ttl_turns":    2,
				"initial_task": "quick check",
			}); bad || err != nil {
				t.Errorf("spawn temp_helper: %s %v", msg, err)
			}
		}
		return adapter.MockTurnOutput{Text: "lead ok"}, nil
	})
	mock.SetAgentScript("temp_helper", func(turn context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if msg, bad, err := in.CallMCP(turn, "team_send", map[string]string{
			"to":      "lead",
			"summary": "temp helper report",
		}); bad || err != nil {
			t.Errorf("temp_helper report: %s %v", msg, err)
		}
		close(helperDone)
		return adapter.MockTurnOutput{Text: "helper done"}, nil
	})
	mock.SetAgentScript("live_worker", func(turn context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		workerStarted <- in.Config.CoordinationMCP.BearerToken
		<-turn.Done()
		close(workerStopped)
		return adapter.MockTurnOutput{}, turn.Err()
	})

	eng, ws, st, runID := startDynamic(t, ctx, mock, dynamicYAML)
	st.SetJournalRotateBytes(16 << 10)

	// Wait for temporary MCP helper to finish and auto-retire.
	select {
	case <-helperDone:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for temp_helper: %v", ctx.Err())
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec, err := st.GetRun(runID)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Agents["temp_helper"].Status == store.AgentStatusRetired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("temp_helper did not retire, state=%+v", rec.Agents["temp_helper"])
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Live-add a permanent role, queue an extra message while it is mid-turn,
	// record an open question for it, then retire it and verify process accounting.
	added, err := eng.AddRunMember(ctx, runID, AddRunMemberParams{
		SpawnMemberArgs: mcp.SpawnMemberArgs{
			RoleID:      "live_worker",
			Persona:     "reviewer-persona",
			Scope:       store.MemberScopePermanent,
			InitialTask: "hold turn",
		},
	})
	if err != nil {
		t.Fatalf("AddRunMember: %v", err)
	}
	var workerTok string
	select {
	case workerTok = <-workerStarted:
	case <-ctx.Done():
		t.Fatalf("worker never started: %v", ctx.Err())
	}
	if _, err := st.AppendRunEvent(runID, "agent_asked_user", "live_worker", map[string]any{
		"question":   "need confirmation?",
		"unattended": false,
	}); err != nil {
		t.Fatal(err)
	}
	if err := eng.SendUserMessage(ctx, runID, "live_worker", "queued before retire", false); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	removed, err := eng.RemoveRunMember(ctx, runID, "live_worker", "scaled_down")
	if err != nil {
		t.Fatalf("RemoveRunMember: %v", err)
	}
	select {
	case <-workerStopped:
	default:
		t.Fatal("RemoveRunMember returned before active turn stopped")
	}
	if _, ok := eng.mcpSrv.LookupToken(workerTok); ok {
		t.Fatal("retired worker MCP token remained active")
	}
	if removed.TopologyRev <= added.TopologyRev {
		t.Fatalf("expected TopologyRev to advance, got %d <= %d", removed.TopologyRev, added.TopologyRev)
	}

	rt, err := eng.getActiveRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	starting, closing := rt.startingProcs, rt.closingProcs
	rt.mu.Unlock()
	if starting != 0 || closing != 0 {
		t.Fatalf("process reservation accounting leaked after retire: starting=%d closing=%d", starting, closing)
	}

	// Pause cleanly so we can generate 20k+ events across rotated segments and simulate crash recovery.
	if _, err := eng.PauseRun(ctx, runID); err != nil {
		t.Fatalf("PauseRun: %v", err)
	}
	// Verify pending question for removed member was cleared on member_removed.
	_, snapBeforeScale, err := st.RunPageSnapshot(runID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, pq := range snapBeforeScale.PendingQuestions {
		if pq.AgentID == "live_worker" {
			t.Fatalf("removed member question still pending: %+v", pq)
		}
	}

	for i := 0; i < 20000; i++ {
		if _, err := st.AppendRunEvent(runID, "text_delta", "lead", json.RawMessage(`{"text":"scale-chunk"}`)); err != nil {
			t.Fatalf("append event %d: %v", i, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Inspect checkpoint.json on disk: must carry real TopologyRev and archived gzip segments.
	cpBytes, err := os.ReadFile(filepath.Join(st.RunDir(runID), "checkpoint.json"))
	if err != nil {
		t.Fatalf("read checkpoint.json: %v", err)
	}
	var cp store.RunCheckpoint
	if err := json.Unmarshal(cpBytes, &cp); err != nil {
		t.Fatalf("unmarshal checkpoint.json: %v", err)
	}
	if cp.TopologyRev != removed.TopologyRev {
		t.Fatalf("checkpoint topology_rev=%d, want %d", cp.TopologyRev, removed.TopologyRev)
	}
	if len(cp.ArchivedSegments) < 2 {
		t.Fatalf("expected multi-segment rotation, got %d archived segments", len(cp.ArchivedSegments))
	}

	// Mutate static YAML and mark run as running to simulate an unclean daemon crash.
	if _, err := ws.UpsertEntity("team", "dynamic", strings.ReplaceAll(dynamicYAML, "lead\n", "other_lead\n")); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.New(st.StateDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	if _, err := reopened.MutateRun(runID, func(r *store.RunRecord) error {
		r.Status = store.RunStatusRunning
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	crashEng := &Engine{store: reopened}
	recovered, err := crashEng.ReconcileInterruptedRuns(ctx)
	if err != nil || len(recovered) != 1 {
		t.Fatalf("ReconcileInterruptedRuns: len=%d err=%v", len(recovered), err)
	}
	rec := recovered[0]
	if rec.Status != store.RunStatusPausedInterrupted || rec.TopologyRev != removed.TopologyRev {
		t.Fatalf("unexpected recovered run: status=%s topology_rev=%d", rec.Status, rec.TopologyRev)
	}
	if rec.Agents["live_worker"].Status != store.AgentStatusRetired || rec.Agents["temp_helper"].Status != store.AgentStatusRetired {
		t.Fatalf("retired statuses lost across crash recovery: live_worker=%s temp_helper=%s",
			rec.Agents["live_worker"].Status, rec.Agents["temp_helper"].Status)
	}
	boxes, err := ReconstructUndeliveredMessages(reopened, runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(boxes["live_worker"]) != 0 {
		t.Fatalf("returned messages resurrected for retired live_worker: %+v", boxes["live_worker"])
	}

	// Verify O(page) tail load and backwards cursor pagination across archived segments.
	_, tail, err := reopened.RunPageSnapshot(runID, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	if !tail.HasMore || len(tail.Events) != 500 || tail.TotalEvents < 20000 {
		t.Fatalf("unexpected tail page: len=%d total=%d has_more=%v", len(tail.Events), tail.TotalEvents, tail.HasMore)
	}
	prevPage, err := reopened.ReadRunEventsPage(runID, tail.OldestSeq, 300)
	if err != nil {
		t.Fatal(err)
	}
	if len(prevPage.Events) != 300 || prevPage.NewestSeq != tail.OldestSeq-1 || !prevPage.HasMore {
		t.Fatalf("unexpected prev page: len=%d newest=%d tail_oldest=%d has_more=%v",
			len(prevPage.Events), prevPage.NewestSeq, tail.OldestSeq, prevPage.HasMore)
	}
}
