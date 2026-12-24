package store

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"
)

type PendingPermission struct {
	Seq       int64           `json:"seq"`
	AgentID   string          `json:"agent_id"`
	RequestID string          `json:"request_id"`
	ToolName  string          `json:"tool_name"`
	Title     string          `json:"title"`
	Args      json.RawMessage `json:"args"`
	Timestamp time.Time       `json:"timestamp"`
}

type PendingQuestion struct {
	Seq       int64     `json:"seq"`
	AgentID   string    `json:"agent_id"`
	Question  string    `json:"question"`
	Timestamp time.Time `json:"timestamp"`
}

type ArchivedSegmentMeta struct {
	File       string       `json:"file"`
	MinSeq     int64        `json:"min_seq"`
	MaxSeq     int64        `json:"max_seq"`
	EventCount int          `json:"event_count"`
	SizeBytes  int64        `json:"size_bytes"`
	Gzipped    bool         `json:"gzipped"`
	Blocks     []checkpoint `json:"blocks"`
}

type RunCheckpoint struct {
	Version            int                          `json:"version"`
	RunID              string                       `json:"run_id"`
	CheckpointSeq      int64                        `json:"checkpoint_seq"`
	TopologyRev        int                          `json:"topology_rev"`
	UndeliveredInboxes map[string][]json.RawMessage `json:"undelivered_inboxes"`
	PendingPermissions []PendingPermission          `json:"pending_permissions"`
	PendingQuestions   []PendingQuestion            `json:"pending_questions"`
	MetricsSnapshot    RunMetrics                   `json:"metrics_snapshot"`
	ArchivedSegments   []ArchivedSegmentMeta        `json:"archived_segments"`
	CreatedAt          time.Time                    `json:"created_at"`
}

// SetJournalRotateBytes sets the run segment threshold. Zero restores the
// default and a negative value disables further rotation.
func (s *Store) SetJournalRotateBytes(n int64) { s.rotateBytes.Store(n) }

func segmentName(n int) string { return fmt.Sprintf("seg-%06d.jsonl.gz", n) }
func (j *eventJournal) archivePath(name string) string {
	return filepath.Join(filepath.Dir(j.filePath), "events-archive", name)
}

func (j *eventJournal) loadCheckpoint() (RunCheckpoint, error) {
	cp := RunCheckpoint{Version: 1, RunID: j.targetID, UndeliveredInboxes: map[string][]json.RawMessage{}, PendingPermissions: []PendingPermission{}, PendingQuestions: []PendingQuestion{}}
	if j.scope != "run" {
		return cp, nil
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(j.filePath), "checkpoint.json"))
	if errors.Is(err, os.ErrNotExist) {
		return cp, nil
	}
	if err != nil {
		return cp, err
	}
	if err = json.Unmarshal(data, &cp); err != nil {
		return cp, err
	}
	if cp.Version != 1 || cp.RunID != j.targetID || cp.UndeliveredInboxes == nil {
		return cp, errors.New("invalid run checkpoint")
	}
	var last int64
	for i, m := range cp.ArchivedSegments {
		if m.File != segmentName(i+1) || !m.Gzipped || m.MinSeq <= last || m.MaxSeq < m.MinSeq ||
			m.EventCount <= 0 || m.SizeBytes <= 0 || len(m.Blocks) != (m.EventCount-1)/checkpointStride+1 ||
			m.Blocks[0].Seq != m.MinSeq || m.Blocks[0].Offset != 0 {
			return cp, errors.New("invalid archive metadata")
		}
		for k, b := range m.Blocks {
			if b.Seq > m.MaxSeq || b.Offset >= m.SizeBytes || k > 0 && (b.Seq <= m.Blocks[k-1].Seq || b.Offset <= m.Blocks[k-1].Offset) {
				return cp, errors.New("invalid archive index")
			}
		}
		last = m.MaxSeq
	}
	if last != cp.CheckpointSeq {
		return cp, errors.New("invalid checkpoint cursor")
	}
	return cp, nil
}

