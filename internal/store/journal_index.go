package store

import (
	"os"
	"sort"
)

// The JSONL file is authoritative. Checkpoints exist only for strictly
// increasing journals. Gaps, blank lines and variable-length records are OK.
const checkpointStride = 128

type checkpoint struct {
	Seq    int64 `json:"seq"`
	Offset int64 `json:"offset"`
}

type journalIndex struct {
	file      os.FileInfo
	points    []checkpoint
	count     int64
	minSeq    int64
	maxSeq    int64
	unordered bool
}

func (idx *journalIndex) add(ev Event, offset int64) {
	if ev.Seq <= idx.maxSeq {
		idx.unordered = true
		idx.points = nil
	}
	if !idx.unordered && idx.count%checkpointStride == 0 {
		idx.points = append(idx.points, checkpoint{ev.Seq, offset})
	}
	if idx.count == 0 || ev.Seq < idx.minSeq {
		idx.minSeq = ev.Seq
	}
	idx.maxSeq = max(idx.maxSeq, ev.Seq)
	idx.count++
}

func (idx *journalIndex) matches(info os.FileInfo) bool {
	return idx.file != nil && info != nil && os.SameFile(idx.file, info) && idx.file.Size() == info.Size() && idx.file.ModTime().Equal(info.ModTime())
}

func (idx *journalIndex) offset(after int64) int64 {
	i := sort.Search(len(idx.points), func(i int) bool { return idx.points[i].Seq > after })
	if i == 0 {
		return 0
	}
	return idx.points[i-1].Offset
}
