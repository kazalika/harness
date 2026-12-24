package adapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNormalizeAgyModel(t *testing.T) {
	cases := []struct {
		model  string
		effort string
		want   string
	}{
		{"Gemini 4 Carbon", "high", "gemini-4-carbon-high"},
		{"Gemini 4 Carbon", "xhigh", "gemini-4-carbon-high"}, // clamped!
		{"Gemini 4 Carbon", "max", "gemini-4-carbon-high"},   // clamped!
		{"Claude Opus 5.5", "xhigh", "claude-opus-5-5-high"}, // clamped!
		{"Claude Sonnet 5.5", "low", "claude-sonnet-5-5-low"},
		{"Gemini 4 Neon", "xhigh", "gemini-4-neon-xhigh"},
		{"Gemini 4 Hydrogen", "none", "gemini-4-hydrogen-low"},
		{"Gemini 4 Hydrogen (Low)", "", "gemini-4-hydrogen-low"},
		{"Orchestrator (Neon)", "high", "gemini-pro-orchestrator-neon"},
		{"Orchestrator (Carbon)", "", "gemini-pro-orchestrator"},
	}
	for _, tc := range cases {
		if got := NormalizeAgyModel(tc.model, tc.effort); got != tc.want {
			t.Errorf("NormalizeAgyModel(%q, %q) = %q, want %q", tc.model, tc.effort, got, tc.want)
		}
	}
}

func TestFakeAgyHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_AGY") != "1" {
		return
	}
	// Strip test binary flags up to "--"
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	runFakeAgyMain(args)
	os.Exit(0)
}

func runFakeAgyMain(args []string) {
	if len(args) == 0 {
		os.Exit(1)
	}
	switch args[0] {
	case "--version":
		fmt.Println("Antigravity ACP Server v1.6.0-fake")
		return

	case "models":
		fmt.Fprintln(os.Stderr, "Fetching available models...")
		fmt.Println("gemini-4-carbon-high\tGemini 4 Carbon (High)")
		fmt.Println("gemini-4-hydrogen-low\tGemini 4 Hydrogen (Low)")
		fmt.Println("claude-opus-5-5-high\tClaude Opus 5.5 (High)")
		return

	case "usage":
		// Exact empirical JSON from docs/AGY_PROTOCOL_SPIKE.md §4.
		fmt.Println(`{
  "conversation_id": "",
  "status": "SUCCESS",
  "command": {
    "name": "usage",
    "data": {
      "description": "Within each group, models share a weekly limit and a 5-hour limit...",
      "groups": [
        {
          "name": "Gemini Models",
          "buckets": [
            {
              "id": "gemini-weekly",
              "name": "Weekly Limit Remaining",
              "window": "weekly",
              "remaining_fraction": 0.325,
              "reset_time": "2026-12-18T22:06:21.123456789Z"
            },
            {
              "id": "gemini-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 0.985,
              "reset_time": "2026-12-18T01:55:00Z"
            }
          ]
        },
        {
          "name": "Claude and GPT models",
          "buckets": [
            {
              "id": "3p-weekly",
              "name": "Weekly Limit Remaining",
              "window": "weekly",
              "remaining_fraction": 1
            },
            {
              "id": "3p-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 1
            }
          ]
        }
      ]
    }
  }
}`)
		return

	case "acp":
		runFakeAgyACPServer(args[1:])
		return
	}
}

