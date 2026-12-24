package engine

import (
	"context"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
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

type startupQuotaMock struct {
	*adapter.MockAdapter
	entered chan struct{}
}

func (m startupQuotaMock) QueryQuota(ctx context.Context) (*adapter.QuotaSnapshot, error) {
	close(m.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestRuntimeCloseDuringRunStartup(t *testing.T) {
	rt, mock := testRuntime(t, 2, config.TeamBudgets{})
	e := rt.engine
	gate := startupQuotaMock{mock, make(chan struct{})}
	e.RegisterAdapter(gate)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	started := make(chan error, 1)
	var run *store.RunRecord
	params := StartRunParams{TeamID: rt.team.ID, Goal: "closing", Cwd: t.TempDir()}
	go func() {
		var err error
		run, err = e.StartRun(ctx, params)
		started <- err
	}()
	select {
	case <-gate.entered:
	case err := <-started:
		t.Fatalf("start returned before quota check: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	e.RegisterAdapter(mock)
	closed := make(chan error, 1)
	go func() { closed <- e.Close() }()
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("close did not interrupt startup quota probe")
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		t.Fatal(err)
	}
	rec, err := e.store.GetRun(run.ID)
	if err != nil || rec.Status != store.RunStatusStopped {
		t.Fatalf("expected stopped run after close: %v, %v", rec, err)
	}
	if _, err := e.StartRun(ctx, params); err != ErrDraining {
		t.Errorf("start after close: %v", err)
	}
	if _, err := e.ResumeRun(ctx, run.ID, ""); err != ErrDraining {
		t.Errorf("resume after close: %v", err)
	}
	if err := e.SendUserMessage(ctx, run.ID, "", "wake", false); err != ErrDraining {
		t.Errorf("wake after close: %v", err)
	}
}
