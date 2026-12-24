package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestChatAndRunEventJournalsAndPubSub(t *testing.T) {
	stateDir := t.TempDir()
	st, err := New(stateDir)
	if err != nil {
		t.Fatalf("New store: %v", err)
	}

	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})

	tok, err := st.EnsureAuthToken()
	if err != nil || len(tok) < 32 {
		t.Fatalf("EnsureAuthToken failed: tok=%q err=%v", tok, err)
	}
	tok2, err := st.EnsureAuthToken()
	if err != nil || tok != tok2 {
		t.Fatalf("EnsureAuthToken should be persistent: %q vs %q", tok, tok2)
	}

	chat, err := st.CreateChat(ChatRecord{
		Title:   "Architecture Chat",
		Backend: "agy",
		Model:   "Gemini 4 Carbon",
	})
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	globalCh, cancelGlobal := st.SubscribeAll()
	defer cancelGlobal()

	for i := 1; i <= 5; i++ {
		ev, err := st.AppendChatEvent(chat.ID, "text_delta", "assistant", map[string]any{"chunk": i})
		if err != nil {
			t.Fatalf("AppendChatEvent %d: %v", i, err)
		}
		if ev.Seq != int64(i) {
			t.Fatalf("expected seq %d, got %d", i, ev.Seq)
		}
	}

	// Verify Last-Event-ID replay + live subscription atomicity
	replay, liveCh, cancelChat, err := st.SubscribeChat(chat.ID, 3)
	if err != nil {
		t.Fatalf("SubscribeChat: %v", err)
	}
	defer cancelChat()
	if len(replay) != 2 || replay[0].Seq != 4 || replay[1].Seq != 5 {
		t.Fatalf("expected replay of seq 4,5; got %+v", replay)
	}

	ev6, err := st.AppendChatEvent(chat.ID, "turn_completed", "assistant", map[string]string{"stop": "end_turn"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-liveCh:
		if got.Seq != ev6.Seq || got.Type != "turn_completed" {
			t.Fatalf("unexpected live event: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for live subscriber event")
	}

	select {
	case <-globalCh:
	case <-time.After(time.Second):
		t.Fatalf("expected global subscriber to receive events")
	}

	// Simulate crash mid-write (corrupted trailing bytes) and reopen store to ensure monotonic recovery.
	journalPath := filepath.Join(st.ChatDir(chat.ID), "events.jsonl")
	f, err := os.OpenFile(journalPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"seq":999,"broken_json`)
	_ = f.Close()

	st2, err := New(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st2.Close(); err != nil {
			t.Error(err)
		}
	})
	ev7, err := st2.AppendChatEvent(chat.ID, "resumed", "system", nil)
	if err != nil {
		t.Fatalf("AppendChatEvent after crash recovery: %v", err)
	}
	if ev7.Seq != 7 {
		t.Fatalf("expected recovered seq=7, got %d", ev7.Seq)
	}
}

func TestConcurrentRunJournalAndArtifactCAS(t *testing.T) {
	stateDir := t.TempDir()
	st, err := New(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	run, err := st.CreateRun(RunRecord{
		TeamID:       "overnight",
		EntryAgentID: "lead",
		Goal:         "Optimize throughput",
		Cwd:          stateDir,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// Concurrent event appends must stay strictly monotonic without races.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for k := 0; k < 10; k++ {
				if _, err := st.AppendRunEvent(run.ID, "worker_tick", fmt.Sprintf("w%d", worker), map[string]int{"k": k}); err != nil {
					t.Errorf("AppendRunEvent: %v", err)
				}
			}
		}(g)
	}
	wg.Wait()

	allEvents, err := st.ReadRunEvents(run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(allEvents) != 80 {
		t.Fatalf("expected 80 events, got %d", len(allEvents))
	}
	for idx, ev := range allEvents {
		if ev.Seq != int64(idx+1) {
			t.Fatalf("non-monotonic seq at index %d: got %d", idx, ev.Seq)
		}
	}

	board, err := st.Artifacts(run.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Path traversal and reserved names must fail.
	for _, bad := range []string{"../secret.md", "sub/dir.md", "_index.json", ".hidden.md", ""} {
		if _, err := board.WriteArtifact(bad, "bad", "x", "overwrite", nil); err == nil {
			t.Fatalf("expected invalid artifact name %q to be rejected", bad)
		}
	}

	// Initial write with expectedRevision = 0
	rev0 := 0
	m1, err := board.WriteArtifactBy("lead", "lab-notebook.md", "Initial hypotheses", "# Lab\n- H1", "overwrite", &rev0)
	if err != nil {
		t.Fatalf("WriteArtifact rev 1: %v", err)
	}
	if m1.Revision != 1 {
		t.Fatalf("expected revision 1, got %d", m1.Revision)
	}

	// Stale expectedRevision = 0 must fail with ErrRevisionConflict!
	if _, err := board.WriteArtifactBy("coder", "lab-notebook.md", "Lost update", "clobber", "overwrite", &rev0); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict, got %v", err)
	}

	// Append with expectedRevision = 1 succeeds and produces revision 2.
	rev1 := 1
	m2, err := board.WriteArtifactBy("coder", "lab-notebook", "Added H2", "- H2: +18% speedup", "append", &rev1)
	if err != nil {
		t.Fatalf("WriteArtifact append rev 2: %v", err)
	}
	if m2.Revision != 2 {
		t.Fatalf("expected revision 2, got %d", m2.Revision)
	}

	art, err := board.ReadArtifact("lab-notebook.md")
	if err != nil {
		t.Fatalf("ReadArtifact: %v", err)
	}
	if art.Revision != 2 || art.Content != "# Lab\n- H1\n- H2: +18% speedup" {
		t.Fatalf("unexpected artifact content/rev: %+v", art)
	}

	// Create read-only 0555/0444 staged skill inside run dir and verify DeleteRun cleans it without EACCES.
	roDir := filepath.Join(st.RunDir(run.ID), "agents", "coder", "skills", "bench")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	roFile := filepath.Join(roDir, "SKILL.md")
	if err := os.WriteFile(roFile, []byte("readonly skill"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteRun(run.ID); err != nil {
		t.Fatalf("DeleteRun with 0555 staged dirs failed: %v", err)
	}
}

func TestRunTopologyCacheIsolation(t *testing.T) {
	now := time.Now().UTC()
	rec := RunRecord{
		Topology: &RunTopology{Members: []RunTopologyMember{{ID: "a", Skills: []string{"skill"}, LastPeers: []string{"peer"}, AllowedSpawnPersonas: []string{"persona"}, RetiredAt: &now}}, Adjacency: map[string][]string{"b": {"c"}}},
		Agents:   map[string]AgentStateSnapshot{"a": {RetiredAt: &now}},
	}
	cp := cloneRunRecord(rec)
	m := &cp.Topology.Members[0]
	m.ID = "changed"
	m.Skills[0], m.LastPeers[0], m.AllowedSpawnPersonas[0] = "", "", ""
	*m.RetiredAt = time.Time{}
	*cp.Agents["a"].RetiredAt = time.Time{}
	cp.Topology.Adjacency["b"][0] = ""
	delete(cp.Topology.Adjacency, "b")
	orig := rec.Topology.Members[0]
	if orig.ID != "a" || orig.Skills[0] != "skill" || orig.LastPeers[0] != "peer" || orig.AllowedSpawnPersonas[0] != "persona" || orig.RetiredAt.IsZero() || rec.Agents["a"].RetiredAt.IsZero() || rec.Topology.Adjacency["b"][0] != "c" {
		t.Fatal("copyRun leaked topology mutations")
	}
}