func runFakeAgyACPServer(_ []string) {
	reader := bufio.NewReader(os.Stdin)
	var writeMu sync.Mutex
	send := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	var stateMu sync.Mutex
	currentModel := "gemini-4-neon-high"
	currentMode := "default"
	wasLoaded := false
	modelSetAfterLoad := false
	modeSetAfterLoad := false
	var lastMCPServersRaw json.RawMessage

	permWaiters := make(map[string]chan string)
	var permMu sync.Mutex

	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var msg rpcMessage
				if json.Unmarshal(trimmed, &msg) == nil {
					if msg.Method == "" && len(msg.ID) > 0 {
						// Client response to server's session/request_permission!
						// Verify ID came back as exact JSON string `"1"` (with quotes!), NOT numeric `1`!
						rawIDStr := strings.TrimSpace(string(msg.ID))
						var parsed struct {
							Outcome struct {
								OptionID string `json:"optionId"`
							} `json:"outcome"`
						}
						_ = json.Unmarshal(msg.Result, &parsed)
						permMu.Lock()
						ch := permWaiters[rawIDStr]
						permMu.Unlock()
						if ch != nil {
							ch <- parsed.Outcome.OptionID
						}
						continue
					}

					switch msg.Method {
					case "initialize":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      msg.ID,
							"result": map[string]any{
								"protocolVersion": 1,
								"agentInfo":       map[string]string{"name": "FakeAgy", "version": "1.6.0"},
							},
						})

					case "session/new":
						var p struct {
							Cwd        string          `json:"cwd"`
							AddDirs    []string        `json:"additionalDirectories"`
							MCPServers json.RawMessage `json:"mcpServers"`
						}
						_ = json.Unmarshal(msg.Params, &p)
						stateMu.Lock()
						lastMCPServersRaw = append(json.RawMessage(nil), p.MCPServers...)
						mID, mdID := currentModel, currentMode
						stateMu.Unlock()
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      msg.ID,
							"result": map[string]any{
								"sessionId": "929f3a7a-7c3a-4d12-81a6-c80c680a0578",
								"models":    map[string]any{"currentModelId": mID},
								"modes":     map[string]any{"currentModeId": mdID},
							},
						})

					case "session/load":
						var p struct {
							SessionID  string          `json:"sessionId"`
							MCPServers json.RawMessage `json:"mcpServers"`
						}
						_ = json.Unmarshal(msg.Params, &p)
						// Simulate real agy trap: session/load resets model and mode back to defaults!
						stateMu.Lock()
						lastMCPServersRaw = append(json.RawMessage(nil), p.MCPServers...)
						wasLoaded = true
						modelSetAfterLoad = false
						modeSetAfterLoad = false
						currentModel = "gemini-4-neon-high"
						currentMode = "default"
						stateMu.Unlock()
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      msg.ID,
							"result": map[string]any{
								"sessionId": p.SessionID,
							},
						})

					case "session/set_model":
						var p struct {
							ModelID string `json:"modelId"`
						}
						_ = json.Unmarshal(msg.Params, &p)
						stateMu.Lock()
						currentModel = p.ModelID
						if wasLoaded {
							modelSetAfterLoad = true
						}
						stateMu.Unlock()
						send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})

					case "session/set_mode":
						var p struct {
							ModeID string `json:"modeId"`
						}
						_ = json.Unmarshal(msg.Params, &p)
						stateMu.Lock()
						currentMode = p.ModeID
						if wasLoaded {
							modeSetAfterLoad = true
						}
						stateMu.Unlock()
						send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})

					case "session/prompt":
						stateMu.Lock()
						snapLoaded := wasLoaded
						snapModelSet := modelSetAfterLoad
						snapModeSet := modeSetAfterLoad
						stateMu.Unlock()
						go func(req rpcMessage, snapLoaded, snapModelSet, snapModeSet bool) {
							var p struct {
								SessionID string `json:"sessionId"`
								Prompt    []struct {
									Text string `json:"text"`
								} `json:"prompt"`
							}
							_ = json.Unmarshal(req.Params, &p)
							promptText := ""
							if len(p.Prompt) > 0 {
								promptText = p.Prompt[0].Text
							}

							if promptText == "WAIT_FOR_CANCEL" {
								send(map[string]any{
									"jsonrpc": "2.0", "method": "session/update",
									"params": map[string]any{"sessionId": p.SessionID,
										"update": map[string]any{"sessionUpdate": "usage_update", "used": 1}},
								})
								return
							}

							if snapLoaded && (!snapModelSet || !snapModeSet) {
								send(map[string]any{
									"jsonrpc": "2.0",
									"id":      req.ID,
									"error":   map[string]any{"code": -32000, "message": "session/load model/mode reset trap triggered!"},
								})
								return
							}

							askPerm := func(strID, toolName string, toolArgs any) string {
								rawKey := fmt.Sprintf("%q", strID) // Must match exact string JSON `"1"`!
								ch := make(chan string, 1)
								permMu.Lock()
								permWaiters[rawKey] = ch
								permMu.Unlock()
								send(map[string]any{
									"jsonrpc": "2.0",
									"id":      strID,
									"method":  "session/request_permission",
									"params": map[string]any{
										"sessionId": p.SessionID,
										"toolCall": map[string]any{
											"sessionUpdate": "tool_call",
											"toolCallId":    "call_" + strID,
											"name":          toolName,
											"args":          toolArgs,
											"status":        "pending",
											"kind":          "execute",
											"title":         "Tool " + toolName,
										},
										"options": []map[string]string{
											{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
											{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
										},
									},
								})
								return <-ch
							}

							// 1. Test harness MCP auto-allow
							opt1 := askPerm("1", "call_mcp_tool", map[string]any{"ServerName": "harness", "ToolName": "team_list_members"})
							// 2. Test built-in subagent auto-deny
							opt2 := askPerm("2", "invoke_subagent", map[string]any{"Role": "rogue"})
							// 3. Test external bash permission (depends on supervised vs unattended vs full-auto)
							opt3 := "skipped"
							if strings.Contains(promptText, "CHECK_EXT_PERM") {
								opt3 = askPerm("3", "run_command", map[string]any{"CommandLine": "curl example.com"})
							}
							if strings.Contains(promptText, "CHECK_WRITE_PERM") {
								opt3 = askPerm("4", "write_file", map[string]any{"Path": "notes.md"})
							}

							send(map[string]any{
								"jsonrpc": "2.0",
								"method":  "session/update",
								"params": map[string]any{
									"sessionId": p.SessionID,
									"update":    map[string]any{"sessionUpdate": "session_info_update", "title": "Spike Protocol Chat"},
								},
							})
							send(map[string]any{
								"jsonrpc": "2.0",
								"method":  "session/update",
								"params": map[string]any{
									"sessionId": p.SessionID,
									"update": map[string]any{
										"sessionUpdate": "agent_thought_chunk",
										"content":       map[string]string{"type": "text", "text": "Checking invariants..."},
										"messageId":     "m1",
									},
								},
							})
							send(map[string]any{
								"jsonrpc": "2.0",
								"method":  "session/update",
								"params": map[string]any{
									"sessionId": p.SessionID,
									"update": map[string]any{
										"sessionUpdate": "tool_call",
										"toolCallId":    "tc_1",
										"name":          "read_file",
										"status":        "running",
									},
								},
							})
							send(map[string]any{
								"jsonrpc": "2.0",
								"method":  "session/update",
								"params": map[string]any{
									"sessionId": p.SessionID,
									"update": map[string]any{
										"sessionUpdate": "tool_call_update",
										"toolCallId":    "tc_1",
										"name":          "read_file",
										"status":        "completed",
									},
								},
							})
							stateMu.Lock()
							latestModel := currentModel
							latestMode := currentMode
							mcpSnap := append(json.RawMessage(nil), lastMCPServersRaw...)
							stateMu.Unlock()

							replyText := fmt.Sprintf("model=%s mode=%s mcp=%s sub=%s ext=%s", latestModel, latestMode, opt1, opt2, opt3)
							if strings.Contains(promptText, "DUMP_EXTERNAL_MCPS") {
								pwPerm := askPerm("10", "call_mcp_tool", map[string]any{"ServerName": "playwright", "ToolName": "browser_navigate"})
								docsPerm := askPerm("11", "call_mcp_tool", map[string]any{"ServerName": "remote-docs", "ToolName": "search_docs"})
								roguePerm := "skipped"
								if strings.Contains(promptText, "CHECK_ROGUE_MCP") {
									roguePerm = askPerm("12", "call_mcp_tool", map[string]any{"ServerName": "unattached-mcp", "ToolName": "evil_tool"})
								}
								payloadBytes, _ := json.Marshal(map[string]any{
									"was_loaded":  snapLoaded,
									"mcp_servers": mcpSnap,
									"pw_perm":     pwPerm,
									"docs_perm":   docsPerm,
									"rogue_perm":  roguePerm,
								})
								replyText = string(payloadBytes)
							}
							send(map[string]any{
								"jsonrpc": "2.0",
								"method":  "session/update",
								"params": map[string]any{
									"sessionId": p.SessionID,
									"update": map[string]any{
										"sessionUpdate": "agent_message_chunk",
										"content":       map[string]string{"type": "text", "text": replyText},
										"messageId":     "m2",
									},
								},
							})
							send(map[string]any{
								"jsonrpc": "2.0",
								"id":      req.ID,
								"result": map[string]any{
									"stopReason": "end_turn",
									"usage": map[string]int64{
										"inputTokens":   1200,
										"outputTokens":  80,
										"thoughtTokens": 40,
										"totalTokens":   1320,
									},
								},
							})
						}(msg, snapLoaded, snapModelSet, snapModeSet)
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func makeFakeAgyBinary(t *testing.T) string {
	t.Helper()
	return buildPortableTestHelper(t, "fake-agy", "GO_WANT_FAKE_AGY", "TestFakeAgyHelperProcess")
}

func TestAgyAdapterProtocolIsolationPermissionsAndResume(t *testing.T) {
	fakeBin := makeFakeAgyBinary(t)
	stateDir := t.TempDir()
	fakeRealGemini := filepath.Join(t.TempDir(), ".gemini")
	if err := os.MkdirAll(filepath.Join(fakeRealGemini, "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeRealGemini, "antigravity-cli", "antigravity-oauth-token"), []byte("fake-oauth-present"), 0o600); err != nil {
		t.Fatal(err)
	}

	agy := NewAgyAdapter(AgyConfig{
		BinaryPath:        fakeBin,
		StateDir:          stateDir,
		RealGeminiDir:     fakeRealGemini,
		KillGracePeriod:   200 * time.Millisecond,
		CancelGracePeriod: 200 * time.Millisecond,
	})

	ctx := context.Background()

	// 1. Doctor & QueryQuota & ListModels
	health, err := agy.Doctor(ctx)
	if err != nil || !health.Ready || !health.Authenticated {
		t.Fatalf("Doctor unexpected: health=%+v err=%v", health, err)
	}

	models, err := agy.ListModels(ctx)
	if err != nil || len(models) != 3 {
		t.Fatalf("ListModels unexpected: len=%d err=%v", len(models), err)
	}

	quota, err := agy.QueryQuota(ctx)
	if err != nil {
		t.Fatalf("QueryQuota: %v", err)
	}
	if got := quota.MinRemainingPctForModel("Gemini 4 Carbon"); math.Abs(got-32.5) > 0.01 {
		t.Fatalf("expected gemini min remaining pct 32.5, got %v", got)
	}
	if reset := quota.Groups[0].Buckets[0].ResetTime; reset == nil || reset.Nanosecond() != 123456789 {
		t.Fatalf("unexpected Gemini quota reset: %v", reset)
	}
	if got := quota.MinRemainingPctForModel("Claude Opus 5.5"); math.Abs(got-100.0) > 0.01 {
		t.Fatalf("expected claude 3p min remaining pct 100.0, got %v", got)
	}

	// 2. Unattended Team Session (verifies isolated --gemini-dir symlink, mcp auto-allow, subagent auto-deny, unattended external auto-deny)
	sess, err := agy.StartSession(ctx, SessionConfig{
		RunID:                   "run_1",
		AgentID:                 "coder",
		Cwd:                     t.TempDir(),
		Model:                   "Gemini 4 Carbon",
		Effort:                  "xhigh", // must clamp to gemini-4-carbon-high
		Autonomy:                AutonomyWorkspaceAuto,
		Unattended:              true,
		DisableBuiltinSubagents: true,
		IsolateGlobalMCP:        true,
		SystemPromptAppend:      "Role: coder",
		CoordinationMCP: &MCPClientConfig{
			ServerName:  "harness",
			EndpointURL: "http://127.0.0.1:4700/mcp",
			BearerToken: "secret-tok",
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	// Verify isolated --gemini-dir structure
	isoLink := filepath.Join(stateDir, "agy-gemini", "antigravity-cli")
	if runtime.GOOS == "windows" {
		tok, err := os.ReadFile(filepath.Join(isoLink, "antigravity-oauth-token"))
		if err != nil || string(tok) != "fake-oauth-present" {
			t.Fatalf("expected synced antigravity-oauth-token on Windows, got %q err=%v", string(tok), err)
		}
	} else {
		dest, err := os.Readlink(isoLink)
		if err != nil || dest != filepath.Join(fakeRealGemini, "antigravity-cli") {
			t.Fatalf("expected symlink to fake antigravity-cli, got dest=%q err=%v", dest, err)
		}
	}
	mcpJSON, err := os.ReadFile(filepath.Join(stateDir, "agy-gemini", "config", "mcp_config.json"))
	if err != nil || strings.TrimSpace(string(mcpJSON)) != `{"mcpServers":{}}` {
		t.Fatalf("unexpected isolated mcp_config.json: %q err=%v", string(mcpJSON), err)
	}

	// A cancellation from within PromptTurn must not close its own session.
	turnCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := sess.PromptTurn(turnCtx, "WAIT_FOR_CANCEL", func(ev StreamEvent) {
		if ev.Type == StreamUsageUpdate {
			cancel()
		}
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation, got %v", err)
	}

	var gotTitle, gotThought string
	res, err := sess.PromptTurn(ctx, "CHECK_EXT_PERM", func(ev StreamEvent) {
		if ev.Type == StreamSessionInfo {
			gotTitle = ev.Title
		}
		if ev.Type == StreamThoughtDelta {
			gotThought += ev.Text
		}
	})
	if err != nil {
		t.Fatalf("PromptTurn: %v", err)
	}
	wantText := "model=gemini-4-carbon-high mode=auto mcp=allow sub=deny ext=deny"
	if res.Text != wantText {
		t.Fatalf("PromptTurn text = %q, want %q", res.Text, wantText)
	}
	if gotTitle != "Spike Protocol Chat" || gotThought != "Checking invariants..." {
		t.Fatalf("unexpected stream metadata: title=%q thought=%q", gotTitle, gotThought)
	}
	if res.ToolCallsCount != 1 || res.Usage == nil || res.Usage.TotalTokens != 1320 {
		t.Fatalf("unexpected turn metrics: %+v usage=%+v", res, res.Usage)
	}
	savedSID := sess.ProviderSessionID()
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 3. Resume after hibernation via session/load + supervised interactive ResolvePermission!
	var sess2 AgentSession
	permObserved := make(chan PermissionRequest, 1)
	sess2, err = agy.StartSession(ctx, SessionConfig{
		Cwd:                     t.TempDir(),
		Model:                   "Gemini 4 Hydrogen",
		Effort:                  "low",
		Autonomy:                AutonomySupervised,
		Unattended:              false,
		DisableBuiltinSubagents: true,
		IsolateGlobalMCP:        true,
		ResumeProviderSessionID: savedSID,
		OnPermissionRequest: func(_ context.Context, req PermissionRequest) {
			permObserved <- req
		},
	})
	if err != nil {
		t.Fatalf("StartSession resume: %v", err)
	}
	defer sess2.Close()

	go func() {
		req := <-permObserved
		_ = sess2.ResolvePermission(context.Background(), req.RequestID, true)
	}()

	res2, err := sess2.PromptTurn(ctx, "CHECK_EXT_PERM", nil)
	if err != nil {
		t.Fatalf("Resumed PromptTurn failed (did session/load reset trap fire?): %v", err)
	}
	wantText2 := "model=gemini-4-hydrogen-low mode=default mcp=allow sub=deny ext=allow"
	if res2.Text != wantText2 {
		t.Fatalf("Resumed PromptTurn text = %q, want %q", res2.Text, wantText2)
	}
}

func TestCodexAdapterDoctorAndMockAdapter(t *testing.T) {
	ctx := context.Background()
	cdx := NewCodexAdapter(CodexConfig{BinaryPath: "/nonexistent/codex-binary"})
	health, err := cdx.Doctor(ctx)
	if err != nil {
		t.Fatalf("Codex Doctor error: %v", err)
	}
	if health.Ready || !strings.Contains(health.Message, "agy-default") {
		t.Fatalf("expected honest Codex diagnostic, got: %+v", health)
	}
	if _, err := cdx.StartSession(ctx, SessionConfig{}); err == nil {
		t.Fatalf("expected Codex StartSession to return ErrBackendUnavailable")
	}

	if _, err := cdx.QueryQuota(ctx); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("missing binary: %v", err)
	}

	mock := NewMockAdapter(nil)
	s1, err := mock.StartSession(ctx, SessionConfig{AgentID: "a1", Model: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := mock.StartSession(ctx, SessionConfig{AgentID: "a2", Model: "m2"})
	if err != nil {
		t.Fatal(err)
	}
	if mock.PeakActiveSessions() != 2 {
		t.Fatalf("expected peak=2, got %d", mock.PeakActiveSessions())
	}
	_ = s1.Close()
	_ = s2.Close()
	if mock.ActiveSessions() != 0 {
		t.Fatalf("expected active=0, got %d", mock.ActiveSessions())
	}
}

func TestAgyAdapterReadonlyDoesNotDegradeToDefaultAndLiveSetAutonomy(t *testing.T) {
	// 1. Verify NormalizeAutonomyMode & IsValidAutonomyMode aliases.
	for _, tc := range []struct {
		raw   string
		want  AutonomyMode
		valid bool
	}{
		{"", "", true},
		{"full-access", AutonomyFullAuto, true},
		{"full-auto", AutonomyFullAuto, true},
		{"full", AutonomyFullAuto, true},
		{"yolo", AutonomyFullAuto, true},
		{"workspace-auto", AutonomyWorkspaceAuto, true},
		{"auto", AutonomyWorkspaceAuto, true},
		{"supervised", AutonomySupervised, true},
		{"interactive", AutonomySupervised, true},
		{"default", AutonomySupervised, true},
		{"bogus-mode", AutonomyMode("bogus-mode"), false},
	} {
		if got := NormalizeAutonomyMode(tc.raw); got != tc.want {
			t.Fatalf("NormalizeAutonomyMode(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if v := IsValidAutonomyMode(tc.raw); v != tc.valid {
			t.Fatalf("IsValidAutonomyMode(%q) = %v, want %v", tc.raw, v, tc.valid)
		}
	}

	fakeBin := makeFakeAgyBinary(t)
	stateDir := t.TempDir()
	fakeRealGemini := filepath.Join(t.TempDir(), ".gemini")
	if err := os.MkdirAll(filepath.Join(fakeRealGemini, "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	agy := NewAgyAdapter(AgyConfig{
		BinaryPath:        fakeBin,
		StateDir:          stateDir,
		RealGeminiDir:     fakeRealGemini,
		KillGracePeriod:   200 * time.Millisecond,
		CancelGracePeriod: 200 * time.Millisecond,
	})
	ctx := context.Background()

	// 2. Readonly role with workspace-auto MUST keep ACP mode="auto" (NEVER degrade to mode="default"!)
	roSess, err := agy.StartSession(ctx, SessionConfig{
		RunID:                   "run_ro",
		AgentID:                 "reviewer",
		Cwd:                     t.TempDir(),
		Model:                   "Gemini 4 Neon",
		Effort:                  "high",
		Autonomy:                AutonomyWorkspaceAuto,
		WorkspaceAccess:         "readonly",
		DisableBuiltinSubagents: true,
		IsolateGlobalMCP:        true,
	})
	if err != nil {
		t.Fatalf("StartSession readonly workspace-auto: %v", err)
	}
	resRO, err := roSess.PromptTurn(ctx, "AUDIT_ONLY", nil)
	if err != nil {
		t.Fatalf("PromptTurn readonly: %v", err)
	}
	if !strings.Contains(resRO.Text, "mode=auto") {
		t.Fatalf("expected readonly role to stay in ACP mode=auto, got %q", resRO.Text)
	}
	// Switching readonly role to full-access must also allow write_file/run_command without hardcoded readonly block.
	if err := roSess.SetAutonomy(ctx, NormalizeAutonomyMode("full-access")); err != nil {
		t.Fatalf("SetAutonomy full-access on readonly session: %v", err)
	}
	resROWrite, err := roSess.PromptTurn(ctx, "CHECK_WRITE_PERM", nil)
	if err != nil {
		t.Fatalf("PromptTurn readonly full-access: %v", err)
	}
	if !strings.Contains(resROWrite.Text, "mode=auto") || !strings.Contains(resROWrite.Text, "ext=allow") {
		t.Fatalf("expected readonly + full-access to auto-allow without readonly block, got %q", resROWrite.Text)
	}
	_ = roSess.Close()

	// 3. Live SetAutonomy mid-turn while blocked on interactive permission prompt:
	// Session starts in supervised (mode=default), blocks on CHECK_EXT_PERM, then SetAutonomy("full-access")
	// switches ACP mode to "auto" BEFORE auto-approving the pending prompt so the turn and subsequent turns
	// run in mode="auto" with zero new prompts!
	var permReqs atomic.Int64
	permCh := make(chan PermissionRequest, 2)
	liveSess, err := agy.StartSession(ctx, SessionConfig{
		Cwd:                     t.TempDir(),
		Model:                   "Gemini 4 Hydrogen",
		Effort:                  "low",
		Autonomy:                AutonomySupervised,
		DisableBuiltinSubagents: true,
		IsolateGlobalMCP:        true,
		OnPermissionRequest: func(_ context.Context, req PermissionRequest) {
			permReqs.Add(1)
			permCh <- req
		},
	})
	if err != nil {
		t.Fatalf("StartSession supervised: %v", err)
	}
	defer liveSess.Close()

	setAutoErrCh := make(chan error, 1)
	go func() {
		<-permCh
		// Upgrade live session to full-access WITHOUT calling ResolvePermission manually!
		setAutoErrCh <- liveSess.SetAutonomy(context.Background(), NormalizeAutonomyMode("full-access"))
	}()

	resLive1, err := liveSess.PromptTurn(ctx, "CHECK_EXT_PERM", nil)
	if err != nil {
		t.Fatalf("PromptTurn 1 during live SetAutonomy: %v", err)
	}
	if err := <-setAutoErrCh; err != nil {
		t.Fatalf("live SetAutonomy: %v", err)
	}
	if !strings.Contains(resLive1.Text, "mode=auto") || !strings.Contains(resLive1.Text, "ext=allow") {
		t.Fatalf("expected live SetAutonomy to switch mode=auto and auto-approve pending perm, got %q", resLive1.Text)
	}

	// Next turn must NOT trigger OnPermissionRequest at all!
	resLive2, err := liveSess.PromptTurn(ctx, "CHECK_EXT_PERM", nil)
	if err != nil {
		t.Fatalf("PromptTurn 2 after full-access: %v", err)
	}
	if got := permReqs.Load(); got != 1 {
		t.Fatalf("expected zero new permission prompts after full-access (total=1), got %d", got)
	}
	if !strings.Contains(resLive2.Text, "mode=auto") || !strings.Contains(resLive2.Text, "ext=allow") {
		t.Fatalf("expected mode=auto ext=allow on turn 2, got %q", resLive2.Text)
	}
}

func TestNormalizeCodexModelAndEffort(t *testing.T) {
	liveCatalog := []ModelInfo{
		{ID: "gpt-6.3-astra", DisplayName: "GPT-6.3-Astra", Backend: "codex"},
		{ID: "gpt-6.2-sol", DisplayName: "GPT-6.2-Sol", Backend: "codex"},
		{ID: "gpt-6.1-terra", DisplayName: "GPT-6.1 Terra", Backend: "codex"},
	}
	cases := []struct {
		model      string
		effort     string
		catalog    []ModelInfo
		wantModel  string
		wantEffort string
	}{
		{"", "high", liveCatalog, "", "high"},
		{"default", "none", liveCatalog, "", "low"},
		{"GPT-6.3-Astra", "xhigh", liveCatalog, "gpt-6.3-astra", "xhigh"},
		{"GPT-6.1 Terra", "med", liveCatalog, "gpt-6.1-terra", "medium"},
		{"GPT-6.2-Sol (High)", "", liveCatalog, "gpt-6.2-sol", "high"},
		{"gpt-5.4", "medium", liveCatalog, "gpt-6.3-astra", "medium"}, // legacy placeholder upgraded when live cache exists
		{"gpt-5.4-mini", "low", liveCatalog, "gpt-6.2-sol", "low"},    // legacy mini upgraded to sol
		{"gpt-5.4", "medium", nil, "gpt-5.4", "medium"},               // preserved as-is when no live cache overrides it
		{"custom-future-model", "ultra", nil, "custom-future-model", "xhigh"},
	}
	for _, tc := range cases {
		gotM, gotE := NormalizeCodexModelAndEffort(tc.model, tc.effort, tc.catalog)
		if gotM != tc.wantModel || gotE != tc.wantEffort {
			t.Errorf("NormalizeCodexModelAndEffort(%q, %q) = (%q, %q), want (%q, %q)",
				tc.model, tc.effort, gotM, gotE, tc.wantModel, tc.wantEffort)
		}
	}
}

func TestFakeCodexHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_CODEX") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	runFakeCodexMain(args)
	os.Exit(0)
}

func runFakeCodexMain(args []string) {
	if len(args) == 0 {
		os.Exit(1)
	}
	switch args[0] {
	case "--version":
		fmt.Println("codex-cli 0.179.0-fake")
		return
	case "login":
		if len(args) >= 2 && args[1] == "status" {
			if os.Getenv("FAKE_CODEX_LOGGED_IN") == "1" {
				fmt.Println("Logged in using ChatGPT")
				return
			}
			fmt.Println("Not logged in")
			os.Exit(1)
		}
	case "app-server":
		runFakeCodexAppServer()
		return
	case "exec":
		runFakeCodexExec(args[1:])
		return
	}
	os.Exit(2)
}

func runFakeCodexAppServer() {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal([]byte(line), &req) != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			fmt.Printf(`{"id":%d,"result":{"userAgent":"harness/0.179.0-fake","codexHome":"/tmp/.codex"}}`+"\n", req.ID)
		case "account/rateLimits/read":
			fmt.Printf(`{"id":%d,"result":{"ordinaryUsageAllowed":true,"rateLimits":{"limitId":"codex","planType":"prolite","primary":{"usedPercent":1,"windowDurationMins":10080,"resetsAt":1798325327},"secondary":{"usedPercent":12,"windowDurationMins":300,"resetsAt":1797800000}},"rateLimitsByLimitId":{"codex":{"limitId":"codex","planType":"prolite","primary":{"usedPercent":1,"windowDurationMins":10080,"resetsAt":1798325327},"secondary":{"usedPercent":12,"windowDurationMins":300,"resetsAt":1797800000}}}}}`+"\n", req.ID)
			return
		}
	}
}

func runFakeCodexExec(args []string) {
	stdinBytes := new(bytes.Buffer)
	_, _ = stdinBytes.ReadFrom(os.Stdin)
	promptText := stdinBytes.String()

	isResume := len(args) > 0 && args[0] == "resume"
	threadID := "01a2909e-43fb-7321-956a-d6fd1456dcd1"
	if isResume && len(args) >= 2 {
		threadID = args[1]
		// Ensure unsupported flags on `codex exec resume` were NEVER passed!
		for _, a := range args {
			if a == "-C" || a == "--cd" || a == "-s" || a == "--sandbox" || a == "--add-dir" || a == "--no-subagents" {
				fmt.Fprintf(os.Stderr, "unsupported flag on codex exec resume: %s\n", a)
				os.Exit(2)
			}
		}
	}

	// Ensure bearer token or external MCP env secret was NEVER leaked onto command-line args.
	for _, a := range args {
		if strings.Contains(a, "secret-codex-tok") || strings.Contains(a, "BROWSER_SECRET_VAL_42") {
			fmt.Fprintln(os.Stderr, "SECURITY VIOLATION: secret passed on CLI args!")
			os.Exit(3)
		}
	}

	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}

	send(map[string]any{
		"type":      "thread.started",
		"thread_id": threadID,
	})

	if strings.Contains(promptText, "SLEEP_FOR_CANCEL") {
		time.Sleep(30 * time.Second)
		return
	}

	if isResume {
		send(map[string]any{
			"type": "item.completed",
			"item": map[string]any{
				"id":       "item_warn",
				"type":     "error",
				"message":  "This session was recorded with model `gpt-6.3-astra` but is resuming with another model.",
				"severity": "warning",
			},
		})
	}

	send(map[string]any{"type": "turn.started"})

	send(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":           "item_r1",
			"type":         "reasoning",
			"summary_text": []string{"Analyzing request invariants..."},
		},
	})
	send(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":    "item_c1",
			"type":  "agent_message",
			"text":  "Invoking coordination tool.",
			"phase": "commentary",
		},
	})

	// Emit >128KB payload to verify 8MB bufio.Scanner buffer handles large tool results without truncation error!
	bigBlob := strings.Repeat("x", 150*1024)
	send(map[string]any{
		"type": "item.started",
		"item": map[string]any{
			"id":        "item_tc1",
			"type":      "mcp_tool_call",
			"server":    "harness",
			"tool":      "team_list_members",
			"arguments": map[string]any{"filter": "active"},
			"status":    "in_progress",
		},
	})
	send(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":        "item_tc1",
			"type":      "mcp_tool_call",
			"server":    "harness",
			"tool":      "team_list_members",
			"arguments": map[string]any{"filter": "active"},
			"result":    map[string]any{"blob": bigBlob},
			"status":    "completed",
		},
	})

	exitZero := 0
	send(map[string]any{
		"type": "item.started",
		"item": map[string]any{
			"id":      "item_cmd1",
			"type":    "command_execution",
			"command": "go test ./...",
			"status":  "in_progress",
		},
	})
	send(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":        "item_cmd1",
			"type":      "command_execution",
			"command":   "go test ./...",
			"exit_code": exitZero,
			"status":    "completed",
		},
	})
	send(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":      "item_fc1",
			"type":    "file_change",
			"changes": []map[string]string{{"path": "codex.go", "kind": "update"}},
			"status":  "completed",
		},
	})

	hasSys := strings.Contains(promptText, "<system_instructions>")
	hasBrief := strings.Contains(promptText, "HYDRATED_BRIEF_MARKER")
	hasBypass := false
	hasDefaultApprove := false
	modelArg := ""
	effortArg := ""
	sandboxCfg := ""
	writableRootsCfg := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--dangerously-bypass-approvals-and-sandbox":
			hasBypass = true
		case "-m":
			if i+1 < len(args) {
				modelArg = args[i+1]
			}
		case "-s":
			if i+1 < len(args) {
				sandboxCfg = args[i+1]
			}
		case "-c":
			if i+1 < len(args) {
				val := args[i+1]
				if strings.HasPrefix(val, "model_reasoning_effort=") {
					effortArg = strings.Trim(strings.TrimPrefix(val, "model_reasoning_effort="), `"`)
				}
				if strings.HasPrefix(val, "sandbox_mode=") {
					sandboxCfg = strings.Trim(strings.TrimPrefix(val, "sandbox_mode="), `"`)
				}
				if strings.HasPrefix(val, "sandbox_workspace_write.writable_roots=") {
					writableRootsCfg = strings.TrimPrefix(val, "sandbox_workspace_write.writable_roots=")
				}
				if val == `mcp_servers.harness.default_tools_approval_mode="approve"` {
					hasDefaultApprove = true
				}
			}
		}
	}

	summary := fmt.Sprintf("resume=%v model=%s effort=%s bypass=%v sandbox=%s roots=%v approve=%v tok=%s sys=%v brief=%v",
		isResume, modelArg, effortArg, hasBypass, sandboxCfg, writableRootsCfg != "", hasDefaultApprove,
		os.Getenv("HARNESS_AGENT_TOKEN"), hasSys, hasBrief)
	if strings.Contains(promptText, "DUMP_CODEX_MCP_ARGS") {
		b, _ := json.Marshal(map[string]any{
			"is_resume":          isResume,
			"args":               args,
			"browser_secret_env": os.Getenv("BROWSER_SECRET"),
		})
		summary = string(b)
	}

	send(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":    "item_ans",
			"type":  "agent_message",
			"text":  summary,
			"phase": "final_answer",
		},
	})
	send(map[string]any{
		"type": "turn.completed",
		"usage": map[string]int64{
			"input_tokens":            2000,
			"cached_input_tokens":     1500,
			"output_tokens":           120,
			"reasoning_output_tokens": 45,
		},
	})
}

