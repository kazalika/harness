package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"harness/internal/store"
)

func TestDynamicMembershipHTTP(t *testing.T) {
	env := setupTestServer(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := env.st.CreateRun(store.RunRecord{ID: "run_dynamic", TeamID: "starter-pair", EntryAgentID: "coder", Cwd: t.TempDir(), Status: store.RunStatusPaused, Agents: map[string]store.AgentStateSnapshot{"coder": {AgentID: "coder"}, "reviewer": {AgentID: "reviewer"}}})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, suffix, body string, want int) *store.RunRecord {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, env.baseURL+"/api/runs/"+r.ID+"/members"+suffix, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+env.authToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s: got %d, want %d", method, suffix, resp.StatusCode, want)
		}
		var out store.RunRecord
		if want < 300 {
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatal(err)
			}
		}
		return &out
	}
	call("DELETE", "/coder", "", 400)
	call("DELETE", "/absent", "", 404)
	for _, body := range []string{
		`{"role_id":"../invalid","persona_id":"coder"}`,
		`{"role_id":"temp","persona_id":"missing"}`,
		`{"role_id":"temp","persona_id":"coder","peers":["missing"]}`,
		`{"role_id":"temp","persona_id":"coder","skills":["missing"]}`,
		`{"role_id":"temp","persona_id":"coder","tier":"missing"}`,
		`{"role_id":"temp","persona_id":"coder","workspace_access":"invalid"}`,
	} {
		call("POST", "", body, 400)
	}
	body := `{"id":"helper","persona":"coder","initial_task":"hello"}`
	added := call("POST", "", body, 201)
	if added.Agents["helper"].Origin != "user" || added.Topology.Adjacency["helper"][0] != "coder" {
		t.Fatal(added)
	}
	removed := call("DELETE", "/helper?reason=finished", "", 200)
	if removed.Agents["helper"].RetireReason != "finished" {
		t.Fatal(removed)
	}
	call("DELETE", "/helper", "", 409)
	call("POST", "", body, 400)
	call("POST", "", `{"role_id":"other","persona_id":"reviewer","peers":["helper"]}`, 400)
	call("POST", "", `{"role_id":"other","persona_id":"reviewer"}`, 201)
	call("DELETE", "/other", `{"reason":"done"}`, 200)
	if _, err := env.st.MutateRun(r.ID, func(rec *store.RunRecord) error { rec.Status = store.RunStatusCompleted; return nil }); err != nil {
		t.Fatal(err)
	}
	call("POST", "", body, 409)
	call("DELETE", "/reviewer", "", 409)
}
