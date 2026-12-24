package adapter

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func buildSyntheticACPStream(chunks int) []byte {
	var buf bytes.Buffer
	buf.Grow(chunks * 220)
	buf.WriteString(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-bench","update":{"sessionUpdate":"session_info_update","title":"Bench Session"}}}` + "\n")
	for i := 0; i < chunks; i++ {
		switch i % 10 {
		case 0, 1, 2, 3:
			fmt.Fprintf(&buf, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-bench","update":{"sessionUpdate":"agent_thought_chunk","messageId":"m-%d","content":{"type":"text","text":"Analyzing step %d and verifying invariants..."}}}}`+"\n", i, i)
		case 4, 5, 6, 7:
			fmt.Fprintf(&buf, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-bench","update":{"sessionUpdate":"agent_message_chunk","messageId":"a-%d","content":{"type":"text","text":"Implemented change chunk %d cleanly. "}}}}`+"\n", i, i)
		case 8:
			fmt.Fprintf(&buf, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-bench","update":{"sessionUpdate":"tool_call","toolCallId":"tc_%d","name":"run_command","status":"running","kind":"execute","title":"go test ./...","args":{"CommandLine":"go test ./..."}}}}`+"\n", i)
			fmt.Fprintf(&buf, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-bench","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc_%d","name":"run_command","status":"completed","kind":"execute","title":"go test ./...","content":[{"type":"text","text":"ok harness/internal/adapter 0.39s"}]}}}`+"\n", i)
		case 9:
			fmt.Fprintf(&buf, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-bench","update":{"sessionUpdate":"usage_update","used":%d,"size":1048576,"_meta":{"antigravity":{"turnUsage":{"inputTokens":%d,"outputTokens":%d,"cachedReadTokens":8000,"thoughtTokens":120,"totalTokens":%d}}}}}}`+"\n", 10000+i*10, 12000+i, 200+i, 20200+i*2)
		}
	}
	return buf.Bytes()
}

func buildSyntheticCodexStream(items int) []byte {
	var buf bytes.Buffer
	buf.Grow(items * 260)
	buf.WriteString(`{"type":"thread.started","thread_id":"01a2909e-43fb-7321-956a-d6fd1456dcd1"}` + "\n")
	buf.WriteString(`{"type":"turn.started"}` + "\n")
	for i := 0; i < items; i++ {
		switch i % 8 {
		case 0, 1:
			fmt.Fprintf(&buf, `{"type":"item.updated","item":{"id":"r_%d","type":"reasoning","summary_text":["Checking invariants and protocol constraints step %d."]}}`+"\n", i, i)
		case 2:
			fmt.Fprintf(&buf, `{"type":"item.completed","item":{"id":"c_%d","type":"agent_message","phase":"commentary","text":"Running verification checks for batch %d."}}`+"\n", i, i)
		case 3:
			fmt.Fprintf(&buf, `{"type":"item.started","item":{"id":"cmd_%d","type":"command_execution","command":"go test -count=1 ./internal/adapter","status":"in_progress"}}`+"\n", i)
			fmt.Fprintf(&buf, `{"type":"item.completed","item":{"id":"cmd_%d","type":"command_execution","command":"go test -count=1 ./internal/adapter","exit_code":0,"aggregated_output":"ok harness/internal/adapter 0.41s\n","status":"completed"}}`+"\n", i)
		case 4:
			fmt.Fprintf(&buf, `{"type":"item.started","item":{"id":"mcp_%d","type":"mcp_tool_call","server":"harness","tool":"board_read_artifact","arguments":{"name":"campaign-plan.md"},"status":"in_progress"}}`+"\n", i)
			fmt.Fprintf(&buf, `{"type":"item.completed","item":{"id":"mcp_%d","type":"mcp_tool_call","server":"harness","tool":"board_read_artifact","arguments":{"name":"campaign-plan.md"},"result":{"content":[{"type":"text","text":"OK"}]},"status":"completed"}}`+"\n", i)
		case 5:
			fmt.Fprintf(&buf, `{"type":"item.completed","item":{"id":"fc_%d","type":"file_change","changes":[{"path":"internal/adapter/agy.go","kind":"update"}],"status":"completed"}}`+"\n", i)
		case 6, 7:
			fmt.Fprintf(&buf, `{"type":"item.completed","item":{"id":"ans_%d","type":"agent_message","phase":"final_answer","text":"Verified step %d with zero regressions."}}`+"\n", i, i)
		}
	}
	buf.WriteString(`{"type":"turn.completed","usage":{"input_tokens":31535,"cached_input_tokens":29644,"cache_write_input_tokens":0,"output_tokens":710,"reasoning_output_tokens":180}}` + "\n")
	return buf.Bytes()
}

func BenchmarkAgyReadLoopStream1000(b *testing.B) {
	payload := buildSyntheticACPStream(1000)
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var events int
		sess := &agySession{
			pendingRPCs: make(map[string]chan rpcMessage),
			pendingPerm: make(map[string]chan bool),
			readerDone:  make(chan struct{}),
			activeTurn: &activeTurnState{
				seenToolCalls: make(map[string]bool),
				handler: func(ev StreamEvent) {
					events++
				},
			},
		}
		sess.readLoop(bytes.NewReader(payload))
		if events != 1101 || sess.activeTurn.toolCallsCount != 100 {
			b.Fatalf("unexpected ACP stream totals: events=%d toolCalls=%d", events, sess.activeTurn.toolCallsCount)
		}
	}
}

func BenchmarkAgyHandleSessionUpdateTextChunk(b *testing.B) {
	rawParams := json.RawMessage(`{"sessionId":"sid-bench","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-42","content":{"type":"text","text":"Implemented stream parser optimization with zero regressions."}}}`)
	var count int
	sess := &agySession{
		activeTurn: &activeTurnState{
			seenToolCalls: make(map[string]bool),
			handler: func(ev StreamEvent) {
				count++
			},
		},
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(rawParams)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sess.activeTurn.textBuilder.Reset()
		sess.handleSessionUpdate(rawParams)
	}
	if count == 0 {
		b.Fatal("expected events")
	}
}

func BenchmarkAgyHandleSessionUpdateToolCall(b *testing.B) {
	rawCall := json.RawMessage(`{"sessionId":"sid-bench","update":{"sessionUpdate":"tool_call","toolCallId":"tc_1","name":"run_command","status":"running","kind":"execute","title":"go test ./...","args":{"CommandLine":"go test ./..."}}}`)
	rawUpdate := json.RawMessage(`{"sessionId":"sid-bench","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc_1","name":"run_command","status":"completed","kind":"execute","title":"go test ./..."}}`)
	var count int
	sess := &agySession{
		activeTurn: &activeTurnState{
			seenToolCalls: make(map[string]bool),
			handler: func(ev StreamEvent) {
				count++
			},
		},
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(rawCall) + len(rawUpdate)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sess.handleSessionUpdate(rawCall)
		sess.handleSessionUpdate(rawUpdate)
	}
	if count == 0 {
		b.Fatal("expected events")
	}
}

func BenchmarkParseAgyUsageJSON(b *testing.B) {
	raw := []byte(`{"conversation_id":"","status":"SUCCESS","command":{"name":"usage","data":{"description":"Quota","groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.325,"reset_time":"2026-12-18T22:06:21.123456789Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.985,"reset_time":"2026-12-18T01:55:00Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1}]}]}}}`)
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		snap, err := ParseAgyUsageJSON(raw)
		if err != nil || snap == nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCodexScannerStream1000(b *testing.B) {
	payload := buildSyntheticCodexStream(1000)
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var events int
		sess := &codexSession{}
		st := newCodexTurnStreamState(func(ev StreamEvent) {
			events++
		})
		scanner := bufio.NewScanner(bytes.NewReader(payload))
		scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 || line[0] != '{' {
				continue
			}
			st.processJSONLLine(sess, line)
		}
		if err := scanner.Err(); err != nil {
			b.Fatal(err)
		}
		if events != 1251 || st.toolCallsCount != 375 {
			b.Fatalf("unexpected codex stream totals: events=%d toolCalls=%d", events, st.toolCallsCount)
		}
	}
}

func BenchmarkCodexBoundedStream1000(b *testing.B) {
	payload := buildSyntheticCodexStream(1000)
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var events int
		sess := &codexSession{}
		st := newCodexTurnStreamState(func(ev StreamEvent) {
			events++
		})
		if err := readCodexJSONLStream(bytes.NewReader(payload), sess, st); err != nil {
			b.Fatal(err)
		}
		if events != 1251 || st.toolCallsCount != 375 {
			b.Fatalf("unexpected codex bounded stream totals: events=%d toolCalls=%d", events, st.toolCallsCount)
		}
	}
}

func BenchmarkCodexProcessJSONLLineCommand(b *testing.B) {
	lineStarted := []byte(`{"type":"item.started","item":{"id":"cmd_1","type":"command_execution","command":"go test -count=1 ./internal/adapter","status":"in_progress"}}`)
	lineDone := []byte(`{"type":"item.completed","item":{"id":"cmd_1","type":"command_execution","command":"go test -count=1 ./internal/adapter","exit_code":0,"aggregated_output":"ok harness/internal/adapter 0.41s\n","status":"completed"}}`)
	sess := &codexSession{}
	var events int
	st := newCodexTurnStreamState(func(ev StreamEvent) {
		events++
	})
	b.ReportAllocs()
	b.SetBytes(int64(len(lineStarted) + len(lineDone)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st.processJSONLLine(sess, lineStarted)
		st.processJSONLLine(sess, lineDone)
	}
	if events == 0 {
		b.Fatal("expected events")
	}
}

func BenchmarkCodexBuildTurnArgsAndEnv(b *testing.B) {
	fakeHome := b.TempDir()
	cacheJSON := `{"models":[{"slug":"gpt-6.3-astra","display_name":"GPT-6.3-Astra","visibility":"list","priority":1,"supported_reasoning_levels":["low","medium","high","xhigh"]},{"slug":"gpt-6.2-sol","display_name":"GPT-6.2-Sol","visibility":"list","priority":2,"supported_reasoning_levels":["low","medium","high","xhigh"]},{"slug":"gpt-6.1-terra","display_name":"GPT-6.1 Terra","visibility":"list","priority":3,"supported_reasoning_levels":["low","medium","high","xhigh"]},{"slug":"gpt-6-luna","display_name":"GPT-6-Luna","visibility":"list","priority":4,"supported_reasoning_levels":["low","medium","high","xhigh"]}]}`
	if err := os.WriteFile(filepath.Join(fakeHome, "models_cache.json"), []byte(cacheJSON), 0o644); err != nil {
		b.Fatal(err)
	}
	ad := NewCodexAdapter(CodexConfig{RealCodexDir: fakeHome})
	sess := &codexSession{
		adapter: ad,
		cfg: SessionConfig{
			RunID:                   "run_bench",
			AgentID:                 "coder",
			Cwd:                     fakeHome,
			ExtraWriteDirs:          []string{fakeHome},
			DisableBuiltinSubagents: true,
			IsolateGlobalMCP:        true,
			CoordinationMCP: &MCPClientConfig{
				ServerName:  "harness",
				EndpointURL: "http://127.0.0.1:7470/mcp",
				BearerToken: "bench-tok",
			},
			ExternalMCPs: []ExternalMCPServer{
				{
					Name:    "playwright",
					Command: "npx",
					Args:    []string{"-y", "@playwright/mcp@latest"},
					Env:     map[string]string{"PW_KEY": "123"},
				},
			},
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		args, env := sess.buildTurnArgsAndEnv("01a2909e-43fb-7321-956a-d6fd1456dcd1", true, "GPT-6.3-Astra", "high", AutonomyWorkspaceAuto)
		if len(args) == 0 || len(env) == 0 {
			b.Fatal("empty args/env")
		}
	}
}