// apply is shared by startup replay and live appends. Keep only outstanding
// requests and messages, independently of the visible page.
func (c *RunCheckpoint) apply(ev Event) {
	switch ev.Type {
	case "message_queued":
		var q struct {
			To string
			ID string `json:"message_id"`
		}
		if json.Unmarshal(ev.Payload, &q) == nil && q.ID != "" && q.To != "" {
			c.UndeliveredInboxes[q.To] = append(c.UndeliveredInboxes[q.To], slices.Clone(ev.Payload))
		}
	case "message_delivered":
		var d struct {
			IDs []string `json:"message_ids"`
		}
		if json.Unmarshal(ev.Payload, &d) == nil {
			for to, box := range c.UndeliveredInboxes {
				c.UndeliveredInboxes[to] = slices.DeleteFunc(box, func(raw json.RawMessage) bool {
					var q struct {
						ID string `json:"message_id"`
					}
					return json.Unmarshal(raw, &q) == nil && slices.Contains(d.IDs, q.ID)
				})
			}
		}
	case "run_wrapping_up":
		var p struct {
			Entry string `json:"discard_workers_except"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Entry != "" {
			for to := range c.UndeliveredInboxes {
				if to != p.Entry {
					delete(c.UndeliveredInboxes, to)
				}
			}
		}
	case "permission_requested":
		var p PendingPermission
		if json.Unmarshal(ev.Payload, &p) == nil && p.RequestID != "" {
			p.AgentID, p.Seq, p.Timestamp = ev.AgentID, ev.Seq, ev.Timestamp
			c.removePermission(ev.AgentID, p.RequestID)
			c.PendingPermissions = append(c.PendingPermissions, p)
		}
	case "permission_resolved":
		var p struct {
			ID         string `json:"request_id"`
			Permission PendingPermission
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			if p.ID == "" {
				p.ID = p.Permission.RequestID
			}
			if p.ID != "" {
				c.removePermission(ev.AgentID, p.ID)
			}
		}
	case "agent_asked_user":
		var p struct {
			Question   string
			Unattended bool
		}
		if json.Unmarshal(ev.Payload, &p) == nil && !p.Unattended && p.Question != "" {
			c.removeQuestion(ev.AgentID)
			c.PendingQuestions = append(c.PendingQuestions, PendingQuestion{ev.Seq, ev.AgentID, p.Question, ev.Timestamp})
		}
	case "user_message", "question_answered", "agent_question_answered":
		var target struct{ To string }
		if json.Unmarshal(ev.Payload, &target) == nil && target.To != "" {
			c.removeQuestion(target.To)
		} else {
			c.removeQuestion(ev.AgentID)
		}
	case "turn_completed", "turn_cancelled_or_failed", "turn_failed", "turn_cancelled", "member_removed":
		c.removeQuestion(ev.AgentID)
		c.removePermission(ev.AgentID, "")
	case "run_completed", "run_failed", "run_stopped", "run_interrupted_recovered", "run_paused", "run_continued":
		c.PendingPermissions = []PendingPermission{}
		c.PendingQuestions = []PendingQuestion{}
	}
}

func (c *RunCheckpoint) removeQuestion(agent string) {
	c.PendingQuestions = slices.DeleteFunc(c.PendingQuestions, func(q PendingQuestion) bool { return q.AgentID == agent })
}

func (c *RunCheckpoint) removePermission(agent, id string) {
	c.PendingPermissions = slices.DeleteFunc(c.PendingPermissions, func(p PendingPermission) bool { return p.AgentID == agent && (id == "" || p.RequestID == id) })
}

// RunUndeliveredInboxes returns the checkpoint plus the active tail, folded
// under the journal lock so rotation cannot race the recovery boundary.
func (s *Store) RunUndeliveredInboxes(id string) (map[string][]json.RawMessage, error) {
	if err := validateRecordID(id); err != nil {
		return nil, err
	}
	j := s.runJournal(id)
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.initLocked(); err != nil {
		return nil, err
	}
	if err := j.flushLocked(); err != nil {
		return nil, err
	}
	out := map[string][]json.RawMessage{}
	for to, box := range j.state.UndeliveredInboxes {
		for _, m := range box {
			out[to] = append(out[to], slices.Clone(m))
		}
	}
	return out, nil
}

// Never truncate the only good copy on a damaged or mismatched archive.
// This pass is only needed after a crash inside the rotation commit window.
func (j *eventJournal) verifyOverlap(active *os.File, m ArchivedSegmentMeta) error {
	f, err := os.Open(j.archivePath(m.File))
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer z.Close()
	if _, err = active.Seek(0, io.SeekStart); err != nil {
		return err
	}
	a, b := sha256.New(), sha256.New()
	if _, err = io.Copy(a, active); err != nil {
		return err
	}
	if _, err = io.Copy(b, z); err != nil {
		return err
	}
	if !bytes.Equal(a.Sum(nil), b.Sum(nil)) {
		return errors.New("active segment differs from committed archive")
	}
	return nil
}

// Each stride is an independent gzip member. Ordinary gzip readers concatenate
// them, while a page reader can seek directly to the relevant members.
func (j *eventJournal) archiveLocked(m *ArchivedSegmentMeta) error {
	src, err := os.Open(j.filePath)
	if err != nil {
		return err
	}
	defer src.Close()
	return writeFileAtomic(j.archivePath(m.File), 0600, func(dst *os.File) error {
		z, err := gzip.NewWriterLevel(dst, gzip.BestSpeed)
		if err != nil {
			return err
		}
		for i, p := range j.index.points {
			end := j.index.file.Size()
			if i+1 < len(j.index.points) {
				end = j.index.points[i+1].Offset
			}
			if i == 0 {
				p.Offset = 0
			}
			m.Blocks = append(m.Blocks, checkpoint{p.Seq, m.SizeBytes})
			z.Reset(dst)
			if _, err = io.CopyN(z, src, end-p.Offset); err != nil {
				return err
			}
			if err = z.Close(); err != nil {
				return err
			}
			if m.SizeBytes, err = dst.Seek(0, io.SeekCurrent); err != nil {
				return err
			}
		}
		return nil
	})
}

// The checkpoint is the commit point. Before it, the active file is
// authoritative (a staged archive can be overwritten). After it, a crash
// can leave a duplicate active file, detected on reopen by its seq range.
func (j *eventJournal) rotateLocked() error {
	if j.rotateBytes == nil || j.index.count == 0 || j.index.unordered {
		return nil
	}
	threshold := j.rotateBytes.Load()
	if threshold == 0 {
		threshold = 32 << 20
	}
	if threshold < 0 || j.index.file.Size() < threshold {
		return nil
	}
	if err := j.closeWriterLocked(); err != nil {
		return err
	}
	dir := filepath.Dir(j.filePath)
	var meta struct {
		Metrics     RunMetrics
		TopologyRev int `json:"topology_rev"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err == nil {
		err = json.Unmarshal(data, &meta)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cp := j.state
	cp.CreatedAt = time.Now().UTC()
	cp.CheckpointSeq = j.index.maxSeq
	cp.MetricsSnapshot, cp.TopologyRev = meta.Metrics, meta.TopologyRev
	m := ArchivedSegmentMeta{File: segmentName(len(cp.ArchivedSegments) + 1), MinSeq: j.index.points[0].Seq, MaxSeq: cp.CheckpointSeq, EventCount: int(j.index.count), Gzipped: true}
	if err = j.archiveLocked(&m); err != nil {
		return err
	}
	if err = syncJournalDir(filepath.Dir(j.archivePath(m.File))); err != nil {
		return err
	}
	cp.ArchivedSegments = append(cp.ArchivedSegments, m)
	if err = writeJSONAtomic(filepath.Join(dir, "checkpoint.json"), &cp, 0600); err != nil {
		return err
	}
	j.state = cp
	j.archivedCount += j.index.count
	j.index = journalIndex{}
	if err = syncJournalDir(dir); err != nil {
		return err
	}
	if err = writeBytesAtomic(j.filePath, nil, 0600); err != nil {
		return err
	}
	if err = syncJournalDir(dir); err != nil {
		return err
	}
	j.index.file, err = os.Stat(j.filePath)
	return err
}

// Persist rename ordering across power loss where directory fsync is available.
// Windows cannot FlushFileBuffers on a read-only directory handle.
func syncJournalDir(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
