package engine

import (
	"context"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/store"
)

func TestDrainAndResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	entered, release := make(chan struct{}, 2), make(chan struct{})
	mock := adapter.NewNamedMockAdapter("mock", func(c context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return adapter.MockTurnOutput{Text: "done"}, nil
		case <-c.Done():
			return adapter.MockTurnOutput{}, c.Err()
		}
	})
	e, ws, st, _ := setupTestEngine(t, mock)
	if _, err := ws.UpsertEntity("team", "demo", `id: demo
name: Demo
description: Drain
entry: lead
topology:
  mode: directed
members:
  - id: lead
    persona: lead-persona
    can_complete: true
`); err != nil {
		t.Fatal(err)
	}
	r, err := e.StartRun(ctx, StartRunParams{TeamID: "demo", Goal: "test"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	e.BeginDrain(false)
	if _, _, err := e.ReserveChat(ctx, "chat"); err != ErrDraining {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	defer stop()
	if e.WaitDrained(short) != context.DeadlineExceeded {
		t.Fatal("did not wait")
	}
	close(release)
	if err = e.WaitDrained(ctx); err != nil {
		t.Fatal(err)
	}
	r, err = st.GetRun(r.ID)
	if err != nil || !r.AutoResumeOnBoot || r.Status != store.RunStatusPausedInterrupted {
		t.Fatal(r, err)
	}
	next, err := New(Options{Workspace: ws, Store: st, Adapters: []adapter.BackendAdapter{mock}})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err = next.AutoResumeAfterUpgrade(ctx); err != nil {
		t.Fatal(err)
	}
	r, err = st.GetRun(r.ID)
	if err != nil || r.AutoResumeOnBoot || r.Status == store.RunStatusPausedInterrupted {
		t.Fatal(r, err)
	}
}