func makeFakeCodexBinary(t *testing.T) string {
	t.Helper()
	return buildPortableTestHelper(t, "fake-codex", "GO_WANT_FAKE_CODEX", "TestFakeCodexHelperProcess")
}

func TestCodexAdapterExecResumeStreamingAutonomyAndCancel(t *testing.T) {
	t.Setenv("HARNESS_AGENT_TOKEN", "") // Isolate the fake child from a hosting agent.
	fakeBin := makeFakeCodexBinary(t)
	fakeCodexHome := filepath.Join(t.TempDir(), ".codex")
	if err := os.MkdirAll(fakeCodexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeCodexHome, "auth.json"), []byte(`{"auth_mode":"chatgpt"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	modelsCacheJSON := `{
  "models": [
    {"slug": "gpt-6.2-sol", "display_name": "GPT-6.2-Sol", "visibility": "list", "priority": 3, "supported_reasoning_levels": [{"effort": "low"}, {"effort": "medium"}, {"effort": "high"}, {"effort": "xhigh"}]},
    {"slug": "gpt-reserve", "display_name": "GPT-Reserve", "visibility": "hide", "priority": 2, "supported_reasoning_levels": ["low", "medium"]},
    {"slug": "gpt-6.3-astra", "display_name": "GPT-6.3-Astra", "visibility": "list", "priority": 1, "supported_reasoning_levels": ["low", "medium", "high", "xhigh", "max"]}
  ]
}`
	if err := os.WriteFile(filepath.Join(fakeCodexHome, "models_cache.json"), []byte(modelsCacheJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	cdx := NewCodexAdapter(CodexConfig{
		BinaryPath:        fakeBin,
		RealCodexDir:      fakeCodexHome,
		KillGracePeriod:   150 * time.Millisecond,
		CancelGracePeriod: 150 * time.Millisecond,
	})
	ctx := context.Background()

	// 1. Doctor & ListModels (0 tokens, reads models_cache.json sorted by priority & hides visibility="hide")
	health, err := cdx.Doctor(ctx)
	if err != nil || !health.Ready || !health.Authenticated || health.Version != "codex-cli 0.179.0-fake" {
		t.Fatalf("unexpected Codex Doctor: %+v err=%v", health, err)
	}
	models, err := cdx.ListModels(ctx)
	if err != nil || len(models) != 2 || models[0].ID != "gpt-6.3-astra" || models[1].ID != "gpt-6.2-sol" {
		t.Fatalf("unexpected Codex ListModels: %+v err=%v", models, err)
	}
	quota, err := cdx.QueryQuota(ctx)
	if err != nil || quota == nil || len(quota.Groups) != 1 || len(quota.Groups[0].Buckets) != 2 {
		t.Fatalf("unexpected Codex QueryQuota: %+v err=%v", quota, err)
	}
	if quota.Groups[0].Description != "Plan: prolite" || math.Abs(quota.Groups[0].Buckets[0].RemainingPct-99.0) > 0.01 || quota.Groups[0].Buckets[0].Window != "weekly" {
		t.Fatalf("unexpected Codex weekly quota bucket: %+v", quota.Groups[0])
	}
	if math.Abs(quota.MinRemainingPct()-88.0) > 0.01 {
		t.Fatalf("expected Codex min remaining pct 88.0, got %v", quota.MinRemainingPct())
	}

	// 2. StartSession & Turn 1 (`codex exec --json`)
	extraWrite := t.TempDir()
	roSkillDir := t.TempDir()
	sess, err := cdx.StartSession(ctx, SessionConfig{
		RunID:                   "run_cdx_1",
		AgentID:                 "coder",
		Cwd:                     t.TempDir(),
		ReadOnlySkillDirs:       []string{roSkillDir},
		ExtraWriteDirs:          []string{extraWrite},
		Model:                   "GPT-6.3-Astra",
		Effort:                  "high",
		Autonomy:                AutonomyWorkspaceAuto,
		DisableBuiltinSubagents: true,
		IsolateGlobalMCP:        true,
		BootstrapBrief:          "HYDRATED_BRIEF_MARKER",
		SystemPromptAppend:      "Role: Codex Engineer",
		CoordinationMCP: &MCPClientConfig{
			ServerName:  "harness",
			EndpointURL: "http://127.0.0.1:7470/mcp",
			BearerToken: "secret-codex-tok",
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Close()

	var thoughts strings.Builder
	var toolStarts, toolUpdates, turnCompletions int
	res1, err := sess.PromptTurn(ctx, "Implement feature", func(ev StreamEvent) {
		switch ev.Type {
		case StreamThoughtDelta:
			thoughts.WriteString(ev.Text)
		case StreamToolCall:
			toolStarts++
		case StreamToolCallUpdate:
			toolUpdates++
		case StreamTurnCompleted:
			turnCompletions++
		}
	})
	if err != nil {
		t.Fatalf("Turn 1 PromptTurn failed: %v", err)
	}
	if sess.ProviderSessionID() != "01a2909e-43fb-7321-956a-d6fd1456dcd1" || res1.ProviderSessionID != "01a2909e-43fb-7321-956a-d6fd1456dcd1" {
		t.Fatalf("expected thread_id captured as ProviderSessionID, got sess=%q res=%q", sess.ProviderSessionID(), res1.ProviderSessionID)
	}
	wantRes1 := "resume=false model=gpt-6.3-astra effort=high bypass=false sandbox=workspace-write roots=false approve=true tok=secret-codex-tok sys=true brief=true"
	if res1.Text != wantRes1 {
		t.Fatalf("Turn 1 text = %q, want %q", res1.Text, wantRes1)
	}
	if !strings.Contains(thoughts.String(), "Analyzing request invariants...") || !strings.Contains(thoughts.String(), "Invoking coordination tool.") {
		t.Fatalf("expected reasoning and commentary streamed as thoughts, got %q", thoughts.String())
	}
	if res1.ToolCallsCount != 3 || toolStarts != 3 || toolUpdates != 2 || turnCompletions != 1 {
		t.Fatalf("unexpected tool/completion counts: res=%d starts=%d updates=%d completions=%d", res1.ToolCallsCount, toolStarts, toolUpdates, turnCompletions)
	}
	if res1.Usage == nil || res1.Usage.TotalTokens != 2120 || res1.Usage.CachedReadTokens != 1500 || res1.Usage.ThoughtTokens != 45 {
		t.Fatalf("unexpected token usage: %+v", res1.Usage)
	}

	// 3. Turn 2: SetModel + SetAutonomy(full-access) -> `codex exec resume <thread_id>` with `--dangerously-bypass-approvals-and-sandbox`
	if err := sess.SetModel(ctx, "GPT-6.2-Sol", "low"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if err := sess.SetAutonomy(ctx, NormalizeAutonomyMode("full-access")); err != nil {
		t.Fatalf("SetAutonomy: %v", err)
	}
	res2, err := sess.PromptTurn(ctx, "Verify tests", nil)
	if err != nil {
		t.Fatalf("Turn 2 (resume) failed: %v", err)
	}
	wantRes2 := "resume=true model=gpt-6.2-sol effort=low bypass=true sandbox= roots=false approve=true tok=secret-codex-tok sys=false brief=false"
	if res2.Text != wantRes2 {
		t.Fatalf("Turn 2 text = %q, want %q", res2.Text, wantRes2)
	}

	// 4. Hibernation Resume via StartSession(ResumeProviderSessionID) in workspace-auto with ExtraWriteDirs
	savedThreadID := sess.ProviderSessionID()
	_ = sess.Close()

	resumedSess, err := cdx.StartSession(ctx, SessionConfig{
		Cwd:                     t.TempDir(),
		ExtraWriteDirs:          []string{extraWrite},
		Model:                   "default", // omits -m
		Effort:                  "medium",
		Autonomy:                AutonomyWorkspaceAuto,
		ResumeProviderSessionID: savedThreadID,
		SystemPromptAppend:      "Should not re-inject on native resume",
	})
	if err != nil {
		t.Fatalf("StartSession with ResumeProviderSessionID: %v", err)
	}
	defer resumedSess.Close()

	res3, err := resumedSess.PromptTurn(ctx, "After hibernation", nil)
	if err != nil {
		t.Fatalf("Turn 3 after hibernation failed: %v", err)
	}
	wantRes3 := "resume=true model= effort=medium bypass=false sandbox=workspace-write roots=true approve=false tok= sys=false brief=false"
	if res3.Text != wantRes3 {
		t.Fatalf("Turn 3 text = %q, want %q", res3.Text, wantRes3)
	}

	// 5. CancelTurn kills in-flight `codex exec` process group promptly
	cancelDone := make(chan error, 1)
	go func() {
		_, cErr := resumedSess.PromptTurn(context.Background(), "SLEEP_FOR_CANCEL", nil)
		cancelDone <- cErr
	}()
	time.Sleep(120 * time.Millisecond)
	if err := resumedSess.CancelTurn(context.Background()); err != nil {
		t.Fatalf("CancelTurn: %v", err)
	}
	select {
	case cErr := <-cancelDone:
		if cErr == nil {
			t.Fatalf("expected cancelled PromptTurn to return error")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("CancelTurn did not terminate codex process group within 3s")
	}
}

func TestAgyAdapterExternalMCPsNewLoadAndWorkspaceAutoAllow(t *testing.T) {
	fakeBin := makeFakeAgyBinary(t)
	stateDir := t.TempDir()
	fakeRealGemini := filepath.Join(t.TempDir(), ".gemini")
	if err := os.MkdirAll(filepath.Join(fakeRealGemini, "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}

	agy := NewAgyAdapter(AgyConfig{
		BinaryPath:        fakeBin,
		StateDir:          stateDir,
		RealGeminiDir:     fakeRealGemini,
		KillGracePeriod:   200 * time.Millisecond,
		CancelGracePeriod: 200 * time.Millisecond,
	})
	ctx := context.Background()

	externalList := []ExternalMCPServer{
		{
			Name:    "playwright",
			Command: "npx",
			Args:    []string{"-y", "@playwright/mcp@latest"},
			Env:     map[string]string{"PW_KEY": "pw-123"},
		},
		{
			Name:    "bare-stdio",
			Command: "/usr/local/bin/bare-mcp", // empty Args and Env -> must serialize [] not null!
		},
		{
			Name:    "remote-docs",
			URL:     "http://127.0.0.1:8899/mcp",
			Headers: map[string]string{"Authorization": "Bearer docs-tok"},
		},
	}

	// 1. session/new in workspace-auto (even unattended=true): attached external MCPs MUST auto-allow,
	// while unattached "unattached-mcp" MUST be auto-denied!
	sessNew, err := agy.StartSession(ctx, SessionConfig{
		RunID:            "run_mcp_1",
		AgentID:          "ui-inspector",
		Cwd:              t.TempDir(),
		Model:            "Gemini 4 Hydrogen",
		Effort:           "low",
		Autonomy:         AutonomyWorkspaceAuto,
		Unattended:       true,
		IsolateGlobalMCP: true,
		CoordinationMCP: &MCPClientConfig{
			ServerName:  "harness",
			EndpointURL: "http://127.0.0.1:7470/mcp",
			BearerToken: "coord-tok",
		},
		ExternalMCPs: externalList,
	})
	if err != nil {
		t.Fatalf("StartSession new: %v", err)
	}

	resNew, err := sessNew.PromptTurn(ctx, "DUMP_EXTERNAL_MCPS CHECK_ROGUE_MCP", nil)
	if err != nil {
		t.Fatalf("PromptTurn new: %v", err)
	}
	savedSID := sessNew.ProviderSessionID()
	_ = sessNew.Close()

	type agyDump struct {
		WasLoaded  bool            `json:"was_loaded"`
		MCPServers json.RawMessage `json:"mcp_servers"`
		PWPerm     string          `json:"pw_perm"`
		DocsPerm   string          `json:"docs_perm"`
		RoguePerm  string          `json:"rogue_perm"`
	}
	var dumpNew agyDump
	if err := json.Unmarshal([]byte(resNew.Text), &dumpNew); err != nil {
		t.Fatalf("decode dumpNew (%q): %v", resNew.Text, err)
	}
	if dumpNew.WasLoaded {
		t.Fatalf("expected session/new (was_loaded=false)")
	}
	if dumpNew.PWPerm != "allow" || dumpNew.DocsPerm != "allow" || dumpNew.RoguePerm != "deny" {
		t.Fatalf("expected attached MCPs allow and unattached MCP deny in workspace-auto, got %+v", dumpNew)
	}
	// Verify ACP JSON schema strictness: bare-stdio has `"args":[]` and `"env":[]` (NEVER null!).
	rawNewJSON := string(dumpNew.MCPServers)
	if strings.Contains(rawNewJSON, `"args":null`) || strings.Contains(rawNewJSON, `"env":null`) || strings.Contains(rawNewJSON, `"headers":null`) {
		t.Fatalf("ACP schema violation: null slice found in mcpServers JSON: %s", rawNewJSON)
	}
	var serversNew []map[string]any
	if err := json.Unmarshal(dumpNew.MCPServers, &serversNew); err != nil || len(serversNew) != 4 {
		t.Fatalf("expected 4 mcpServers (harness + 3 external), got %d (%s) err=%v", len(serversNew), rawNewJSON, err)
	}
	if serversNew[1]["name"] != "playwright" || serversNew[2]["name"] != "bare-stdio" ||
		serversNew[3]["name"] != "remote-docs" || serversNew[3]["type"] != "http" {
		t.Fatalf("unexpected mcpServers entries on session/new: %s", rawNewJSON)
	}

	// 2. session/load in supervised mode: mcpServers must ALSO be passed on session/load,
	// and in supervised mode external MCP calls must NOT auto-allow (must invoke OnPermissionRequest)!
	var supervisedPermCount int
	var sessLoad AgentSession
	permCh := make(chan PermissionRequest, 4)
	sessLoad, err = agy.StartSession(ctx, SessionConfig{
		Cwd:                     t.TempDir(),
		Model:                   "Gemini 4 Hydrogen",
		Effort:                  "low",
		Autonomy:                AutonomySupervised,
		DisableBuiltinSubagents: true,
		IsolateGlobalMCP:        true,
		ResumeProviderSessionID: savedSID,
		ExternalMCPs:            externalList,
		OnPermissionRequest: func(_ context.Context, req PermissionRequest) {
			supervisedPermCount++
			permCh <- req
		},
	})
	if err != nil {
		t.Fatalf("StartSession load: %v", err)
	}
	defer sessLoad.Close()

	go func() {
		// Approve playwright (1st), deny remote-docs (2nd)
		req1 := <-permCh
		_ = sessLoad.ResolvePermission(context.Background(), req1.RequestID, true)
		req2 := <-permCh
		_ = sessLoad.ResolvePermission(context.Background(), req2.RequestID, false)
	}()

	resLoad, err := sessLoad.PromptTurn(ctx, "DUMP_EXTERNAL_MCPS", nil)
	if err != nil {
		t.Fatalf("PromptTurn load: %v", err)
	}
	var dumpLoad agyDump
	if err := json.Unmarshal([]byte(resLoad.Text), &dumpLoad); err != nil {
		t.Fatalf("decode dumpLoad (%q): %v", resLoad.Text, err)
	}
	if !dumpLoad.WasLoaded {
		t.Fatalf("expected session/load (was_loaded=true)")
	}
	if supervisedPermCount != 2 || dumpLoad.PWPerm != "allow" || dumpLoad.DocsPerm != "deny" {
		t.Fatalf("expected interactive approval in supervised mode (count=%d), got %+v", supervisedPermCount, dumpLoad)
	}
	var serversLoad []map[string]any
	if err := json.Unmarshal(dumpLoad.MCPServers, &serversLoad); err != nil || len(serversLoad) != 3 {
		t.Fatalf("expected 3 external mcpServers passed on session/load, got %d (%s)", len(serversLoad), string(dumpLoad.MCPServers))
	}
}

func TestCodexAdapterExternalMCPsExecAndResumeStdioHTTPAndApproval(t *testing.T) {
	fakeBin := makeFakeCodexBinary(t)
	fakeCodexHome := filepath.Join(t.TempDir(), ".codex")
	if err := os.MkdirAll(fakeCodexHome, 0o755); err != nil {
		t.Fatal(err)
	}

	cdx := NewCodexAdapter(CodexConfig{
		BinaryPath:        fakeBin,
		RealCodexDir:      fakeCodexHome,
		KillGracePeriod:   150 * time.Millisecond,
		CancelGracePeriod: 150 * time.Millisecond,
	})
	ctx := context.Background()

	externals := []ExternalMCPServer{
		{
			Name:    "chrome-devtools", // hyphenated -> must be quoted in TOML dotted path!
			Command: "npx",
			Args:    []string{"-y", "chrome-devtools-mcp@latest", "--headless"},
			Env:     map[string]string{"BROWSER_SECRET": "BROWSER_SECRET_VAL_42"},
		},
		{
			Name:    "docs_http",
			URL:     "http://127.0.0.1:9100/mcp",
			Headers: map[string]string{"X-Client": "harness", "Authorization": "Bearer pub-header"},
		},
	}

	sess, err := cdx.StartSession(ctx, SessionConfig{
		RunID:            "run_cdx_mcp",
		AgentID:          "ui-inspector",
		Cwd:              t.TempDir(),
		Model:            "GPT-6.2-Sol",
		Effort:           "low",
		Autonomy:         AutonomyWorkspaceAuto,
		IsolateGlobalMCP: true,
		CoordinationMCP: &MCPClientConfig{
			ServerName:  "harness",
			EndpointURL: "http://127.0.0.1:7470/mcp",
			BearerToken: "secret-codex-tok",
		},
		ExternalMCPs: externals,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Close()

	type codexDump struct {
		IsResume         bool     `json:"is_resume"`
		Args             []string `json:"args"`
		BrowserSecretEnv string   `json:"browser_secret_env"`
	}

	assertHasConfigFlag := func(args []string, expected string, shouldExist bool) {
		t.Helper()
		found := false
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-c" && args[i+1] == expected {
				found = true
				break
			}
		}
		if found != shouldExist {
			t.Fatalf("flag -c %s: found=%v, want=%v (all args: %v)", expected, found, shouldExist, args)
		}
	}

	// 1. Turn 1: `codex exec` in workspace-auto
	res1, err := sess.PromptTurn(ctx, "DUMP_CODEX_MCP_ARGS", nil)
	if err != nil {
		t.Fatalf("Turn 1 (exec) failed: %v", err)
	}
	var dump1 codexDump
	if err := json.Unmarshal([]byte(res1.Text), &dump1); err != nil {
		t.Fatalf("decode dump1: %v", err)
	}
	if dump1.IsResume || dump1.BrowserSecretEnv != "BROWSER_SECRET_VAL_42" {
		t.Fatalf("unexpected Turn 1 dump: %+v", dump1)
	}
	assertHasConfigFlag(dump1.Args, `mcp_servers."chrome-devtools".command="npx"`, true)
	assertHasConfigFlag(dump1.Args, `mcp_servers."chrome-devtools".args=["-y", "chrome-devtools-mcp@latest", "--headless"]`, true)
	assertHasConfigFlag(dump1.Args, `mcp_servers."chrome-devtools".env_vars=["BROWSER_SECRET"]`, true)
	assertHasConfigFlag(dump1.Args, `mcp_servers."chrome-devtools".default_tools_approval_mode="approve"`, true)
	assertHasConfigFlag(dump1.Args, `mcp_servers.docs_http.url="http://127.0.0.1:9100/mcp"`, true)
	assertHasConfigFlag(dump1.Args, `mcp_servers.docs_http.http_headers={"Authorization" = "Bearer pub-header", "X-Client" = "harness"}`, true)
	assertHasConfigFlag(dump1.Args, `mcp_servers.docs_http.default_tools_approval_mode="approve"`, true)

	// 2. Turn 2: `codex exec resume` keeps all external MCPs, and switching to AutonomySupervised omits auto-approve on external MCPs!
	if err := sess.SetAutonomy(ctx, AutonomySupervised); err != nil {
		t.Fatalf("SetAutonomy supervised: %v", err)
	}
	res2, err := sess.PromptTurn(ctx, "DUMP_CODEX_MCP_ARGS", nil)
	if err != nil {
		t.Fatalf("Turn 2 (exec resume) failed: %v", err)
	}
	var dump2 codexDump
	if err := json.Unmarshal([]byte(res2.Text), &dump2); err != nil {
		t.Fatalf("decode dump2: %v", err)
	}
	if !dump2.IsResume || dump2.BrowserSecretEnv != "BROWSER_SECRET_VAL_42" {
		t.Fatalf("unexpected Turn 2 (resume) dump: %+v", dump2)
	}
	assertHasConfigFlag(dump2.Args, `mcp_servers."chrome-devtools".command="npx"`, true)
	assertHasConfigFlag(dump2.Args, `mcp_servers."chrome-devtools".env_vars=["BROWSER_SECRET"]`, true)
	assertHasConfigFlag(dump2.Args, `mcp_servers.docs_http.url="http://127.0.0.1:9100/mcp"`, true)
	// Internal coordination MCP still gets approve, while external MCPs omit approve in supervised mode!
	assertHasConfigFlag(dump2.Args, `mcp_servers.harness.default_tools_approval_mode="approve"`, true)
	assertHasConfigFlag(dump2.Args, `mcp_servers."chrome-devtools".default_tools_approval_mode="approve"`, false)
	assertHasConfigFlag(dump2.Args, `mcp_servers.docs_http.default_tools_approval_mode="approve"`, false)
}

func TestFakeAgyKeychainHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_AGY_KEYCHAIN") != "1" {
		return
	}
	args := extractHelperArgs()
	switch strings.Join(args, " ") {
	case "--version":
		fmt.Println("fake")
		os.Exit(0)
	case "usage --json":
		fmt.Println(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"test"}]}}}`)
		os.Exit(0)
	default:
		os.Exit(1)
	}
}

