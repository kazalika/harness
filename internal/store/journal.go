package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const subscriberBufferSize = 256

type eventJournal struct {
	rotateBytes   *atomic.Int64
	state         RunCheckpoint
	archivedCount int64
	readOnly      bool
	writer        journalWriter
	mu            sync.Mutex
	filePath      string
	scope         string
	targetID      string
	nextSeq       int64
	index         journalIndex
	subs          map[uint64]chan Event
	nextSubID     uint64
	onPublish     func(Event)
}

func newEventJournal(filePath, scope, targetID string, onPublish func(Event)) *eventJournal {
	return &eventJournal{
		filePath:  filePath,
		scope:     scope,
		targetID:  targetID,
		nextSeq:   1,
		subs:      make(map[uint64]chan Event),
		onPublish: onPublish,
	}
}

// scanJournal only treats an incomplete JSON object at physical EOF as a
// torn write. A newline commits a record boundary even if the JSON is bad.
// A nil repair file makes snapshots read-only, including on first access.
func scanJournal(src io.Reader, offset int64, repair *os.File, visit func(Event, int64)) error {
	reader := bufio.NewReader(src)
	for {
		line, err := reader.ReadBytes('\n')
		eof := errors.Is(err, io.EOF)
		if err != nil && !eof {
			return fmt.Errorf("read at offset %d: %w", offset, err)
		}
		if len(line) == 0 {
			return nil
		}
		data := bytes.TrimSpace(line)
		if len(data) > 0 {
			var ev Event
			if err := json.Unmarshal(data, &ev); err != nil {
				if eof && data[0] == '{' && errors.Is(json.NewDecoder(bytes.NewReader(data)).Decode(new(json.RawMessage)), io.ErrUnexpectedEOF) {
					if repair == nil {
						return nil
					}
					if err := repair.Truncate(offset); err != nil {
						return fmt.Errorf("truncate at offset %d: %w", offset, err)
					}
					return repair.Sync()
				}
				return fmt.Errorf("invalid event at offset %d: %w", offset, err)
			}
			if ev.Seq <= 0 {
				return fmt.Errorf("invalid seq %d at offset %d", ev.Seq, offset)
			}
			visit(ev, offset)
		}
		if eof {
			if repair == nil {
				return nil
			}
			if _, err := repair.WriteAt([]byte{'\n'}, offset+int64(len(line))); err != nil {
				return fmt.Errorf("terminate final record: %w", err)
			}
			return repair.Sync()
		}
		offset += int64(len(line))
	}
}

func (j *eventJournal) initLocked() error { return j.loadLocked(true) }

func (j *eventJournal) loadLocked(repair bool) error {
	if j.writer.retired {
		return ErrNotFound
	}
	if j.writer.asyncErr != nil {
		return j.flushLocked()
	}
	if j.index.file != nil {
		info, err := os.Stat(j.filePath)
		if err != nil {
			return err
		}
		if j.index.matches(info) {
			if !repair || !j.readOnly {
				return nil
			}
		} else {
			if err := j.closeWriterLocked(); err != nil {
				return err
			}
			j.invalidateLocked()
		}
	}
	cp, err := j.loadCheckpoint()
	if err != nil {
		return err
	}
	var f, fix *os.File
	if repair {
		if err = os.MkdirAll(filepath.Dir(j.filePath), 0755); err != nil {
			return err
		}
		f, err = os.OpenFile(j.filePath, os.O_RDWR|os.O_CREATE, 0644)
		fix = f
	} else {
		f, err = os.Open(j.filePath)
	}
	var idx journalIndex
	if err == nil {
		var duplicates int
		err = scanJournal(f, 0, fix, func(ev Event, offset int64) {
			if ev.Seq <= cp.CheckpointSeq {
				duplicates++
				return
			}
			idx.add(ev, offset)
			if j.scope == "run" {
				cp.apply(ev)
			}
		})
		if err == nil && duplicates > 0 {
			last := cp.ArchivedSegments[len(cp.ArchivedSegments)-1]
			if idx.count != 0 || duplicates != last.EventCount {
				err = errors.New("unexpected checkpoint overlap")
			} else {
				err = j.verifyOverlap(f, last)
				if err == nil && repair {
					if err = f.Truncate(0); err == nil {
						err = f.Sync()
					}
				}
			}
		}
		if err == nil {
			idx.file, err = f.Stat()
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return fmt.Errorf("scan journal %s: %w", j.filePath, err)
		}
	} else if repair || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	j.archivedCount = 0
	for _, m := range cp.ArchivedSegments {
		j.archivedCount += int64(m.EventCount)
	}
	j.nextSeq = max(idx.maxSeq, cp.CheckpointSeq) + 1
	j.index, j.state, j.readOnly = idx, cp, !repair
	return nil
}

