package adapter

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateToolOutputBoundariesAndUTF8(t *testing.T) {
	// 1. Within limit: unchanged.
	exact := strings.Repeat("a", MaxToolOutputBytes)
	out, trunc := TruncateToolOutput(exact, MaxToolOutputBytes)
	if trunc || out != exact {
		t.Fatalf("exact boundary should not truncate: trunc=%v len=%d", trunc, len(out))
	}

	// 2. Oversized ASCII: head + omission marker + tail, bounded by MaxToolOutputBytes.
	headMarker := "HEAD_START_12345\n"
	tailMarker := "\nTAIL_END_67890"
	bigASCII := headMarker + strings.Repeat("x", 64*1024) + tailMarker
	out, trunc = TruncateToolOutput(bigASCII, MaxToolOutputBytes)
	if !trunc {
		t.Fatal("expected truncation for 64 KiB output")
	}
	if len(out) > MaxToolOutputBytes {
		t.Fatalf("truncated length %d exceeds max %d", len(out), MaxToolOutputBytes)
	}
	if !strings.HasPrefix(out, headMarker) {
		t.Fatalf("expected head preserved, got prefix %q", out[:min(len(out), 32)])
	}
	if !strings.HasSuffix(out, tailMarker) {
		t.Fatalf("expected tail preserved, got suffix %q", out[max(0, len(out)-32):])
	}
	if !strings.Contains(out, "[обрезано ") {
		t.Fatalf("expected omission marker in truncated output")
	}

	// 3. Oversized multi-byte UTF-8 (Cyrillic 2-byte + emoji 4-byte): never split a rune.
	unit := "Привет🚀мир!"
	bigUTF8 := strings.Repeat(unit, 4000)
	for _, limit := range []int{MaxToolOutputBytes, 1024, 129, 31, 10} {
		got, wasTrunc := TruncateToolOutput(bigUTF8, limit)
		if !wasTrunc {
			t.Fatalf("limit=%d: expected truncated=true", limit)
		}
		if len(got) > limit {
			t.Fatalf("limit=%d: len(got)=%d exceeds limit", limit, len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("limit=%d: truncated string contains invalid UTF-8", limit)
		}
	}
}

func TestAgyToolCallUpdateResultExtraction(t *testing.T) {
	var events []StreamEvent
	sess := &agySession{
		pendingRPCs: make(map[string]chan rpcMessage),
		pendingPerm: make(map[string]chan bool),
		readerDone:  make(chan struct{}),
		activeTurn: &activeTurnState{
			seenToolCalls: make(map[string]bool),
			handler: func(ev StreamEvent) {
				events = append(events, ev)
			},
		},
	}

	hugeOut := "BEGIN_LOG\n" + strings.Repeat("line of verbose build output\n", 2000) + "END_LOG\n"
	hugeJSON, _ := json.Marshal(hugeOut)

	lines := []string{
		// Status-only tool_call has no ToolResult.
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"tc1","name":"run_command","status":"running","kind":"execute"}}}`,
		// tool_call_update with rawOutput object (stdout + stderr + exitCode).
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc1","name":"run_command","status":"completed","rawOutput":{"stdout":"ok\n","stderr":"warn\n","exitCode":0}}}}`,
		// tool_call_update with ACP nested content blocks & terminal exitCode.
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc2","name":"run_command","status":"failed","content":[{"type":"content","content":{"type":"text","text":"compile failed"}},{"type":"terminal","output":"exit status 2","exitCode":2}]}}}`,
		// tool_call_update with oversized rawOutput string (>24 KiB) must be truncated before emitting.
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc3","name":"run_command","status":"completed","rawOutput":` + string(hugeJSON) + `}}}`,
		// Status-only tool_call_update must keep ToolResult nil.
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc4","name":"read_file","status":"completed"}}}`,
	}

	sess.readLoop(strings.NewReader(strings.Join(lines, "\n") + "\n"))

	if len(events) != 5 {
		t.Fatalf("expected 5 events, got %d", len(events))
	}
	if events[0].ToolResult != nil {
		t.Fatalf("event 0 should have nil ToolResult, got %+v", events[0].ToolResult)
	}
	r1 := events[1].ToolResult
	if r1 == nil || r1.Stream != "combined" || r1.ExitCode == nil || *r1.ExitCode != 0 || r1.Output != "ok\nwarn\n" || r1.Truncated {
		t.Fatalf("unexpected r1: %+v", r1)
	}
	r2 := events[2].ToolResult
	if r2 == nil || r2.ExitCode == nil || *r2.ExitCode != 2 || !strings.Contains(r2.Output, "compile failed") || !strings.Contains(r2.Output, "exit status 2") {
		t.Fatalf("unexpected r2: %+v", r2)
	}
	r3 := events[3].ToolResult
	if r3 == nil || !r3.Truncated || len(r3.Output) > MaxToolOutputBytes {
		t.Fatalf("expected truncated r3 <= %d bytes, got %+v (len=%d)", MaxToolOutputBytes, r3, len(r3.Output))
	}
	if !strings.HasPrefix(r3.Output, "BEGIN_LOG\n") || !strings.HasSuffix(r3.Output, "END_LOG\n") {
		t.Fatalf("head+tail not preserved in r3")
	}
	if events[4].ToolResult != nil {
		t.Fatalf("status-only update must have nil ToolResult, got %+v", events[4].ToolResult)
	}
}

