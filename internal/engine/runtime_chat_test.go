package engine

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"harness/internal/adapter"
)

func TestRuntimeCancelChatBeforePrompt(t *testing.T) {
	for _, phase := range []string{"startup", "workspace"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			mock := adapter.NewMockAdapter(nil)
			e, _, _, _ := setupTestEngine(t, mock)
			chat, err := e.CreateChat(ctx, CreateChatParams{Backend: "mock", Model: "mock-fast"})
			if err != nil {
				t.Fatal(err)
			}
			gate := startingMock{mock, make(chan struct{}), make(chan struct{})}
			if phase == "startup" {
				e.RegisterAdapter(gate)
			} else {
				unlock, err := e.wsLocks.Acquire(ctx, chat.Cwd, false)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			}

			done := make(chan error, 1)
			go func() {
				_, err := e.SendChatMessage(ctx, chat.ID, "cancel me")
				done <- err
			}()
			if phase == "startup" {
				select {
				case <-gate.started:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			} else {
				lock := e.wsLocks.getLock(canonicalPath(chat.Cwd))
				for {
					lock.mu.Lock()
					waiting := len(lock.waitingQueue) > 0
					lock.mu.Unlock()
					if waiting {
						break
					}
					if err := ctx.Err(); err != nil {
						t.Fatal(err)
					}
					runtime.Gosched()
				}
			}
			if err := e.CancelChatTurn(ctx, chat.ID); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel during %s returned %v", phase, err)
			}
			if len(e.ActiveTurns()) != 0 {
				t.Fatal("leaked turn ticket")
			}
		})
	}
}

func TestRuntimeChatCancelScopedToTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	mock := adapter.NewMockAdapter(nil)
	e, _, _, _ := setupTestEngine(t, mock)
	chat, err := e.CreateChat(ctx, CreateChatParams{Backend: "mock", Model: "mock-fast"})
	if err != nil {
		t.Fatal(err)
	}
	rt := e.getOrCreateChatRuntime(chat.ID)
	var firstID uint64
	var stale context.CancelFunc
	mock.SetDefaultScript(func(turn context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		rt.mu.Lock()
		id, stop := rt.turnID, rt.cancelTurn
		rt.mu.Unlock()
		if in.TurnIndex == 1 {
			firstID, stale = id, stop
			if err := e.CancelChatTurn(ctx, chat.ID); err != nil {
				return adapter.MockTurnOutput{}, err
			}
			<-turn.Done()
		} else {
			if id == firstID || stale == nil {
				t.Fatal("missing distinct turn identity")
			}
			stale()
		}
		return adapter.MockTurnOutput{}, turn.Err()
	})
	if _, err := e.SendChatMessage(ctx, chat.ID, "first"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel first turn: %v", err)
	}
	if _, err := e.SendChatMessage(ctx, chat.ID, "second"); err != nil {
		t.Fatal(err)
	}
	if rt.cancelTurn != nil || len(mock.StartRecords()) != 1 {
		t.Fatal("stale cancel retained or session not reused")
	}
}

// Simulate a backend completing startup after cancellation was requested.
type lateChatAdapter struct {
	*adapter.MockAdapter
	cancel func() error
}

func (a lateChatAdapter) StartSession(ctx context.Context, cfg adapter.SessionConfig) (adapter.AgentSession, error) {
	if err := a.cancel(); err != nil {
		return nil, err
	}
	return a.MockAdapter.StartSession(context.WithoutCancel(ctx), cfg)
}

func TestRuntimeCancelLateChatSession(t *testing.T) {
	ctx := context.Background()
	mock := adapter.NewMockAdapter(nil)
	e, _, _, _ := setupTestEngine(t, mock)
	chat, err := e.CreateChat(ctx, CreateChatParams{Backend: "mock", Model: "mock-fast"})
	if err != nil {
		t.Fatal(err)
	}
	e.RegisterAdapter(lateChatAdapter{mock, func() error { return e.CancelChatTurn(ctx, chat.ID) }})
	if _, err := e.SendChatMessage(ctx, chat.ID, "cancel me"); !errors.Is(err, context.Canceled) {
		t.Fatalf("late session returned %v", err)
	}
	if live, _ := e.getOrCreateChatRuntime(chat.ID).getSession(); live != nil || mock.ActiveSessions() != 0 {
		t.Fatal("late session published or left open")
	}
}
