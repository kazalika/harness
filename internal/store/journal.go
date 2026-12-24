package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const subscriberBufferSize = 256

type eventJournal struct {
	mu          sync.Mutex
	filePath    string
	scope       string
	targetID    string
	nextSeq     int64
	initialized bool
	subs        map[uint64]chan Event
	nextSubID   uint64
	onPublish   func(Event)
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

func (j *eventJournal) initLocked() error {
	if j.initialized {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(j.filePath), 0o755); err != nil {
		return fmt.Errorf("mkdir journal dir: %w", err)
	}

	f, err := os.OpenFile(j.filePath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return fmt.Errorf("open journal %s: %w", j.filePath, err)
	}
	defer f.Close()

	var maxSeq int64
	var validBytes int64
	reader := bufio.NewReader(f)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 {
				if bytes.HasSuffix(line, []byte("\n")) {
					validBytes += int64(len(line))
				}
			} else if bytes.HasSuffix(line, []byte("\n")) {
				var ev Event
				if uErr := json.Unmarshal(trimmed, &ev); uErr == nil && ev.Seq > 0 {
					if ev.Seq > maxSeq {
						maxSeq = ev.Seq
					}
					validBytes += int64(len(line))
				} else {
					// Truncate corrupted trailing line from an interrupted crash write.
					_ = f.Truncate(validBytes)
					_ = f.Sync()
					break
				}
			} else {
				// Partial trailing line without newline: check if valid JSON, otherwise truncate.
				var ev Event
				if uErr := json.Unmarshal(trimmed, &ev); uErr == nil && ev.Seq > 0 {
					if ev.Seq > maxSeq {
						maxSeq = ev.Seq
					}
					_, _ = f.Seek(0, io.SeekEnd)
					_, _ = f.Write([]byte("\n"))
					_ = f.Sync()
				} else {
					_ = f.Truncate(validBytes)
					_ = f.Sync()
				}
				break
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return fmt.Errorf("scan journal %s: %w", j.filePath, readErr)
		}
	}

	j.nextSeq = maxSeq + 1
	j.initialized = true
	return nil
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

	f, err := os.OpenFile(j.filePath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		j.mu.Unlock()
		return Event{}, fmt.Errorf("open journal for append %s: %w", j.filePath, err)
	}
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		j.mu.Unlock()
		return Event{}, fmt.Errorf("write journal %s: %w", j.filePath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		j.mu.Unlock()
		return Event{}, fmt.Errorf("fsync journal %s: %w", j.filePath, err)
	}
	if err := f.Close(); err != nil {
		j.mu.Unlock()
		return Event{}, fmt.Errorf("close journal %s: %w", j.filePath, err)
	}

	j.nextSeq++

	for _, ch := range j.subs {
		select {
		case ch <- ev:
		default:
			// Slow consumer: drop live push; client can recover via Last-Event-ID (ReadAfter).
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
	f, err := os.Open(j.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open journal %s: %w", j.filePath, err)
	}
	defer f.Close()

	var events []Event
	reader := bufio.NewReader(f)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var ev Event
				if err := json.Unmarshal(trimmed, &ev); err == nil {
					if ev.Seq > afterSeq {
						events = append(events, ev)
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, fmt.Errorf("read journal %s: %w", j.filePath, readErr)
		}
	}
	return events, nil
}

func (j *eventJournal) subscribe(afterSeq int64) ([]Event, <-chan Event, func(), error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	if err := j.initLocked(); err != nil {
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

func (j *eventJournal) closeAllSubscribers() {
	j.mu.Lock()
	defer j.mu.Unlock()
	for id, ch := range j.subs {
		delete(j.subs, id)
		close(ch)
	}
}