func TestCodexToolResultExtractionAndIncrementalUpdates(t *testing.T) {
	var events []StreamEvent
	st := newCodexTurnStreamState(func(ev StreamEvent) {
		events = append(events, ev)
	})

	hugeCmdOut := "START_BUILD\n" + strings.Repeat("compiling pkg...\n", 3000) + "BUILD_FAIL\n"
	hugeJSON, _ := json.Marshal(hugeCmdOut)

	stream := strings.Join([]string{
		// 1. command_execution started -> updated (incremental) -> completed (with exit_code).
		`{"type":"item.started","item":{"id":"cmd_1","type":"command_execution","command":"go test ./...","status":"in_progress"}}`,
		`{"type":"item.updated","item":{"id":"cmd_1","type":"command_execution","command":"go test ./...","aggregated_output":"=== RUN TestA\n","status":"in_progress"}}`,
		`{"type":"item.completed","item":{"id":"cmd_1","type":"command_execution","command":"go test ./...","aggregated_output":"=== RUN TestA\n--- PASS: TestA\n","exit_code":0,"status":"completed"}}`,
		// 2. mcp_tool_call with structured text result.
		`{"type":"item.started","item":{"id":"mcp_1","type":"mcp_tool_call","server":"harness","tool":"ping","arguments":{"x":1},"status":"in_progress"}}`,
		`{"type":"item.completed","item":{"id":"mcp_1","type":"mcp_tool_call","server":"harness","tool":"ping","arguments":{"x":1},"result":{"content":[{"type":"text","text":"PONG_ACK:42"}]},"status":"completed"}}`,
		// 3. mcp_tool_call with error object.
		`{"type":"item.completed","item":{"id":"mcp_err","type":"mcp_tool_call","server":"harness","tool":"bad","error":{"message":"boom failure"},"status":"failed"}}`,
		// 4. Oversized command_execution output must be truncated to <= MaxToolOutputBytes.
		`{"type":"item.completed","item":{"id":"cmd_big","type":"command_execution","command":"make all","aggregated_output":` + string(hugeJSON) + `,"exit_code":1,"status":"failed"}}`,
	}, "\n") + "\n"

	if err := readCodexJSONLStream(bytes.NewBufferString(stream), &codexSession{}, st); err != nil {
		t.Fatalf("readCodexJSONLStream: %v", err)
	}
	if len(events) != 7 {
		t.Fatalf("expected 7 events, got %d", len(events))
	}

	// cmd_1 started: no output yet.
	if events[0].Type != StreamToolCall || events[0].ToolResult != nil {
		t.Fatalf("cmd_1 started unexpected: %+v", events[0])
	}
	// cmd_1 updated: incremental output captured!
	if events[1].Type != StreamToolCallUpdate || events[1].ToolResult == nil || events[1].ToolResult.Output != "=== RUN TestA\n" {
		t.Fatalf("cmd_1 updated unexpected: %+v", events[1])
	}
	// cmd_1 completed: full output + exit_code 0.
	if events[2].Type != StreamToolCallUpdate || events[2].ToolResult == nil || events[2].ToolResult.ExitCode == nil || *events[2].ToolResult.ExitCode != 0 {
		t.Fatalf("cmd_1 completed unexpected: %+v", events[2])
	}
	// mcp_1 completed: result text extracted.
	if events[4].ToolResult == nil || events[4].ToolResult.Output != "PONG_ACK:42" || events[4].ToolResult.Stream != "stdout" {
		t.Fatalf("mcp_1 completed unexpected: %+v", events[4].ToolResult)
	}
	// mcp_err single-event completed: StreamToolCall carries stderr error.
	if events[5].Type != StreamToolCall || events[5].ToolStatus != "failed" || events[5].ToolResult == nil || events[5].ToolResult.Stream != "stderr" || events[5].ToolResult.Output != "boom failure" {
		t.Fatalf("mcp_err unexpected: %+v", events[5])
	}
	// cmd_big: truncated head+tail + exit_code 1.
	rb := events[6].ToolResult
	if rb == nil || !rb.Truncated || len(rb.Output) > MaxToolOutputBytes || rb.ExitCode == nil || *rb.ExitCode != 1 {
		t.Fatalf("cmd_big unexpected: %+v", rb)
	}
	if !strings.HasPrefix(rb.Output, "START_BUILD\n") || !strings.HasSuffix(rb.Output, "BUILD_FAIL\n") {
		t.Fatalf("cmd_big head+tail lost")
	}
}

