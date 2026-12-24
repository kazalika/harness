package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/store"
)

func queueChat(t *testing.T, e *Engine) *store.ChatRecord {
	t.Helper()
	c, err := e.CreateChat(context.Background(), CreateChatParams{Backend: "mock", Model: "mock-fast"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func waitChatIdle(t *testing.T, e *Engine, id string) {
	t.Helper()
	rt := e.getOrCreateChatRuntime(id)
	rt.queueMu.Lock()
	done := rt.executorDone
	rt.queueMu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("chat did not become idle")
		}
	}
}

func TestChatQueueHumanPriorityAndCoalescing(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var prompts []string
	mock := adapter.NewMockAdapter(func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		prompts = append(prompts, in.Prompt)
		if in.TurnIndex == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return adapter.MockTurnOutput{}, ctx.Err()
			}
		}
		return adapter.MockTurnOutput{Text: "ok"}, nil
	})
	e, _, _, _ := setupTestEngine(t, mock)
	c := queueChat(t, e)
	send := func(id, text string, interrupt bool) ChatMessageReceipt {
		t.Helper()
		out, err := e.EnqueueChatMessage(c.ID, text, id, interrupt)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	send("first", "start", false)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("not started")
	}
	e.notifyCuratorChat(c.ID, CuratorNotification{RunID: "first-run"})
	send("m2", "same", false)
	send("m3", "same", false)
	send("m4", "third", false)
	e.notifyCuratorChat(c.ID, CuratorNotification{RunID: "second-run"})
	if r := send("m3", "same", true); r.Position != 2 || len(r.QueuedMessages) != 3 {
		t.Fatalf("duplicate: %+v", r)
	}
	if r := send("first", "start", true); r.Status != "started" {
		t.Fatal(r)
	}
	close(release)
	waitChatIdle(t, e, c.ID)
	if len(prompts) != 5 || !slices.Equal(prompts[:4], []string{"start", "same", "same", "third"}) ||
		!strings.Contains(prompts[4], "first-run") || !strings.Contains(prompts[4], "second-run") {
		t.Fatalf("unexpected prompt order %q", prompts)
	}
	send("first", "start", false)
	waitChatIdle(t, e, c.ID)
	if len(prompts) != 5 {
		t.Fatal("retry after completion duplicated turn")
	}
}