// A failed write or sync may still have persisted a whole event. Force
// recovery before reusing a sequence number and let readers replay the gap.
func (j *eventJournal) invalidateLocked() {
	j.index = journalIndex{}
	for id, ch := range j.subs {
		delete(j.subs, id)
		close(ch)
	}
}

func (j *eventJournal) append(eventType, agentID string, payload any) (Event, error) {
	var rawPayload json.RawMessage
	if payload != nil {
		switch p := payload.(type) {
		case json.RawMessage:
			rawPayload = append(json.RawMessage(nil), p...)
		case []byte:
			rawPayload = append(json.RawMessage(nil), p...)
		default:
			b, err := json.Marshal(payload)
			if err != nil {
				return Event{}, fmt.Errorf("marshal event payload: %w", err)
			}
			rawPayload = b
		}
	}

	j.mu.Lock()
	if err := j.initLocked(); err != nil {
		j.mu.Unlock()
		return Event{}, err
	}

	if j.nextSeq <= 0 {
		j.mu.Unlock()
		return Event{}, fmt.Errorf("journal %s: sequence exhausted", j.filePath)
	}
	ev := Event{
		Seq:       j.nextSeq,
		Timestamp: time.Now().UTC(),
		Scope:     j.scope,
		TargetID:  j.targetID,
		Type:      eventType,
		AgentID:   agentID,
		Payload:   rawPayload,
	}

	encoded, err := json.Marshal(ev)
	if err != nil {
		j.mu.Unlock()
		return Event{}, fmt.Errorf("marshal event: %w", err)
	}
	encoded = append(encoded, '\n')

	if err := j.persistLocked(ev, encoded); err != nil {
		j.mu.Unlock()
		return Event{}, err
	}
	j.nextSeq++
	if j.scope == "run" {
		j.state.apply(ev)
		// The append has committed. Never report it as failed because maintenance
		// failed: a caller retry would enqueue the same message twice.
		if err := j.rotateLocked(); err != nil {
			log.Printf("rotate journal %s: %v", j.filePath, err)
		}
	}

	for id, ch := range j.subs {
		select {
		case ch <- ev:
		default:
			// Never send a later ID across a gap. Buffered events remain
			// readable before EOF, then EventSource resumes from disk.
			delete(j.subs, id)
			close(ch)
		}
	}
	onPublish := j.onPublish
	j.mu.Unlock()

	if onPublish != nil {
		onPublish(ev)
	}
	return ev, nil
}

func (j *eventJournal) readAfter(afterSeq int64) ([]Event, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.initLocked(); err != nil {
		return nil, err
	}
	return j.readAfterLocked(afterSeq)
}

func (j *eventJournal) readAfterLocked(afterSeq int64) ([]Event, error) {
	if err := j.flushLocked(); err != nil {
		return nil, err
	}
	return j.readRangeLocked(afterSeq, 0, 0)
}

func (j *eventJournal) subscribe(afterSeq int64) ([]Event, <-chan Event, func(), error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	if err := j.initLocked(); err != nil {
		return nil, nil, nil, err
	}
	if err := j.flushLocked(); err != nil {
		return nil, nil, nil, err
	}
	var replay []Event
	if afterSeq < j.nextSeq-1 {
		var err error
		replay, err = j.readAfterLocked(afterSeq)
		if err != nil {
			return nil, nil, nil, err
		}
	}

	j.nextSubID++
	subID := j.nextSubID
	ch := make(chan Event, subscriberBufferSize)
	j.subs[subID] = ch

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			j.mu.Lock()
			if existing, ok := j.subs[subID]; ok {
				delete(j.subs, subID)
				close(existing)
			}
			j.mu.Unlock()
		})
	}

	return replay, ch, cancel, nil
}