func TestToolOutputSnapshotReplacementMetadata(t *testing.T) {
	// Long stderr snapshot (>24 KiB) sets Truncated=true and Stream="stderr".
	hugeErr := strings.Repeat("stderr warning line\n", 2000)
	first := buildToolOutputChunk(hugeErr, "stderr", nil)
	if first == nil || !first.Truncated || first.Stream != "stderr" {
		t.Fatalf("expected truncated stderr first snapshot, got %+v", first)
	}
	firstWire, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal first: %v", err)
	}
	if !strings.Contains(string(firstWire), `"truncated":true`) || !strings.Contains(string(firstWire), `"stream":"stderr"`) {
		t.Fatalf("expected truncated+stderr on wire, got %s", firstWire)
	}

	// Short replacement snapshot (e.g. final command result) clears Truncated (omitted under omitempty)
	// and sets its own Stream + ExitCode.
	zero := 0
	second := buildToolOutputChunk("final", "stdout", &zero)
	if second == nil || second.Truncated || second.Stream != "stdout" || second.ExitCode == nil || *second.ExitCode != 0 {
		t.Fatalf("expected clean short second snapshot, got %+v", second)
	}
	secondWire, err := json.Marshal(second)
	if err != nil {
		t.Fatalf("marshal second: %v", err)
	}
	if strings.Contains(string(secondWire), `"truncated"`) {
		t.Fatalf("expected truncated=false omitted via omitempty on wire, got %s", secondWire)
	}

	// Metadata/exit-code-only update carries empty Output so clients preserve prior output & metadata.
	statusOnly := buildToolOutputChunk("", "", &zero)
	if statusOnly == nil || statusOnly.Output != "" || statusOnly.Stream != "" || statusOnly.Truncated || statusOnly.ExitCode == nil || *statusOnly.ExitCode != 0 {
		t.Fatalf("expected status-only exit_code chunk, got %+v", statusOnly)
	}
}

func TestToolOutputParseDepthCap(t *testing.T) {
	// Shallow nesting (depth 3) still extracts inner text cleanly.
	shallow := []byte(`{"result":{"result":{"content":[{"type":"text","text":"shallow ok"}]}}}`)
	out, stream, _ := parseStructuredOutput(shallow)
	if out != "shallow ok" || stream != "stdout" {
		t.Fatalf("shallow nested parse = (%q, %q), want (\"shallow ok\", \"stdout\")", out, stream)
	}

	// Deeply nested {"content": ...} beyond maxToolOutputParseDepth must bail out cleanly.
	deepContent := `"too deep"`
	for i := 0; i < 20; i++ {
		deepContent = `{"type":"content","content":` + deepContent + `}`
	}
	if cOut, _, _ := parseACPContentBlocks([]byte(deepContent)); cOut != "" {
		t.Fatalf("expected depth-capped ACP content parse to bail out, got %q", cOut)
	}

	// Deeply nested {"result": ...} beyond maxToolOutputParseDepth must NOT recurse past depth 8
	// (it falls back to compact JSON at depth 7 without unmarshaling deeper levels).
	deepResult := `{"text":"hidden"}`
	for i := 0; i < 20; i++ {
		deepResult = `{"result":` + deepResult + `}`
	}
	rOut, _, _ := parseStructuredOutput([]byte(deepResult))
	if rOut == "hidden" {
		t.Fatalf("expected depth cap to stop before extracting depth-20 text, got %q", rOut)
	}
}
