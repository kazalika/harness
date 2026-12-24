package engine

import (
	"context"
	"errors"
	"sort"
	"sync"

	"harness/internal/store"
)

var ErrDraining = errors.New("Демон перезапускается для обновления, подождите несколько секунд")

type drainState struct {
	dispatch sync.RWMutex
	changes  sync.WaitGroup
	mu       sync.Mutex
	done     chan struct{}
	turns    map[*turnTicket]string
}

type turnTicket struct{ cancel context.CancelFunc }

// ReserveChat reserves a drain ticket for a chat operation.
func (e *Engine) ReserveChat(ctx context.Context, id string) (context.Context, func(), error) {
	return e.admit(ctx, id)
}

func (e *Engine) admit(ctx context.Context, name string) (context.Context, func(), error) {
	d := &e.drain
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done != nil {
		return ctx, nil, ErrDraining
	}
	if d.turns == nil {
		d.turns = make(map[*turnTicket]string)
	}
	ctx, cancel := context.WithCancel(ctx)
	t := &turnTicket{cancel}
	d.turns[t] = name
	return ctx, func() {
		cancel()
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.turns, t)
		if d.done != nil && len(d.turns) == 0 {
			close(d.done)
		}
	}, nil
}

func (e *Engine) ActiveTurns() []string {
	d := &e.drain
	d.mu.Lock()
	defer d.mu.Unlock()
	names := make([]string, 0, len(d.turns))
	for _, name := range d.turns {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (e *Engine) Draining() bool {
	d := &e.drain
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.done != nil
}

// Admission and the drain boundary share a lock so Wait cannot race with Add.
func (e *Engine) beginRunChange() bool {
	d := &e.drain
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done != nil {
		return false
	}
	d.changes.Add(1)
	return true
}

func (e *Engine) BeginDrain(forceNow bool) {
	d := &e.drain
	d.dispatch.Lock()
	defer d.dispatch.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done == nil {
		d.done = make(chan struct{})
		if len(d.turns) == 0 {
			close(d.done)
		}
	}
	if forceNow {
		for t := range d.turns {
			t.cancel()
		}
	}
}

func (e *Engine) WaitDrained(ctx context.Context) error {
	d := &e.drain
	d.mu.Lock()
	done := d.done
	d.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
	}
	d.changes.Wait()
	e.runsMu.Lock()
	ids := make([]string, 0, len(e.runs))
	for id := range e.runs {
		ids = append(ids, id)
	}
	e.runsMu.Unlock()
	for _, id := range ids {
		if _, err := e.pauseRunWithStatus(id, store.RunStatusPausedInterrupted, "upgrade"); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) AutoResumeAfterUpgrade(ctx context.Context) error {
	runs, err := e.store.ListRuns()
	if err != nil {
		return err
	}
	var failures []error
	chats, listErr := e.store.ListChats()
	if listErr != nil {
		failures = append(failures, listErr)
	}
	for _, chat := range chats {
		if len(chat.QueuedMessages) == 0 {
			continue
		}
		rt := e.getOrCreateChatRuntime(chat.ID)
		rt.queueMu.Lock()
		e.startChatExecutor(chat.ID, rt, false)
		rt.queueMu.Unlock()
	}
	for _, r := range runs {
		if r.AutoResumeOnBoot && r.Status == store.RunStatusPausedInterrupted {
			if _, err := e.ResumeRun(ctx, r.ID, ""); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}