func TestChatQueueCancelWaitRuns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mock := adapter.NewMockAdapter(nil)
	e, _, st, _ := setupTestEngine(t, mock)
	chat := queueChat(t, e)
	run, err := st.CreateRun(store.RunRecord{Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	mock.SetDefaultScript(func(_ context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		in.Emit(adapter.StreamEvent{Type: adapter.StreamToolCall, ToolName: "run_wait"})
		in.Emit(adapter.StreamEvent{Type: adapter.StreamUsageUpdate, Usage: &adapter.TokenUsage{TotalTokens: 91}})
		close(entered)
		// The MCP request is independent of the adapter context.
		_, err := e.WaitChatRuns(ctx, chat.ID, []string{run.ID}, 120)
		return adapter.MockTurnOutput{}, err
	})
	if _, err = e.EnqueueChatMessage(chat.ID, "wait", "w", false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	unlock, err := e.wsLocks.Acquire(ctx, chat.Cwd, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := e.CancelChatTurn(ctx, chat.ID); err != nil {
		t.Fatal(err)
	}
	waitChatIdle(t, e, chat.ID)
	rec, events, active, err := e.ChatSnapshot(chat.ID)
	if err != nil || active != "" || rec.TotalToolCalls != 1 || len(e.ActiveTurns()) != 0 {
		t.Fatalf("snapshot %v %s %v", rec, active, err)
	}
	var payload struct {
		Reason string
		Usage  adapter.TokenUsage
	}
	last := events[len(events)-1]
	if err := json.Unmarshal(last.Payload, &payload); err != nil || last.Type != "turn_cancelled" || payload.Reason != "user_cancelled" || payload.Usage.TotalTokens != 91 || ctx.Err() != nil {
		t.Fatalf("cancel: %s %s %v", last.Type, last.Payload, err)
	}
}

func TestChatQueueDrainRecovery(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	mock := adapter.NewMockAdapter(func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return adapter.MockTurnOutput{}, ctx.Err()
		}
		return adapter.MockTurnOutput{Text: "done"}, nil
	})
	e, ws, st, _ := setupTestEngine(t, mock)
	c := queueChat(t, e)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, id := range []string{"one", "two", "three"} {
		if _, err := e.EnqueueChatMessage(c.ID, id, id, false); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	e.BeginDrain(false)
	if _, err := e.EnqueueChatMessage(c.ID, "four", "", false); !errors.Is(err, ErrDraining) {
		t.Fatal(err)
	}
	close(release)
	if err := e.WaitDrained(ctx); err != nil {
		t.Fatal(err)
	}
	waitChatIdle(t, e, c.ID)
	rec, err := st.GetChat(c.ID)
	if err != nil || len(rec.QueuedMessages) != 2 || rec.QueuedMessages[0].Text != "two" {
		t.Fatal(rec, err)
	}
	var prompts []string
	next, err := New(Options{Workspace: ws, Store: st, Adapters: []adapter.BackendAdapter{adapter.NewMockAdapter(func(_ context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		prompts = append(prompts, in.Prompt)
		return adapter.MockTurnOutput{}, nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err = next.AutoResumeAfterUpgrade(ctx); err != nil {
		t.Fatal(err)
	}
	waitChatIdle(t, next, c.ID)
	if !slices.Equal(prompts, []string{"two", "three"}) {
		t.Fatal(prompts)
	}
}

func TestChatQueueConcurrentMutationsAndDrain(t *testing.T) {
	mock := adapter.NewMockAdapter(func(ctx context.Context, _ adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		<-ctx.Done()
		return adapter.MockTurnOutput{}, ctx.Err()
	})
	e, _, _, _ := setupTestEngine(t, mock)
	c := queueChat(t, e)
	for i := 0; i < 10; i++ {
		id := fmt.Sprint(i)
		if _, err := e.EnqueueChatMessage(c.ID, id, id, false); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			var err error
			switch i % 5 {
			case 0, 1:
				_, err = e.EditChatQueue(c.ID, fmt.Sprint(i/5+1), i%5 == 0)
			case 2:
				err = e.CancelChatTurn(context.Background(), c.ID)
			case 3:
				_, err = e.EnqueueChatMessage(c.ID, "new", fmt.Sprint(100+i), false)
			case 4:
				_, _, _, err = e.ChatSnapshot(c.ID)
			}
			if err != nil && !errors.Is(err, ErrDraining) && !errors.Is(err, store.ErrNotFound) {
				t.Error(err)
			}
		}(i)
	}
	wg.Add(1)
	go func() { defer wg.Done(); <-start; e.BeginDrain(true) }()
	close(start)
	wg.Wait()
	waitChatIdle(t, e, c.ID)
	rec, events, active, err := e.ChatSnapshot(c.ID)
	if err != nil || active != "" {
		t.Fatal(active, err)
	}
	balance := map[string]int{}
	for _, ev := range events {
		var p store.QueuedChatMessage
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			t.Fatal(err)
		}
		switch ev.Type {
		case "chat_message_queued":
			balance[p.MessageID]++
		case "chat_message_started", "chat_message_cancelled":
			balance[p.MessageID]--
		}
	}
	for _, m := range rec.QueuedMessages {
		balance[m.MessageID]--
	}
	for id, n := range balance {
		if n != 0 {
			t.Fatalf("message %s balance %d", id, n)
		}
	}
}

func TestChatQueueLimitAndDelete(t *testing.T) {
	entered := make(chan string, 2)
	mock := adapter.NewMockAdapter(func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		entered <- in.Prompt
		<-ctx.Done()
		return adapter.MockTurnOutput{}, ctx.Err()
	})
	e, _, st, _ := setupTestEngine(t, mock)
	c := queueChat(t, e)
	if _, err := e.EnqueueChatMessage(c.ID, "first", "first", false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("not started")
	}
	long := strings.Repeat("Данные ", 80) + "конец"
	for i := 0; i < chatQueueLimit; i++ {
		if _, err := e.EnqueueChatMessage(c.ID, long, fmt.Sprint(i), false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.EnqueueChatMessage(c.ID, "overflow", "extra", true); err == nil {
		t.Fatal("accepted full queue")
	}
	dup, err := e.EnqueueChatMessage(c.ID, long, "0", true)
	if err != nil || dup.Position != 1 || len(dup.QueuedMessages) != chatQueueLimit || dup.QueuedMessages[0].Text != long {
		t.Fatalf("invalid duplicate on full queue: position %d, %v", dup.Position, err)
	}
	if err := e.DeleteChat(c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetChat(c.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if len(entered) > 0 || len(e.ActiveTurns()) > 0 {
		t.Fatal("delete allowed another turn")
	}
}
