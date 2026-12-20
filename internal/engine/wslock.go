package engine

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
)

// WorkspaceLocker coordinates Readers-Writer locks keyed by canonical workspace directory path.
// Multiple readonly agents run concurrently in the same directory; readwrite agents acquire exclusive access.
type WorkspaceLocker struct {
	mu    sync.Mutex
	locks map[string]*pathRWLock
}

// NewWorkspaceLocker creates a new WorkspaceLocker.
func NewWorkspaceLocker() *WorkspaceLocker {
	return &WorkspaceLocker{
		locks: make(map[string]*pathRWLock),
	}
}

func canonicalPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if resolved, sErr := filepath.EvalSymlinks(abs); sErr == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func (l *WorkspaceLocker) getLock(key string) *pathRWLock {
	l.mu.Lock()
	defer l.mu.Unlock()
	pl, ok := l.locks[key]
	if !ok {
		pl = &pathRWLock{}
		l.locks[key] = pl
	}
	return pl
}

// Acquire locks cwd in shared (readonly == true) or exclusive (readonly == false) mode,
// respecting ctx cancellation while waiting. Returns an idempotent release function.
func (l *WorkspaceLocker) Acquire(ctx context.Context, cwd string, readonly bool) (func(), error) {
	if cwd == "" {
		return func() {}, nil
	}
	return l.getLock(canonicalPath(cwd)).acquire(ctx, readonly)
}

type lockWaiter struct {
	readonly bool
	ready    chan struct{}
}

type pathRWLock struct {
	mu           sync.Mutex
	activeWrite  bool
	activeReads  int
	waitingQueue []*lockWaiter
}

func (p *pathRWLock) hasWaitingWriterLocked() bool {
	for _, w := range p.waitingQueue {
		if !w.readonly {
			return true
		}
	}
	return false
}

func (p *pathRWLock) acquire(ctx context.Context, readonly bool) (func(), error) {
	p.mu.Lock()
	if readonly {
		if !p.activeWrite && !p.hasWaitingWriterLocked() {
			p.activeReads++
			p.mu.Unlock()
			return p.makeRelease(true), nil
		}
	} else {
		if !p.activeWrite && p.activeReads == 0 && len(p.waitingQueue) == 0 {
			p.activeWrite = true
			p.mu.Unlock()
			return p.makeRelease(false), nil
		}
	}

	waiter := &lockWaiter{
		readonly: readonly,
		ready:    make(chan struct{}),
	}
	p.waitingQueue = append(p.waitingQueue, waiter)
	p.mu.Unlock()

	select {
	case <-waiter.ready:
		return p.makeRelease(readonly), nil
	case <-ctx.Done():
		p.mu.Lock()
		// Check if lock was already granted right as ctx cancelled.
		select {
		case <-waiter.ready:
			p.mu.Unlock()
			p.release(readonly)
			return nil, ctx.Err()
		default:
			for i, w := range p.waitingQueue {
				if w == waiter {
					p.waitingQueue = append(p.waitingQueue[:i], p.waitingQueue[i+1:]...)
					break
				}
			}
			p.wakeNextLocked()
			p.mu.Unlock()
			return nil, ctx.Err()
		}
	}
}

func (p *pathRWLock) makeRelease(readonly bool) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.release(readonly)
		})
	}
}

func (p *pathRWLock) release(readonly bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if readonly {
		if p.activeReads > 0 {
			p.activeReads--
		}
	} else {
		p.activeWrite = false
	}
	p.wakeNextLocked()
}

func (p *pathRWLock) wakeNextLocked() {
	if p.activeWrite || len(p.waitingQueue) == 0 {
		return
	}
	first := p.waitingQueue[0]
	if !first.readonly {
		if p.activeReads == 0 {
			p.waitingQueue = p.waitingQueue[1:]
			p.activeWrite = true
			close(first.ready)
		}
		return
	}
	// Wake all consecutive leading readonly waiters together!
	for len(p.waitingQueue) > 0 && p.waitingQueue[0].readonly {
		r := p.waitingQueue[0]
		p.waitingQueue = p.waitingQueue[1:]
		p.activeReads++
		close(r.ready)
	}
}

// Resolve keys once, before sorting. Never re-resolve a key mid-acquisition.
func (l *WorkspaceLocker) acquireRoots(ctx context.Context, roots []string, readonly bool) (func(), error) {
	keys := make([]string, 0, len(roots))
	for _, p := range roots {
		if p != "" {
			keys = append(keys, canonicalPath(p))
		}
	}
	slices.Sort(keys)
	var releases []func()
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, key := range slices.Compact(keys) {
		unlock, err := l.getLock(key).acquire(ctx, readonly)
		if err != nil {
			release()
			return nil, err
		}
		releases = append(releases, unlock)
	}
	return release, nil
}
