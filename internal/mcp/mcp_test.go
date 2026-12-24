package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"harness/internal/config"
	"harness/internal/store"
)

type stubCoordinator struct {
	CuratorCoordinator
	sentTo      string
	sentSummary string
	completed   bool
}

func (c *stubCoordinator) ListTeamMembers(_ context.Context, agent AgentContext) ([]MemberStatusView, []string, []store.ArtifactMeta, error) {
	return []MemberStatusView{
		{ID: agent.AgentID, Persona: "lead-persona", Status: "thinking", CanComplete: agent.CanComplete, AllowedPeers: []string{"coder"}},
	}, []string{"coder"}, nil, nil
}

func (c *stubCoordinator) SendTeamMessage(_ context.Context, _ AgentContext, to, summary string, _ []string) error {
	if to == "forbidden_peer" {
		return fmt.Errorf("topology forbids sending to %q", to)
	}
	c.sentTo = to
	c.sentSummary = summary
	return nil
}

func (c *stubCoordinator) WriteBoardArtifact(_ context.Context, agent AgentContext, name, summary, content, _ string, _ *int) (store.ArtifactMeta, error) {
	return store.ArtifactMeta{Name: name, Summary: summary, Revision: 1, Author: agent.AgentID, SizeBytes: len(content)}, nil
}

func (c *stubCoordinator) ReadBoardArtifact(_ context.Context, _ AgentContext, name string) (store.Artifact, error) {
	return store.Artifact{
		ArtifactMeta: store.ArtifactMeta{Name: name, Summary: "Spec", Revision: 2},
		Content:      "# Spec v2",
	}, nil
}

func (c *stubCoordinator) CreateTeamWorktree(_ context.Context, _ AgentContext, name, _ string) (string, string, error) {
	return "/tmp/worktrees/" + name, "harness/run_1/" + name, nil
}

func (c *stubCoordinator) AskUserQuestion(_ context.Context, _ AgentContext, _ string) (string, error) {
	return "unattended_mode: make best autonomous decision and document assumption", nil
}

func (c *stubCoordinator) CompleteTeamRun(_ context.Context, _ AgentContext, _, _ string, _ []string) error {
	c.completed = true
	return nil
}

func (c *stubCoordinator) UpsertMetaEntity(_ context.Context, _ AgentContext, kind, id, _ string) (string, error) {
	return fmt.Sprintf("/home/.harness/%ss/%s", kind, id), nil
}

func (c *stubCoordinator) ValidateMetaConfigs(_ context.Context, _ AgentContext) ([]config.ValidationIssue, error) {
	return nil, nil
}

