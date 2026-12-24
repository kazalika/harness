package store

import (
	"os"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestMetadataCacheIsolation(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const run = `{"id":"x","goal":"old","agents":{"a":{"model":"m"}},"context_paths":[],"member_overrides":{"a":{"skills":["s"]},"b":{"skills":[]}},"metrics":{"start_quota_pct":42,"last_quota_pct":41},"completed_at":"2025-01-01T01:00:00Z"}`
	const chat = `{"id":"x","title":"old","skills":["s"],"context_paths":[],"promoted_run_ids":["r"]}`
	for path, raw := range map[string]string{s.chatMetaPath("x"): chat, s.runMetaPath("x"): run} {
		if err := writeBytesAtomic(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	wantRun, err := s.GetRun("x")
	if err != nil {
		t.Fatal(err)
	}
	wantChat, err := s.GetChat("x")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		runs, err := s.ListRuns()
		if err != nil || len(runs) != 1 || !reflect.DeepEqual(runs[0], *wantRun) {
			t.Fatalf("runs: %#v %v", runs, err)
		}
		r := runs[0]
		r.Agents["a"] = AgentStateSnapshot{}
		(*r.MemberOverrides["a"].Skills)[0] = "mutated"
		delete(r.MemberOverrides, "b")
		*r.Metrics.StartQuotaPct = 0
		*r.Metrics.LastQuotaPct = 0
		*r.CompletedAt = time.Time{}
		chats, err := s.ListChats()
		if err != nil || len(chats) != 1 || !reflect.DeepEqual(chats[0], *wantChat) {
			t.Fatalf("chats: %#v %v", chats, err)
		}
		chats[0].Skills[0] = "mutated"
		chats[0].PromotedRunIDs[0] = "mutated"
	}
}

func TestMetadataCacheExternalReplacement(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Unix(1234, 0)
	for _, v := range []string{"one", "two"} {
		for path, raw := range map[string]string{s.chatMetaPath("x"): `{"id":"x","title":"` + v + `"}`, s.runMetaPath("x"): `{"id":"x","goal":"` + v + `"}`} {
			if err := writeBytesAtomic(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, ts, ts); err != nil {
				t.Fatal(err)
			}
		}
		runs, err := s.ListRuns()
		if err != nil || len(runs) != 1 || runs[0].Goal != v || runs[0].Agents == nil {
			t.Fatalf("runs: %+v %v", runs, err)
		}
		chats, err := s.ListChats()
		if err != nil || len(chats) != 1 || chats[0].Title != v {
			t.Fatalf("chats: %+v %v", chats, err)
		}
	}
	if len(s.runCache.entries)+len(s.chatCache.entries) != 2 {
		t.Fatal("not cached")
	}
	if err := os.Remove(s.chatMetaPath("x")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.runMetaPath("x"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if chats, err := s.ListChats(); err != nil || chats != nil {
		t.Fatal(chats, err)
	}
	if runs, err := s.ListRuns(); err != nil || runs != nil {
		t.Fatal(runs, err)
	}
	if len(s.runCache.entries)+len(s.chatCache.entries) != 0 {
		t.Fatal("retained unreadable metadata")
	}
}

func TestMetadataCacheBounds(t *testing.T) {
	var c metadataCache[ChatRecord]
	for i := 0; i < maxCachedRecords+10; i++ {
		if _, err := c.decode(strconv.Itoa(i), []byte("{}"), true, cloneListedChat); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.entries) != maxCachedRecords {
		t.Fatal(len(c.entries))
	}
	large := make([]byte, 2, maxCachedJSON+1)
	copy(large, "{}")
	if _, err := c.decode("big", large, true, cloneListedChat); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.entries["big"]; ok {
		t.Fatal("oversized buffer retained")
	}
}

func TestMetadataCacheConcurrentLists(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(RunRecord{ID: "r"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateChat(ChatRecord{ID: "c", Skills: []string{"s"}}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				runs, err := s.ListRuns()
				if err != nil || len(runs) != 1 {
					t.Error(runs, err)
					return
				}
				runs[0].Agents["test"] = AgentStateSnapshot{}
				chats, err := s.ListChats()
				if err != nil || len(chats) != 1 || chats[0].Skills[0] != "s" {
					t.Error(chats, err)
					return
				}
				chats[0].Skills[0] = "other"
			}
		}()
	}
	for i := 0; i < 10; i++ {
		if _, err := s.MutateRun("r", func(r *RunRecord) error { r.Metrics.TotalTurns++; return nil }); err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpdateChat(ChatRecord{ID: "c", Skills: []string{"s"}}); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	if err := s.DeleteRun("r"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteChat("c"); err != nil {
		t.Fatal(err)
	}
	if len(s.runCache.entries)+len(s.chatCache.entries) != 0 {
		t.Fatal("retained deleted metadata")
	}
}

func TestMetadataCacheInvalidation(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"create", "replace", "update", "mutate"} {
		chat := ChatRecord{ID: "c", Title: op}
		run := RunRecord{ID: "r", Goal: op}
		var chatErr, runErr error
		switch op {
		case "create", "replace":
			_, chatErr = s.CreateChat(chat)
			_, runErr = s.CreateRun(run)
		case "update":
			_, chatErr = s.UpdateChat(chat)
			_, runErr = s.UpdateRun(run)
		case "mutate":
			_, chatErr = s.MutateChat("c", func(c *ChatRecord) error { c.Title = op; return nil })
			_, runErr = s.MutateRun("r", func(r *RunRecord) error { r.Goal = op; return nil })
		}
		if chatErr != nil || runErr != nil || len(s.chatCache.entries)+len(s.runCache.entries) != 0 {
			t.Fatalf("%s: stale entry or error: %v, %v", op, chatErr, runErr)
		}
		if c, err := s.ListChats(); err != nil || len(c) != 1 || c[0].Title != op {
			t.Fatal(c, err)
		}
		if r, err := s.ListRuns(); err != nil || len(r) != 1 || r[0].Goal != op {
			t.Fatal(r, err)
		}
	}
}