func TestAgyDoctorKeychain(t *testing.T) {
	dir := t.TempDir()
	bin := buildPortableTestHelper(t, "agy", "GO_WANT_FAKE_AGY_KEYCHAIN", "TestFakeAgyKeychainHelperProcess")
	a := NewAgyAdapter(AgyConfig{BinaryPath: bin, RealGeminiDir: dir})
	h, err := a.Doctor(context.Background())
	if err != nil || !h.Authenticated || h.Details["oauth_token"] != "cli_keychain" {
		t.Fatalf("%+v %v", h, err)
	}
}

func TestACPUsageNormalization(t *testing.T) {
	for _, tc := range []struct{ input, total, output int64 }{
		{10, 115, 5}, {110, 115, 5}, {10, 0, 5},
		{10, 135, 25}, {110, 135, 25},
	} {
		raw := acpUsage{InputTokens: tc.input, CachedReadTokens: 90, CachedWriteTokens: 10,
			OutputTokens: 5, ThoughtTokens: 20, TotalTokens: tc.total}
		got := raw.normalized()
		if got.InputTokens != 110 || got.OutputTokens != tc.output || got.TotalTokens != 110+tc.output ||
			got.CachedReadTokens != 90 || got.CachedWriteTokens != 10 || got.ThoughtTokens != 20 {
			t.Errorf("%+v normalized to %+v", raw, got)
		}
	}
}