func TestStreamableHTTPMCPProtocolAndRBAC(t *testing.T) {
	coord := &stubCoordinator{}
	srv := NewServer(coord)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	workerTok, err := srv.RegisterAgent(AgentContext{
		RunID:          "run_1",
		AgentID:        "coder",
		IsTeamRun:      true,
		CanComplete:    false,
		AllowWorktree:  false,
		HasHarnessMeta: false,
	})
	if err != nil {
		t.Fatal(err)
	}

	leadTok, err := srv.RegisterAgent(AgentContext{
		RunID:          "run_1",
		AgentID:        "lead",
		IsTeamRun:      true,
		CanComplete:    true,
		AllowWorktree:  true,
		HasHarnessMeta: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	metaChatTok, err := srv.RegisterAgent(AgentContext{
		ChatID:         "chat_1",
		AgentID:        "chat",
		IsTeamRun:      false,
		HasHarnessMeta: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. GET /mcp -> 405 Method Not Allowed
	getResp, err := http.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected GET /mcp 405, got %d", getResp.StatusCode)
	}

	// 2. POST /mcp without Bearer token -> 401 Unauthorized
	unauthResp, err := http.Post(ts.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", unauthResp.StatusCode)
	}

	postRPC := func(tok, payload string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("http do: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 3. server/discover -> HTTP 200 OK with JSON-RPC error -32601
	code, discBody := postRPC(workerTok, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{}}`)
	if code != http.StatusOK {
		t.Fatalf("server/discover expected HTTP 200, got %d", code)
	}
	errObj, _ := discBody["error"].(map[string]any)
	if errObj == nil || int(errObj["code"].(float64)) != -32601 {
		t.Fatalf("server/discover expected -32601, got %+v", discBody)
	}

	// 4. Notification without id -> 202 Accepted
	code, _ = postRPC(workerTok, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if code != http.StatusAccepted {
		t.Fatalf("notification expected HTTP 202, got %d", code)
	}

	// 5. Worker tools/list excludes team_complete_run, team_create_worktree, meta_*
	_, workerList := postRPC(workerTok, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	workerToolsRaw := workerList["result"].(map[string]any)["tools"].([]any)
	workerToolNames := make(map[string]bool)
	for _, item := range workerToolsRaw {
		workerToolNames[item.(map[string]any)["name"].(string)] = true
	}
	for _, forbidden := range []string{"team_complete_run", "team_create_worktree", "meta_upsert_entity", "meta_validate"} {
		if workerToolNames[forbidden] {
			t.Fatalf("worker tools/list should NOT include %s", forbidden)
		}
	}

	// Worker trying to forge team_complete_run or meta_upsert_entity in tools/call must get isError: true!
	_, forgedComplete := postRPC(workerTok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"team_complete_run","arguments":{"status":"success","summary":"hack"}}}`)
	if forgedComplete["result"].(map[string]any)["isError"] != true || coord.completed {
		t.Fatalf("expected worker forged team_complete_run to be denied: %+v", forgedComplete)
	}

	// 6. team_send > 4000 runes rejected!
	tooLong := strings.Repeat("а", 4001)
	_, longResp := postRPC(workerTok, fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"team_send","arguments":{"to":"lead","summary":%q}}}`, tooLong))
	if longResp["result"].(map[string]any)["isError"] != true {
		t.Fatalf("expected >4000 rune team_send to return isError=true")
	}

	// 7. Team agents with harness-meta may manage the catalog but never spawn or control runs.
	for _, tc := range []struct {
		token      string
		meta, runs bool
	}{
		{workerTok, false, false}, {leadTok, true, false}, {metaChatTok, true, true},
	} {
		_, list := postRPC(tc.token, `{"jsonrpc":"2.0","id":5,"method":"tools/list"}`)
		names := map[string]bool{}
		for _, tool := range list["result"].(map[string]any)["tools"].([]any) {
			name := tool.(map[string]any)["name"].(string)
			if tc.runs && !strings.HasPrefix(name, "meta_") && !strings.HasPrefix(name, "run_") {
				t.Fatalf("unexpected chat tool %s", name)
			}
			names[name] = true
		}
		for _, name := range []string{"meta_model_insights", "meta_upsert_model_note", "meta_list_entities", "meta_get_entity", "meta_delete_entity", "meta_validate", "meta_upsert_entity", "run_start", "run_list", "run_inspect", "run_read_artifact", "run_send", "run_control", "run_wait"} {
			allowed := tc.meta
			if strings.HasPrefix(name, "run_") {
				allowed = tc.runs
			}
			if names[name] != allowed {
				t.Fatalf("%s listed=%v, expected %v", name, names[name], allowed)
			}
			if !allowed {
				_, forged := postRPC(tc.token, fmt.Sprintf(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":%q,"arguments":{}}}`, name))
				if forged["result"].(map[string]any)["isError"] != true || !strings.Contains(fmt.Sprint(forged), "permission denied") {
					t.Fatalf("forged %s: %v", name, forged)
				}
			}
		}
	}

	// 8. RunStdioProxy end-to-end with leadTok
	stdioInput := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"team_complete_run","arguments":{"status":"success","summary":"All done"}}}`,
	}, "\n") + "\n"

	var stdioOut bytes.Buffer
	if err := RunStdioProxy(context.Background(), ts.URL, leadTok, strings.NewReader(stdioInput), &stdioOut); err != nil {
		t.Fatalf("RunStdioProxy: %v", err)
	}
	outLines := strings.Split(strings.TrimSpace(stdioOut.String()), "\n")
	if len(outLines) != 2 {
		t.Fatalf("expected 2 responses (notification returns 202 empty), got %d: %s", len(outLines), stdioOut.String())
	}
	if !coord.completed {
		t.Fatalf("expected lead team_complete_run via RunStdioProxy to mark run completed")
	}
}

func (c *stubCoordinator) SpawnTeamMember(_ context.Context, _ AgentContext, args SpawnMemberArgs) error {
	c.sentTo = args.RoleID
	return nil
}
func (c *stubCoordinator) RetireTeamMember(_ context.Context, _ AgentContext, id, reason string) error {
	c.sentTo = id
	c.sentSummary = reason
	return nil
}

func TestSpawnToolsAuthorization(t *testing.T) {
	for _, a := range []AgentContext{{CanSpawn: true}, {IsTeamRun: true, CanComplete: true}, {IsTeamRun: true, CanSpawn: true}} {
		allowed := a.IsTeamRun && a.CanSpawn
		for name, args := range map[string]string{
			"team_spawn_member":  `{"role_id":"helper","persona":"p","initial_task":"check"}`,
			"team_retire_member": `{"role_id":"helper","reason":"done"}`,
		} {
			listed := false
			for _, tool := range buildToolsList(a) {
				if tool.Name == name {
					listed = true
				}
			}
			if listed != allowed {
				t.Fatalf("unexpected tool list for %+v: %s", a, name)
			}
			coord := &stubCoordinator{}
			w := httptest.NewRecorder()
			NewServer(coord).handleToolCall(context.Background(), w, json.RawMessage("1"), a, json.RawMessage(fmt.Sprintf(`{"name":%q,"arguments":%s}`, name, args)))
			if (coord.sentTo == "helper") != allowed || strings.Contains(w.Body.String(), `"isError":true`) == allowed {
				t.Errorf("%+v %s: %s", a, name, w.Body)
			}
		}
	}
}
