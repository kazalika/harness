package store

import (
	"errors"
	"fmt"
	"os"
	"time"
)

const (
	deltaSyncInterval  = 100 * time.Millisecond
	journalIdleTimeout = 5 * time.Second
)

// All writer state, including callbacks, is serialized by eventJournal.mu.
// Each append writes a complete line to the kernel before publication. Only
// the three streaming event types below may return before fsync. Power loss
// can lose their unsynced suffix. Schedule sync from the FIRST dirty write,
// never postpone it on a busy stream (subject to lock and disk latency).
// Every other event, including unknown types, gets both a pre-write barrier
// and its own synchronous fsync before publication.
type journalWriter struct {
	file      *os.File
	flush     *time.Timer
	idle      *time.Timer
	lastWrite time.Time
	asyncErr  error
	retired   bool
}

func (j *eventJournal) flushLocked() error {
	w := &j.writer
	if w.asyncErr != nil {
		err := w.asyncErr
		w.asyncErr = nil
		return err
	}
	if w.flush == nil {
		return nil
	}
	w.flush.Stop()
	w.flush = nil
	if err := w.file.Sync(); err != nil {
		return j.failLocked(err)
	}
	return nil
}

func (j *eventJournal) closeFileLocked() error {
	w := &j.writer
	if w.file == nil {
		return nil
	}
	if w.flush != nil {
		w.flush.Stop()
		w.flush = nil
	}
	if w.idle != nil {
		w.idle.Stop()
		w.idle = nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

func (j *eventJournal) failLocked(cause error) error {
	j.invalidateLocked()
	return fmt.Errorf("persist journal %s: %w", j.filePath, errors.Join(cause, j.closeFileLocked()))
}

func (j *eventJournal) closeWriterLocked() error {
	if err := j.flushLocked(); err != nil {
		return err
	}
	if err := j.closeFileLocked(); err != nil {
		return j.failLocked(err)
	}
	return nil
}

func (j *eventJournal) scheduleSyncLocked() {
	w := &j.writer
	if w.flush != nil {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(deltaSyncInterval, func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		if w.flush == timer {
			w.asyncErr = j.flushLocked()
		}
	})
	w.flush = timer
}

func (j *eventJournal) openWriterLocked() error {
	w := &j.writer
	if w.file != nil {
		return nil
	}
	f, err := os.OpenFile(j.filePath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil || !j.index.matches(info) {
		return errors.Join(errors.New("journal changed on open"), err, f.Close())
	}
	w.file = f
	w.idle = time.AfterFunc(journalIdleTimeout, func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		if w.file != f {
			return
		}
		if remaining := journalIdleTimeout - time.Since(w.lastWrite); remaining > 0 {
			w.idle.Reset(remaining)
			return
		}
		w.asyncErr = j.closeWriterLocked()
	})
	return nil
}

func (j *eventJournal) persistLocked(ev Event, encoded []byte) error {
	delta := ev.Type == "thought_delta" || ev.Type == "text_delta" || ev.Type == "usage_update"
	if !delta {
		if err := j.flushLocked(); err != nil {
			return err
		}
	}
	if err := j.openWriterLocked(); err != nil {
		return j.failLocked(err)
	}
	f := j.writer.file
	offset := j.index.file.Size()
	if _, err := f.Write(encoded); err != nil {
		return j.failLocked(err)
	}
	if delta {
		j.scheduleSyncLocked()
	} else if err := f.Sync(); err != nil {
		return j.failLocked(err)
	}
	info, err := f.Stat()
	if err != nil {
		return j.failLocked(err)
	}
	if info.Size() != offset+int64(len(encoded)) {
		return j.failLocked(errors.New("unexpected size after append"))
	}
	j.writer.lastWrite = time.Now()
	j.index.file = info
	j.index.add(ev, offset)
	return nil
}

// Close flushes and releases all journal descriptors after producers stop.
// It is idempotent. Later operations may reopen the store's journals.
func (s *Store) Close() error {
	s.mu.Lock()
	journals := make([]*eventJournal, 0, len(s.runJournals)+len(s.chatJournals))
	for _, j := range s.runJournals {
		journals = append(journals, j)
	}
	for _, j := range s.chatJournals {
		journals = append(journals, j)
	}
	s.mu.Unlock()
	var err error
	for _, j := range journals {
		j.mu.Lock()
		err = errors.Join(err, j.closeWriterLocked())
		j.mu.Unlock()
	}
	return err
}

// Keep the retired journal in the map until RemoveAll returns. A stale
// reference must never append to an unlinked file or recreate the directory.
func (j *eventJournal) retire() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.closeWriterLocked(); err != nil {
		return err
	}
	j.writer.retired = true
	j.invalidateLocked()
	return nil
}
