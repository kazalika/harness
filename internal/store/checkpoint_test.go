package store

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckpointCommitBoundary(t *testing.T) {
	root := t.TempDir()
	s := statsStore(t, root)
	if _, err := s.CreateRun(RunRecord{ID: "r", Metrics: RunMetrics{TotalTurns: 42}}); err != nil {
		t.Fatal(err)
	}
	add := func(kind, agent, payload string) Event {
		ev, err := s.AppendRunEvent("r", kind, agent, json.RawMessage(payload))
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	add("permission_requested", "a", `{"request_id":"x","args":{"path":"a"}}`)
	add("agent_asked_user", "b", `{"question":"port?"}`)
	add("agent_asked_user", "c", `{"question":"skip","unattended":true}`)
	add("message_queued", "a", `{"message_id":"one","to":"b"}`)
	for i := 0; i < 920; i++ {
		add("text_delta", "c", `{"text":"hello"}`)
	}
	s.SetJournalRotateBytes(1)
	last := add("turn_completed", "c", `{"usage":{"total_tokens":77}}`).Seq
	j := s.runJournal("r")
	cp, err := j.loadCheckpoint()
	if err != nil || cp.CheckpointSeq != last || cp.MetricsSnapshot.TotalTurns != 42 || len(cp.ArchivedSegments) != 1 || len(cp.UndeliveredInboxes["b"]) != 1 || len(cp.PendingPermissions) != 1 || len(cp.PendingQuestions) != 1 {
		t.Fatalf("checkpoint %v: %v", cp, err)
	}
	if info, err := os.Stat(j.filePath); err != nil || info.Size() != 0 {
		t.Fatal(info, err)
	}
	s = statsStore(t, root)
	p, err := s.ReadRunEventsPage("r", 514, 60)
	if err != nil || p.OldestSeq != 454 || p.NewestSeq != 513 || p.LastSeq != last || !p.HasMore {
		t.Fatalf("block seek %d..%d %v", p.OldestSeq, p.NewestSeq, err)
	}
	// Simulate a crash after checkpoint publication, before replacing events.jsonl.
	data, err := os.ReadFile(j.archivePath(cp.ArchivedSegments[0].File))
	if err != nil {
		t.Fatal(err)
	}
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	active, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(j.filePath, active, 0600); err != nil {
		t.Fatal(err)
	}
	s = statsStore(t, root)
	rec, p, err := s.RunPageSnapshot("r", 0, -1)
	if err != nil || rec.Metrics.TotalTurns != 42 || p.TotalEvents != last || p.OldestSeq != 0 || p.HasMore || len(p.Events) != 0 || len(p.PendingQuestions) != 1 || len(p.PendingPermissions) != 1 {
		t.Fatalf("metadata %v: %v", p, err)
	}
	if info, err := os.Stat(j.filePath); err != nil || info.Size() != int64(len(active)) {
		t.Fatal("GET changed active file")
	}
	// Same-size corruption must not trigger truncation of the good copy.
	archivePath := j.archivePath(cp.ArchivedSegments[0].File)
	data[len(data)-1] ^= 1
	if err = os.WriteFile(archivePath, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReadRunEvents("r", 0); err == nil {
		t.Fatal("accepted corrupt archive")
	}
	if raw, err := os.ReadFile(j.filePath); err != nil || !bytes.Equal(raw, active) {
		t.Fatal("lost good active copy")
	}
	data[len(data)-1] ^= 1
	if err = os.WriteFile(archivePath, data, 0600); err != nil {
		t.Fatal(err)
	}
	replay, live, cancel, err := s.SubscribeRun("r", last-2)
	if err != nil || len(replay) != 2 || replay[0].Seq != last-1 {
		t.Fatal("replay", len(replay), err)
	}
	defer cancel()
	if seq := add("permission_resolved", "a", `{"permission":{"request_id":"x"}}`).Seq; seq != last+1 || (<-live).Seq != seq {
		t.Fatal("lost live cursor")
	}
	add("user_message", "b", `{"text":"123"}`)
	add("message_delivered", "b", `{"message_ids":["one"]}`)
	events, err := s.ReadRunEvents("r", last-4)
	if err != nil || len(events) != 7 || events[6].Seq != last+3 {
		t.Fatal("cross-segment replay", len(events), err)
	}
	s = statsStore(t, root)
	p, err = s.ReadRunEventsPage("r", 0, 2)
	if err != nil || len(p.PendingQuestions) != 0 || len(p.PendingPermissions) != 0 || p.LastSeq != last+3 {
		t.Fatal(p, err)
	}
	boxes, err := s.RunUndeliveredInboxes("r")
	if err != nil || len(boxes["b"]) != 0 {
		t.Fatal(boxes, err)
	}
	stats, err := s.Stats("all")
	if err != nil || stats.Totals.Turns != 1 || stats.Totals.Total != 77 {
		t.Fatal(stats, err)
	}
}

func TestRotationFailurePreservesActive(t *testing.T) {
	s := statsStore(t, t.TempDir())
	s.SetJournalRotateBytes(1)
	j := s.runJournal("r")
	if _, err := s.ReadRunEvents("r", 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.RunDir("r"), "checkpoint.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if ev, err := s.AppendRunEvent("r", "message_queued", "", map[string]string{"to": "b", "message_id": "one"}); err != nil || ev.Seq != 1 {
		t.Fatal(ev, err)
	}
	if info, err := os.Stat(j.filePath); err != nil || info.Size() == 0 {
		t.Fatal("active file lost")
	}
	if err := os.Remove(filepath.Join(s.RunDir("r"), "checkpoint.json")); err != nil {
		t.Fatal(err)
	}
	if ev, err := s.AppendRunEvent("r", "test", "", nil); err != nil || ev.Seq != 2 {
		t.Fatal(ev, err)
	}
	s = statsStore(t, s.StateDir())
	if events, err := s.ReadRunEvents("r", 0); err != nil || len(events) != 2 {
		t.Fatal(events, err)
	}
}
