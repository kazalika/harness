package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/engine"
	"harness/internal/mcp"
	"harness/internal/store"
)

func TestStatsAndModelInsights(t *testing.T) {
	env := setupTestServer(t, func(context.Context, adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		return adapter.MockTurnOutput{Text: "PRIVATE", Usage: &adapter.TokenUsage{InputTokens: 10, CachedReadTokens: 2, OutputTokens: 5, TotalTokens: 15}}, nil
	})
	token := env.authToken
	request := func(method, path, body string, code int, out any) {
		t.Helper()
		req, err := http.NewRequest(method, env.baseURL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != code {
			t.Fatalf("%s: %d", path, res.StatusCode)
		}
		if out != nil {
			if err := json.NewDecoder(res.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx := context.Background()
	chat, err := env.eng.CreateChat(ctx, engine.CreateChatParams{Backend: "codex", Model: "mock-fast", Effort: "high", Cwd: env.homeDir})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := env.eng.SendChatMessage(ctx, chat.ID, "PRIVATE"); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := env.st.GetChat(chat.ID)
	if err != nil || rec.Usage.InputTokens != 20 || rec.Usage.TotalTokens != 30 || rec.Usage.CachedReadTokens != 4 {
		t.Fatal(rec, err)
	}
	for i := 0; i < 8; i++ {
		kind := "assistant_message"
		if i == 0 {
			kind = "turn_cancelled"
		}
		if i == 1 {
			kind = "turn_failed"
		}
		if _, err := env.st.AppendChatEvent(chat.ID, kind, "assistant", map[string]any{"duration_ms": 100, "usage": store.AgentUsage{InputTokens: 10, CachedReadTokens: 2, OutputTokens: 5, TotalTokens: 15}}); err != nil {
			t.Fatal(err)
		}
	}
	var stats store.Stats
	request("GET", "/api/stats?range=365d", "", 200, &stats)
	if stats.Totals.Turns != 10 || stats.Totals.Total != 150 || stats.Totals.Cancels != 1 {
		t.Fatalf("%+v", stats)
	}
	request("GET", "/api/stats?range=1d", "", 400, nil)
	request("GET", "/api/models/insights?range=bad", "", 400, nil)
	request("PUT", "/api/models/notes", `{"backend":"agy","model_id":"x","role_tags":["BAD"]}`, 400, nil)
	ch, closeSub := env.st.SubscribeAll()
	defer closeSub()
	var note config.ModelNote
	request("PUT", "/api/models/notes", `{"backend":"codex","model_id":"mock-fast","role_tags":["coder"],"strengths":"<test>"}`, 200, &note)
	if note.UpdatedAt.IsZero() {
		t.Fatal(note)
	}
	select {
	case ev := <-ch:
		if ev.Type != "model_notes_updated" {
			t.Fatal(ev)
		}
	default:
		t.Fatal("missing note event")
	}
	var data struct{ Models []map[string]any }
	request("GET", "/api/models/insights?role_tag=coder", "", 200, &data)
	if len(data.Models) != 1 {
		t.Fatal(data)
	}
	m := data.Models[0]
	if m["low_sample"] != false || m["avg_tokens_per_turn"] != 15.0 || m["cache_hit_pct"] != 20.0 || m["error_rate_pct"] != 10.0 || m["cancel_rate_pct"] != 10.0 || m["p50_duration_ms"] != 100.0 || m["remaining_pct"] != 100.0 {
		t.Fatal(m)
	}
	token, err = env.eng.MCPServer().RegisterAgent(mcp.AgentContext{ChatID: chat.ID, AgentID: "chat", HasHarnessMeta: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{
		`{"name":"meta_upsert_model_note","arguments":{"backend":"agy","model_id":"mock-frontier","role_tags":["qa"],"strengths":"curated"}}`,
		`{"name":"meta_model_insights","arguments":{"backend":"agy","range":"7d","role_tag":"qa"}}`,
	} {
		var rpc struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		request("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+call+"}", 200, &rpc)
		if rpc.Result.IsError || len(rpc.Result.Content) != 1 || !strings.Contains(rpc.Result.Content[0].Text, "curated") || strings.Contains(rpc.Result.Content[0].Text, "mock-fast") {
			t.Fatal(rpc)
		}
	}
}

// Include auth, routing, range aggregation, encoding and the loopback round trip.
func BenchmarkStatsHTTP365d(b *testing.B) {
	env := setupTestServer(b, nil)
	run, err := env.st.CreateRun(store.RunRecord{TeamID: "pair"})
	if err != nil {
		b.Fatal(err)
	}
	f, err := os.Create(filepath.Join(env.st.RunDir(run.ID), "events.jsonl"))
	if err != nil {
		b.Fatal(err)
	}
	enc := json.NewEncoder(f)
	now := time.Now().UTC()
	for i := 0; i < 365*30; i++ {
		ev := store.Event{Timestamp: now.AddDate(0, 0, i/30-364), Seq: int64(i + 1), Type: "turn_completed", AgentID: "coder", Payload: json.RawMessage(`{"backend":"codex","model":"test","duration_ms":500,"usage":{"input_tokens":32,"output_tokens":8,"total_tokens":40}}`)}
		if err := enc.Encode(ev); err != nil {
			b.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	req, err := http.NewRequest("GET", env.baseURL+"/api/stats?range=365d", nil)
	if err != nil {
		b.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+env.authToken)
	get := func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := io.Copy(io.Discard, resp.Body); err != nil || resp.StatusCode != 200 {
			b.Fatal(resp.StatusCode, err)
		}
	}
	get()
	data, err := env.st.Stats("365d")
	if err != nil || data.Totals.Turns != 10950 || len(data.Daily) != 365 {
		b.Fatal(data.Totals, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		get()
	}
}
