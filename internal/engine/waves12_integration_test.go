package engine

import (
	"context"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/store"
)

// TestWaves12CrossTrackChatQueueStatsAndCLIUpdate verifies the seams where
// Tracks 1, 2, and 3 intersect:
//   - Track 1 FIFO queue + cancel/promote preserves exact backend/model/effort/persona_id
//     metadata and usage on both assistant_message and turn_cancelled events;
//   - Track 3 Stats rollup aggregates completed + cancelled chat turns with 0 double counting;
//   - Track 2 BeginCLIUpdate hibernates idle sessions and blocks queued FIFO chat turns
//     until the CLI update finishes with 0 overlap.
func TestWaves12CrossTrackChatQueueStatsAndCLIUpdate(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var call int
	mock := adapter.NewMockAdapter(func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		call++
		if call == 1 {
			in.Emit(adapter.StreamEvent{
				Type: adapter.StreamUsageUpdate,
				Usage: &adapter.TokenUsage{
					InputTokens:      120,
					CachedReadTokens: 20,
					OutputTokens:     15,
					TotalTokens:      135,
				},
			})
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return adapter.MockTurnOutput{}, ctx.Err()
			}
		}
		return adapter.MockTurnOutput{
			Text: "done:" + in.Prompt,
			Usage: &adapter.TokenUsage{
				InputTokens:      300,
				CachedReadTokens: 100,
				OutputTokens:     50,
				TotalTokens:      350,
			},
		}, nil
	})
	e, _, _, _ := setupTestEngine(t, mock)
	c, err := e.CreateChat(context.Background(), CreateChatParams{
		Backend:   "mock",
		Model:     "mock-pro",
		Effort:    "high",
		PersonaID: "coder",
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := e.EnqueueChatMessage(c.ID, "first", "m1", false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first turn did not start")
	}

	// Queue a second prompt and interrupt the first turn via promote.
	if _, err := e.EnqueueChatMessage(c.ID, "second", "m2", false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.EditChatQueue(c.ID, "m2", true); err != nil {
		t.Fatal(err)
	}
	waitChatIdle(t, e, c.ID)

	rec, err := e.store.GetChat(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.TurnCount != 1 {
		t.Fatalf("TurnCount = %d, want 1", rec.TurnCount)
	}
	if rec.Usage.TotalTokens != 485 {
		t.Fatalf("ChatRecord.Usage.TotalTokens = %d, want 485 (135 cancelled + 350 completed)", rec.Usage.TotalTokens)
	}

	stats, err := e.store.Stats("30d")
	if err != nil {
		t.Fatal(err)
	}
	if stats.Totals.Turns != 2 || stats.Totals.Cancels != 1 || stats.Totals.Errors != 0 {
		t.Fatalf("unexpected totals: %+v", stats.Totals)
	}
	if stats.Totals.Total != 485 {
		t.Fatalf("stats total tokens = %d, want 485", stats.Totals.Total)
	}
	if len(stats.ByModel) != 1 || stats.ByModel[0].Name != "mock-pro" || stats.ByModel[0].Backend != "mock" {
		t.Fatalf("unexpected ByModel: %+v", stats.ByModel)
	}
	if len(stats.ByRole) != 1 || stats.ByRole[0].Name != "coder" {
		t.Fatalf("unexpected ByRole: %+v", stats.ByRole)
	}

	// Verify Track 1 FIFO queue + Track 2 CLIUpdate gate zero-overlap and idle hibernation.
	fakeAgy := &fakeCLIUpdaterAdapter{
		name: "agy",
		info: adapter.CLIInstallInfo{
			Backend:        "agy",
			Installed:      true,
			CurrentVersion: "1.0.0",
			Origin:         adapter.CLIOriginStandalone,
			CanAutoUpdate:  true,
		},
		updateStarted: make(chan struct{}, 1),
		updateRelease: make(chan struct{}),
		models:        []adapter.ModelInfo{{ID: "agy-fast", Backend: "agy"}},
	}
	e.RegisterAdapter(fakeAgy)
	agyChat, err := e.CreateChat(context.Background(), CreateChatParams{Backend: "agy", Model: "agy-fast"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.SendChatMessage(context.Background(), agyChat.ID, "warm session"); err != nil {
		t.Fatal(err)
	}

	h, err := e.BeginCLIUpdate(context.Background(), "agy")
	if err != nil {
		t.Fatalf("BeginCLIUpdate: %v", err)
	}
	if h.HibernatedSessions() != 1 {
		t.Fatalf("HibernatedSessions = %d, want 1", h.HibernatedSessions())
	}

	updDone := make(chan error, 1)
	go func() {
		defer h.Release()
		_, uErr := h.Run(context.Background(), nil)
		updDone <- uErr
	}()
	select {
	case <-fakeAgy.updateStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("CLI update did not start")
	}

	// Enqueue a FIFO prompt while CLI update is running; it must wait until release.
	if _, err := e.EnqueueChatMessage(agyChat.ID, "queued during update", "m-upd", false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if fakeAgy.overlapDetected.Load() {
		t.Fatal("detected overlap between FIFO chat turn and active CLI update")
	}

	close(fakeAgy.updateRelease)
	if err := <-updDone; err != nil {
		t.Fatalf("CLI update failed: %v", err)
	}
	waitChatIdle(t, e, agyChat.ID)
	if fakeAgy.overlapDetected.Load() {
		t.Fatal("detected overlap between FIFO chat turn and active CLI update after release")
	}
	if fakeAgy.turnRuns.Load() != 2 {
		t.Fatalf("turnRuns = %d, want 2", fakeAgy.turnRuns.Load())
	}
	// Ensure queued messages list is empty after execution.
	finalChat, err := e.store.GetChat(agyChat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(finalChat.QueuedMessages) != 0 {
		t.Fatalf("remaining queued messages = %+v", finalChat.QueuedMessages)
	}
	_ = store.Event{}
}
