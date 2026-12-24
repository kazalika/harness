package store

import (
	"cmp"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"slices"
	"sort"
)

// JournalPage cursors describe raw records, before HTTP delta compaction.
type JournalPage struct {
	Events             []Event             `json:"events"`
	OldestSeq          int64               `json:"oldest_seq"`
	NewestSeq          int64               `json:"newest_seq"`
	LastSeq            int64               `json:"last_seq"`
	TotalEvents        int64               `json:"total_events"`
	HasMore            bool                `json:"has_more"`
	PendingPermissions []PendingPermission `json:"pending_permissions"`
	PendingQuestions   []PendingQuestion   `json:"pending_questions"`
}

// RunPageSnapshot follows the record -> journal lock order of RunSnapshot.
// A negative limit requests metadata only. Zero requests a full export.
func (s *Store) RunPageSnapshot(id string, before int64, limit int) (*RunRecord, JournalPage, error) {
	var page JournalPage
	if err := validateRecordID(id); err != nil {
		return nil, page, err
	}
	unlock := s.lockRecord("run:" + id)
	defer unlock()
	rec, err := s.getRunUnlocked(id, false)
	if err != nil {
		return nil, page, err
	}
	page, err = s.ReadRunEventsPage(id, before, limit)
	if rec.Status.IsTerminal() {
		page.PendingPermissions = []PendingPermission{}
		page.PendingQuestions = []PendingQuestion{}
	}
	return rec, page, err
}

func (s *Store) ReadRunEventsPage(id string, before int64, limit int) (JournalPage, error) {
	p := JournalPage{Events: []Event{}}
	if err := validateRecordID(id); err != nil {
		return p, err
	}
	j := s.runJournal(id)
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.loadLocked(false); err != nil {
		return p, err
	}
	if err := j.flushLocked(); err != nil {
		return p, err
	}
	p.LastSeq = max(j.index.maxSeq, j.state.CheckpointSeq)
	p.TotalEvents = j.archivedCount + j.index.count
	p.PendingPermissions = slices.Clone(j.state.PendingPermissions)
	for i := range p.PendingPermissions {
		p.PendingPermissions[i].Args = slices.Clone(p.PendingPermissions[i].Args)
	}
	p.PendingQuestions = slices.Clone(j.state.PendingQuestions)
	if limit < 0 || p.TotalEvents == 0 {
		return p, nil
	}
	events, err := j.readRangeLocked(0, before, limit)
	if err != nil || len(events) == 0 {
		return p, err
	}
	p.Events = events
	p.OldestSeq, p.NewestSeq = events[0].Seq, events[len(events)-1].Seq
	if segs := j.state.ArchivedSegments; len(segs) > 0 {
		p.HasMore = p.OldestSeq > segs[0].MinSeq
	} else {
		p.HasMore = p.OldestSeq > j.index.minSeq
	}
	return p, nil
}

// Visit newest segments first, skipping those outside the cursor range.
// Reverse the chunks once instead of repeatedly prepending to a large export.
func (j *eventJournal) readRangeLocked(after, before int64, limit int) ([]Event, error) {
	segs := j.state.ArchivedSegments
	n := len(segs)
	if before > 0 {
		n = sort.Search(len(segs), func(i int) bool { return segs[i].MinSeq >= before })
	}
	var chunks [][]Event
	total := 0
	for i := n; i >= 0; i-- {
		path, points := j.filePath, j.index.points
		size := int64(0)
		archived := i < len(segs)
		if archived {
			m := segs[i]
			if m.MaxSeq <= after {
				break
			}
			path, points, size = j.archivePath(m.File), m.Blocks, m.SizeBytes
		} else {
			if j.index.file != nil {
				if j.index.count == 0 || j.index.maxSeq <= after {
					continue
				}
				size = j.index.file.Size()
			}
		}
		remaining := 0
		if limit > 0 {
			remaining = limit - total
		}
		events, err := readSegment(path, points, size, archived, after, before, remaining)
		if err != nil {
			return nil, err
		}
		if len(events) > 0 {
			chunks = append(chunks, events)
			total += len(events)
		}
		if limit > 0 && total >= limit {
			break
		}
	}
	if len(chunks) == 1 {
		return chunks[0], nil
	}
	events := make([]Event, 0, total)
	for i := len(chunks) - 1; i >= 0; i-- {
		events = append(events, chunks[i]...)
	}
	return events, nil
}

// Seek by record rank, not by subtracting limit from seq (imports can have
// gaps). The block containing the exclusive cursor may have no matches.
func readSegment(path string, points []checkpoint, size int64, archived bool, after, before int64, limit int) ([]Event, error) {
	start, end := int64(0), size
	if len(points) > 0 {
		right := len(points)
		if before > 0 {
			right = sort.Search(right, func(i int) bool { return points[i].Seq >= before })
		}
		if right == 0 {
			return nil, nil
		}
		if right < len(points) {
			end = points[right].Offset
		}
		if limit > 0 {
			left := max(0, right-2-(limit-1)/checkpointStride)
			start = points[left].Offset
		} else if after > 0 {
			idx := journalIndex{points: points}
			start = idx.offset(after)
		}
	}
	f, err := os.Open(path)
	if err != nil {
		if !archived && size == 0 && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var src io.Reader = f
	if size > 0 {
		src = io.NewSectionReader(f, start, end-start)
	}
	if archived {
		if info, err := f.Stat(); err != nil || info.Size() != size {
			return nil, errors.New("invalid archive size")
		}
		z, err := gzip.NewReader(src)
		if err != nil {
			return nil, err
		}
		defer z.Close()
		src = z
	}
	var events []Event
	err = scanJournal(src, start, nil, func(ev Event, _ int64) {
		if ev.Seq > after && (before == 0 || ev.Seq < before) {
			events = append(events, ev)
		}
	})
	if err != nil {
		return nil, err
	}
	if len(points) == 0 && limit > 0 {
		slices.SortStableFunc(events, func(a, b Event) int { return cmp.Compare(a.Seq, b.Seq) })
	}
	if limit > 0 && len(events) > limit {
		events = events[len(events)-limit:]
	}
	return events, nil
}