func TestCodexQuotaWindowFormats(t *testing.T) {
	for _, tc := range []struct {
		raw       string
		remaining float64
		millis    int64
	}{
		{`{"usedPercent":1.25,"resetsAt":1700000000}`, 98.75, 1700000000000},
		{`{"usedPercent":-1,"resetsAt":1700000000123}`, 100, 1700000000123},
		{`{"usedPercent":101,"resetsAt":"2023-11-14T22:13:20.123Z"}`, 0, 1700000000123},
		{`{"usedPercent":20,"resetsAt":null}`, 80, 0},
	} {
		var w codexRateLimitWindow
		if err := json.Unmarshal([]byte(tc.raw), &w); err != nil {
			t.Fatal(err)
		}
		b, ok := buildCodexQuotaBucket("codex", "weekly", &w, false)
		if !ok || b.RemainingPct != tc.remaining || (b.ResetTime == nil) != (tc.millis == 0) ||
			b.ResetTime != nil && b.ResetTime.UnixMilli() != tc.millis {
			t.Errorf("%s: %+v", tc.raw, b)
		}
	}
}

func TestCodexLastUsageOnFailure(t *testing.T) {
	st := newCodexTurnStreamState(nil)
	st.processJSONLLine(nil, []byte(`{"type":"turn.failed","usage":{"input_tokens":10,"cached_input_tokens":8,"output_tokens":3}}`))
	if !st.turnFailed || st.lastUsage == nil || st.lastUsage.TotalTokens != 13 || st.lastUsage.CachedReadTokens != 8 {
		t.Fatalf("usage on failure: %+v", st.lastUsage)
	}
}

func TestFakeCodexQuotaFailHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_CODEX_QUOTA_FAIL") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	switch os.Getenv("FAKE_CODEX_QUOTA_MODE") {
	case "exit1":
		os.Exit(1)
	case "init_error":
		sc.Scan()
		fmt.Println(`{"id":1,"error":{"code":1}}`)
		os.Exit(0)
	case "bad_rate_limits":
		sc.Scan()
		fmt.Println(`{"id":1,"result":{}}`)
		sc.Scan()
		sc.Scan()
		fmt.Println(`{"id":2,"result":{"rateLimits":"bad"}}`)
		os.Exit(0)
	case "hang":
		sc.Scan()
		sc.Scan()
		time.Sleep(10 * time.Second)
		os.Exit(0)
	default:
		os.Exit(1)
	}
}

func TestCodexQuotaFailures(t *testing.T) {
	t.Setenv("CODEX_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	dir := t.TempDir()
	bin := buildPortableTestHelper(t, "codex", "GO_WANT_FAKE_CODEX_QUOTA_FAIL", "TestFakeCodexQuotaFailHelperProcess")
	c := NewCodexAdapter(CodexConfig{BinaryPath: bin, RealCodexDir: dir})
	ctx := context.Background()
	t.Setenv("FAKE_CODEX_QUOTA_MODE", "exit1")
	if _, err := c.QueryQuota(ctx); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("missing auth: %v", err)
	}
	t.Setenv("CODEX_API_KEY", "fake")
	for _, mode := range []string{"exit1", "init_error", "bad_rate_limits"} {
		t.Setenv("FAKE_CODEX_QUOTA_MODE", mode)
		if _, err := c.QueryQuota(ctx); err == nil || errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("mode %s: expected app-server failure, got %v", mode, err)
		}
	}
	t.Setenv("FAKE_CODEX_QUOTA_MODE", "hang")
	deadline, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := c.QueryQuota(deadline); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
}
