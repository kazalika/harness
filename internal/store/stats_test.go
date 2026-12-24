package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func statsStore(t testing.TB, path string) *Store {
	t.Helper()
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestStatsBackfillAndReplay(t *testing.T) {
	dir := t.TempDir()
	s := statsStore(t, dir)
	now := time.Now().UTC()
	if _, err := s.CreateChat(ChatRecord{ID: "same", Backend: "agy", Model: "next", Title: "PRIVATE"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(RunRecord{ID: "same", TeamID: "pair", Agents: map[string]AgentStateSnapshot{"lead": {Backend: "codex", Model: "test"}}}); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(`{"backend":"agy","model":"old","text":"PRIVATE","duration_ms":110,"usage":{"input_tokens":50,"cached_read_tokens":15,"cached_write_tokens":5,"thought_tokens":2,"output_tokens":5,"total_tokens":55}}`)
	var buf bytes.Buffer
	for _, ev := range []Event{
		{Seq: 1, Timestamp: now.AddDate(0, 0, -7), Type: "assistant_message", Payload: payload},
		{Seq: 1, Timestamp: now, Type: "assistant_message", Payload: payload},
		{Seq: 2, Timestamp: now, Type: "usage_update", Payload: payload},
		{Seq: 3, Timestamp: now, Type: "turn_cancelled", Payload: payload},
		{Seq: 4, Timestamp: now, Type: "turn_failed", Payload: json.RawMessage(`{"error":"PRIVATE"}`)},
	} {
		buf.WriteString("{malformed\n")
		if err := json.NewEncoder(&buf).Encode(ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(s.ChatDir("same"), "events.jsonl"), buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := s.Stats("7d")
	if err != nil || a.Totals.Turns != 2 || a.Totals.Cancels != 1 || a.Totals.Errors != 1 || a.Totals.Total != 55 || a.Totals.Fresh != 30 || a.ByModel[0].Name != "old" {
		t.Fatalf("7d %+v: %v", a, err)
	}
	ev, err := s.AppendRunEvent("same", "turn_completed", "lead", map[string]any{"duration_ms": 70, "usage": AgentUsage{InputTokens: 10, OutputTokens: 5}})
	if err != nil {
		t.Fatal(err)
	}
	s.observeTurn(ev)
	check := func(s *Store) {
		all, err := s.Stats("all")
		if err != nil || all.Totals.Turns != 4 || all.Totals.Total != 125 || all.Totals.Runs != 1 || all.Totals.Chats != 1 || len(all.Daily) != 2 || all.ByTeam[0].Name != "pair" || all.ByRole[0].Name != "lead" {
			t.Fatalf("all %+v: %v", all, err)
		}
	}
	check(s)
	path := s.statsPath("daily-" + now.Format("2006-01") + ".json")
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte("PRIVATE")) || bytes.Contains(raw, []byte("text")) {
		t.Fatalf("privacy: %s %v", raw, err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	reopened := statsStore(t, dir)
	check(reopened)
	if err := reopened.DeleteChat("same"); err != nil {
		t.Fatal(err)
	}
	if a, err := reopened.Stats("30d"); err != nil || a.Totals.Turns != 1 || a.Totals.Chats != 0 {
		t.Fatal(a, err)
	}
	if _, err := s.Stats("year"); !errors.Is(err, ErrStatsRange) {
		t.Fatal(err)
	}
}

func TestStatsConcurrentQuota(t *testing.T) {
	dir := t.TempDir()
	s := statsStore(t, dir)
	ts := time.Now().UTC().Truncate(24 * time.Hour)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.RecordQuota("agy", ts, map[string]QuotaPoint{"pool": {Remaining: 90}}); err != nil {
				t.Error(err)
			}
			if _, err := s.Stats("all"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for i, p := range []float64{89.9, 80, 80, 80, 80, 80, 80} {
		if err := s.RecordQuota("agy", ts.Add(time.Duration(1+i)*time.Minute), map[string]QuotaPoint{"pool": {Remaining: p}}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := statsStore(t, dir).Stats("")
	if err != nil || len(data.QuotaHistory) != 1 || len(data.QuotaHistory[0].Points) != 3 || data.Range != "30d" {
		t.Fatal(data, err)
	}
}

func BenchmarkStats365d(b *testing.B) {
	s := statsStore(b, b.TempDir())
	now := time.Now().UTC()
	x := &s.stats
	x.ready = true
	x.months = map[string]month{}
	x.seen = map[eventKey]bool{}
	x.quota = map[string][]QuotaSeries{}
	for day := 0; day < 365; day++ {
		ts := now.AddDate(0, 0, -day)
		for i := 0; i < 30; i++ {
			x.add(Event{Scope: "run", TargetID: fmt.Sprintf("%d-%d", day, i), AgentID: fmt.Sprintf("role%d", i%6), Type: "turn_completed", Timestamp: ts, Seq: 1, Payload: json.RawMessage(`{"usage":{"total_tokens":1200},"duration_ms":1833}`)}, dimensions{Backend: "codex", Model: fmt.Sprintf("m%d", i%4), Team: "pair"})
		}
		key := ts.Format("2006-01")
		if x.quota[key] == nil {
			x.quota[key] = []QuotaSeries{{Backend: "codex", Bucket: "codex-5h"}}
		}
		q := &x.quota[key][0]
		for j := 0; j < 24; j++ {
			q.Points = append(q.Points, QuotaPoint{TS: ts.Truncate(24 * time.Hour).Add(time.Hour * time.Duration(j)), Remaining: 70})
		}
	}
	for _, series := range x.quota {
		slices.SortFunc(series[0].Points, func(a, b QuotaPoint) int { return a.TS.Compare(b.TS) })
	}
	enc := json.NewEncoder(io.Discard)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		data, err := s.Stats("365d")
		if err != nil || data.Totals.Runs != 10950 || len(data.Daily) != 365 {
			b.Fatal(err, data.Totals)
		}
		if err := enc.Encode(data); err != nil {
			b.Fatal(err)
		}
	}
}

func TestStatsMetadataOnly(t *testing.T) {
	s := statsStore(t, t.TempDir())
	if _, err := s.CreateRun(RunRecord{ID: "legacy", TeamID: "pair", Metrics: RunMetrics{TotalTurns: 9, InputTokens: 500, CachedReadTokens: 100, OutputTokens: 50, TotalTokens: 550}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateChat(ChatRecord{ID: "old", TurnCount: 3, Usage: AgentUsage{InputTokens: 7, TotalTokens: 7}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Stats("all")
	if err != nil || got.Totals.Turns != 12 || got.Totals.Fresh != 407 || got.Totals.Total != 557 || got.Totals.Chats != 1 || got.Totals.Runs != 1 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestStatsIncrementalRestart(t *testing.T) {
	dir := t.TempDir()
	s := statsStore(t, dir)
	chat, err := s.CreateChat(ChatRecord{Backend: "agy", Model: "old"})
	if err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"usage": AgentUsage{TotalTokens: 5}}
	ev, err := s.AppendChatEvent(chat.ID, "assistant_message", "assistant", payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = statsStore(t, dir)
	s.observeTurn(ev)
	_, err = s.AppendChatEvent(chat.ID, "assistant_message", "assistant", payload)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(s.statsPath("daily-" + ev.Timestamp.Format("2006-01") + ".json"))
	if err != nil {
		t.Fatal(err)
	}
	var m month
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	day := m[ev.Timestamp.Format(time.DateOnly)]
	if len(day.Buckets) != 1 || day.Buckets[0].Turns != 2 || day.Buckets[0].Total != 10 {
		t.Fatal(day)
	}
	got, err := s.Stats("90d")
	if err != nil || got.Totals.Turns != 2 || got.Totals.Total != 10 {
		t.Fatal(got, err)
	}
}

func TestLatencyHistogram(t *testing.T) {
	h := histogram{}
	for i := int64(1); i <= 101; i++ {
		h.record(i)
	}
	if p50, p95 := h.percentiles(); p50 != 51 || p95 != 96 {
		t.Fatal(p50, p95)
	}
}
