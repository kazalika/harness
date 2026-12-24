package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBoundedLineReaderOversizedDrainAndLargeLines(t *testing.T) {
	// 1. Line >8 MiB (old bufio.Scanner limit) MUST be parsed cleanly under 16 MiB cap.
	payload9MB := strings.Repeat("x", 9<<20)
	line9MB := `{"type":"item.completed","item":{"id":"big_1","type":"command_execution","command":"echo big","aggregated_output":"` + payload9MB + `","exit_code":0,"status":"completed"}}` + "\n"
	lineFinal := `{"type":"item.completed","item":{"id":"ans_1","type":"agent_message","phase":"final_answer","text":"after-9mb"}}` + "\n"

	sess := &codexSession{}
	var gotEvents []StreamEvent
	st := newCodexTurnStreamState(func(ev StreamEvent) {
		gotEvents = append(gotEvents, ev)
	})
	if err := readCodexJSONLStream(strings.NewReader(line9MB+lineFinal), sess, st); err != nil {
		t.Fatalf("readCodexJSONLStream 9 MiB line failed: %v", err)
	}
	if st.toolCallsCount != 1 {
		t.Fatalf("expected 1 tool call from 9 MiB line, got %d", st.toolCallsCount)
	}
	if got := st.finalText(); got != "after-9mb" {
		t.Fatalf("expected finalText %q, got %q", "after-9mb", got)
	}

	// 2. Line >16 MiB (above maxAdapterLineBytes) MUST be drained cleanly without OOM or aborting subsequent lines.
	oversized18MB := `{"type":"item.completed","item":{"id":"huge_1","type":"command_execution","command":"cat huge","aggregated_output":"` + strings.Repeat("y", 18<<20) + `"}}` + "\n"
	afterHuge := `{"type":"item.completed","item":{"id":"ans_2","type":"agent_message","phase":"final_answer","text":"survived-18mb"}}` + "\n"

	st2 := newCodexTurnStreamState(nil)
	if err := readCodexJSONLStream(strings.NewReader(oversized18MB+afterHuge), sess, st2); err != nil {
		t.Fatalf("readCodexJSONLStream 18 MiB line should drain cleanly, got error: %v", err)
	}
	if st2.toolCallsCount != 0 {
		t.Fatalf("expected oversized line to be skipped (0 tool calls), got %d", st2.toolCallsCount)
	}
	if got := st2.finalText(); got != "survived-18mb" {
		t.Fatalf("expected finalText %q after draining 18 MiB line, got %q", "survived-18mb", got)
	}

	// 3. Agy readLoop MUST also drain >16 MiB lines cleanly and continue processing subsequent ACP updates.
	agyHuge := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + strings.Repeat("z", 18<<20) + `"}}}}` + "\n"
	agyAfter := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"agy-survived"}}}}` + "\n"

	var agyText strings.Builder
	agySess := &agySession{
		pendingRPCs: make(map[string]chan rpcMessage),
		pendingPerm: make(map[string]chan bool),
		readerDone:  make(chan struct{}),
		activeTurn: &activeTurnState{
			seenToolCalls: make(map[string]bool),
			handler: func(ev StreamEvent) {
				if ev.Type == StreamTextDelta {
					agyText.WriteString(ev.Text)
				}
			},
		},
	}
	agySess.readLoop(strings.NewReader(agyHuge + agyAfter))
	if got := agyText.String(); got != "agy-survived" {
		t.Fatalf("expected agy readLoop to survive >16 MiB line and read %q, got %q", "agy-survived", got)
	}
}

func TestAgySetAutonomyValidationAndRollback(t *testing.T) {
	// 1. Uninitialized session (empty sessionID) must fail without mutating autonomy or unblocking pendingPerm.
	permCh := make(chan bool, 1)
	s := &agySession{
		cfg:         SessionConfig{Autonomy: AutonomySupervised},
		pendingRPCs: make(map[string]chan rpcMessage),
		pendingPerm: map[string]chan bool{"req-1": permCh},
		readerDone:  make(chan struct{}),
	}
	if err := s.SetAutonomy(context.Background(), AutonomyFullAuto); err == nil {
		t.Fatal("expected error when sessionID is empty")
	}
	if got := s.getAutonomy(); got != AutonomySupervised {
		t.Fatalf("expected autonomy to remain %q on error, got %q", AutonomySupervised, got)
	}
	select {
	case v := <-permCh:
		t.Fatalf("pending permission must NOT be unblocked on SetAutonomy error (got %v)", v)
	default:
	}

	// 2. When session/set_mode fails via RPC error, autonomy must NOT be mutated and pendingPerm must NOT unblock.
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	s2 := &agySession{
		cfg:         SessionConfig{Autonomy: AutonomySupervised},
		stdin:       pw,
		stderr:      &limitedBuffer{max: 1024},
		sessionID:   "sid-rollback",
		pendingRPCs: make(map[string]chan rpcMessage),
		pendingPerm: map[string]chan bool{"req-2": permCh},
		readerDone:  make(chan struct{}),
	}

	// Fake server that rejects session/set_mode with JSON-RPC error.
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		lr := newBoundedLineReader(pr, 64*1024)
		line, _, err := lr.readLine()
		if err != nil {
			return
		}
		var req rpcMessage
		if json.Unmarshal(bytes.TrimSpace(line), &req) != nil {
			return
		}
		s2.dispatchIncoming(rpcMessage{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32000, Message: "mode change rejected"},
		})
	}()

	err := s2.SetAutonomy(context.Background(), AutonomyFullAuto)
	<-serverDone
	if err == nil || !strings.Contains(err.Error(), "mode change rejected") {
		t.Fatalf("expected RPC error from SetAutonomy, got %v", err)
	}
	if got := s2.getAutonomy(); got != AutonomySupervised {
		t.Fatalf("expected autonomy rollback to %q after RPC error, got %q", AutonomySupervised, got)
	}
	select {
	case v := <-permCh:
		t.Fatalf("pending permission must NOT be unblocked when session/set_mode fails (got %v)", v)
	default:
	}
}

func TestAgyCancelTurnRespectsContextAndWakesPromptly(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	go func() { _, _ = io.Copy(io.Discard, pr) }()

	turnDone := make(chan struct{})
	s := &agySession{
		adapter:    NewAgyAdapter(AgyConfig{CancelGracePeriod: 2 * time.Second}),
		stdin:      pw,
		sessionID:  "sid-cancel",
		waitDone:   make(chan struct{}),
		readerDone: make(chan struct{}),
		activeTurn: &activeTurnState{done: turnDone},
	}

	// 1. Canceled context must return immediately instead of sleeping for CancelGracePeriod.
	cCtx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := s.CancelTurn(cCtx); err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("CancelTurn took too long with canceled ctx: %v", elapsed)
	}

	// 2. Closing turnDone must wake CancelTurn immediately without waiting for CancelGracePeriod.
	go func() {
		time.Sleep(15 * time.Millisecond)
		s.turnMu.Lock()
		s.activeTurn = nil
		s.turnMu.Unlock()
		close(turnDone)
	}()
	start = time.Now()
	if err := s.CancelTurn(context.Background()); err != nil {
		t.Fatalf("CancelTurn failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("CancelTurn did not wake promptly on turnDone: %v", elapsed)
	}
}

func TestAgyResolveBinaryLocalBinFallback(t *testing.T) {
	fakeHome := t.TempDir()
	localBin := filepath.Join(fakeHome, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	binName := "agy"
	if runtime.GOOS == "windows" {
		binName = "agy.exe"
	}
	fakeAgy := filepath.Join(localBin, binName)
	if err := os.WriteFile(fakeAgy, []byte("fake-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("PATH", t.TempDir()) // empty PATH

	ad := NewAgyAdapter(AgyConfig{})
	got, err := ad.resolveBinary()
	if err != nil {
		t.Fatalf("resolveBinary fallback failed: %v", err)
	}
	if got != fakeAgy {
		t.Fatalf("expected %q, got %q", fakeAgy, got)
	}
}

func TestCodexModelsCacheHitAndInvalidation(t *testing.T) {
	fakeHome := t.TempDir()
	cachePath := filepath.Join(fakeHome, "models_cache.json")
	writeCache := func(slug, disp string, modOffset time.Duration) {
		t.Helper()
		raw := fmt.Sprintf(`{"models":[{"slug":%q,"display_name":%q,"visibility":"list","priority":1,"supported_reasoning_levels":["low","high"]}]}`, slug, disp)
		if err := os.WriteFile(cachePath, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		if modOffset != 0 {
			ts := time.Now().Add(modOffset)
			if err := os.Chtimes(cachePath, ts, ts); err != nil {
				t.Fatal(err)
			}
		}
	}

	ad := NewCodexAdapter(CodexConfig{RealCodexDir: fakeHome})

	// 1. Initial read populates cache.
	writeCache("gpt-model-a", "GPT Model A", 0)
	m1, err := ad.ListModels(context.Background())
	if err != nil || len(m1) != 1 || m1[0].ID != "gpt-model-a" {
		t.Fatalf("initial ListModels unexpected: %+v, err=%v", m1, err)
	}
	// Mutating returned slice must NOT corrupt internal cache!
	m1[0].ID = "mutated"
	m1[0].AllowedEfforts[0] = "mutated"
	m1Again, _ := ad.ListModels(context.Background())
	if len(m1Again) != 1 || m1Again[0].ID != "gpt-model-a" || m1Again[0].AllowedEfforts[0] != "low" {
		t.Fatalf("caller mutation leaked into cache: %+v", m1Again)
	}

	// 2. Size change invalidates cache.
	writeCache("gpt-model-longer-b", "GPT Model Longer B", 0)
	m2, _ := ad.ListModels(context.Background())
	if len(m2) != 1 || m2[0].ID != "gpt-model-longer-b" {
		t.Fatalf("size change did not invalidate cache: %+v", m2)
	}

	// 3. Same-size content change with updated mtime invalidates cache.
	writeCache("gpt-model-longer-c", "GPT Model Longer C", 2*time.Second)
	m3, _ := ad.ListModels(context.Background())
	if len(m3) != 1 || m3[0].ID != "gpt-model-longer-c" {
		t.Fatalf("mtime change did not invalidate cache: %+v", m3)
	}

	// 4. File removal invalidates cache and falls back to DefaultCodexModels.
	if err := os.Remove(cachePath); err != nil {
		t.Fatal(err)
	}
	if cached := ad.readCachedModels(); cached != nil {
		t.Fatalf("expected nil cached models after file deletion, got %+v", cached)
	}
	m4, _ := ad.ListModels(context.Background())
	if len(m4) != len(DefaultCodexModels()) {
		t.Fatalf("expected DefaultCodexModels fallback after deletion, got %d models", len(m4))
	}

	// 5. Recreating file repopulates cache cleanly + concurrent access is race-free.
	writeCache("gpt-model-d", "GPT Model D", 4*time.Second)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				got, err := ad.ListModels(context.Background())
				if err != nil || len(got) != 1 || got[0].ID != "gpt-model-d" {
					t.Errorf("concurrent ListModels got %+v, err=%v", got, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestCodexProcessJSONLLineNilSessionGuard(t *testing.T) {
	st := newCodexTurnStreamState(nil)
	// Must not panic when sess is nil on thread.started!
	st.processJSONLLine(nil, []byte(`{"type":"thread.started","thread_id":"thr-123"}`))
	st.processJSONLLine(nil, []byte(`{"type":"item.completed","item":{"id":"a1","type":"agent_message","text":"ok"}}`))
	if got := st.finalText(); got != "ok" {
		t.Fatalf("expected %q, got %q", "ok", got)
	}
}

func TestStreamEventBackwardCompatAndToolOutputSeam(t *testing.T) {
	// Leaving ToolResult nil must omit tool_result completely from wire JSON.
	ev := StreamEvent{
		Type:       StreamToolCallUpdate,
		ToolCallID: "tc-1",
		ToolStatus: "completed",
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal StreamEvent: %v", err)
	}
	if strings.Contains(string(raw), "tool_result") {
		t.Fatalf("expected tool_result omitted when nil, got %s", string(raw))
	}

	// Populating ToolResult must round-trip cleanly without breaking existing fields.
	exitCode := 0
	evWithOut := StreamEvent{
		Type:       StreamToolCallUpdate,
		ToolCallID: "tc-2",
		ToolStatus: "completed",
		ToolResult: &ToolOutputChunk{
			Output:    "hello stdout\n",
			Stream:    "stdout",
			ExitCode:  &exitCode,
			Truncated: false,
		},
	}
	raw2, err := json.Marshal(evWithOut)
	if err != nil {
		t.Fatalf("marshal StreamEvent with ToolResult: %v", err)
	}
	var decoded StreamEvent
	if err := json.Unmarshal(raw2, &decoded); err != nil {
		t.Fatalf("unmarshal StreamEvent with ToolResult: %v", err)
	}
	if decoded.ToolResult == nil || decoded.ToolResult.Output != "hello stdout\n" || decoded.ToolResult.ExitCode == nil || *decoded.ToolResult.ExitCode != 0 {
		t.Fatalf("unexpected decoded ToolResult: %+v", decoded.ToolResult)
	}
}

func TestACPAndCodexParserExactParity(t *testing.T) {
	// 1. Verify extractACPTextContent fast path matches encoding/json on tricky cases.
	contentCases := []string{
		`{"type":"text","text":"simple hello"}`,
		`{"text":"reversed","type":"text"}`,
		`{"text":""}`,
		`{"type":"text"}`,
		`{}`,
		`{"type":"text","text":"escaped \"quotes\" and \n newline and \\ slash"}`,
		`{"type":"text","text":"unicode \u0041 \u2603 привет 🚀"}`,
		`{"other":{"text":"nested-must-ignore"},"text":"outer-real"}`,
		`{"other":{"text":"nested-only"}}`,
		`{"text":"first","text":"second"}`,
		`{"type":"text","meta":[1,2,3],"text":"with-array-sibling"}`,
		`[{"type":"text","text":"part1-"},{"type":"text","text":"part2"}]`,
		`"bare simple string"`,
		`"bare \"escaped\"\nstring"`,
		`{"type":"text","text":"broken`,
		`null`,
		``,
	}
	referenceExtract := func(raw []byte) string {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			return ""
		}
		switch trimmed[0] {
		case '{':
			var obj struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(trimmed, &obj); err == nil {
				return obj.Text
			}
		case '[':
			var arr []struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(trimmed, &arr); err == nil {
				var sb strings.Builder
				for _, item := range arr {
					sb.WriteString(item.Text)
				}
				return sb.String()
			}
		case '"':
			var str string
			if err := json.Unmarshal(trimmed, &str); err == nil {
				return str
			}
		}
		return ""
	}
	for _, raw := range contentCases {
		got := extractACPTextContent([]byte(raw))
		want := referenceExtract([]byte(raw))
		if got != want {
			t.Errorf("extractACPTextContent(%s) = %q, want %q", raw, got, want)
		}
	}

	// 2. Verify marshalSingleStringJSONObject matches json.Marshal(map[string]string{...}) byte-for-byte.
	valCases := []string{
		"go test -count=1 ./internal/adapter",
		`echo "hello" && cat a\b`,
		"a < b && c > d",
		"line1\nline2\ttab\x00nul",
		"привет мир 🚀",
		"u2028\u2028u2029\u2029",
	}
	for _, v := range valCases {
		for _, kv := range [][2]string{{"command", `{"command":`}, {"query", `{"query":`}} {
			want, err := json.Marshal(map[string]string{kv[0]: v})
			if err != nil {
				t.Fatal(err)
			}
			got := marshalSingleStringJSONObject(kv[1], v)
			if !bytes.Equal(got, want) {
				t.Errorf("marshalSingleStringJSONObject(%q, %q) = %s, want %s", kv[0], v, string(got), string(want))
			}
		}
	}

	// 3. Full-stream ACP transcript parity check on buildSyntheticACPStream(1000).
	acpPayload := buildSyntheticACPStream(1000)
	acpCounts := make(map[StreamEventType]int)
	acpSess := &agySession{
		pendingRPCs: make(map[string]chan rpcMessage),
		pendingPerm: make(map[string]chan bool),
		readerDone:  make(chan struct{}),
		activeTurn: &activeTurnState{
			seenToolCalls: make(map[string]bool),
			handler: func(ev StreamEvent) {
				acpCounts[ev.Type]++
				if ev.Type == StreamToolCall && string(ev.ToolArgs) != `{"CommandLine":"go test ./..."}` {
					t.Errorf("unexpected ACP ToolArgs: %s", string(ev.ToolArgs))
				}
			},
		},
	}
	acpSess.readLoop(bytes.NewReader(acpPayload))
	if acpCounts[StreamSessionInfo] != 1 ||
		acpCounts[StreamThoughtDelta] != 400 ||
		acpCounts[StreamTextDelta] != 400 ||
		acpCounts[StreamToolCall] != 100 ||
		acpCounts[StreamToolCallUpdate] != 100 ||
		acpCounts[StreamUsageUpdate] != 100 {
		t.Fatalf("unexpected ACP event counts: %+v", acpCounts)
	}
	if acpSess.activeTurn.toolCallsCount != 100 {
		t.Fatalf("expected 100 distinct ACP tool calls, got %d", acpSess.activeTurn.toolCallsCount)
	}
	if acpSess.activeTurn.lastUsage == nil || acpSess.activeTurn.lastUsage.OutputTokens == 0 {
		t.Fatalf("expected final ACP usage populated, got %+v", acpSess.activeTurn.lastUsage)
	}

	// 4. Full-stream Codex transcript parity check on buildSyntheticCodexStream(1000).
	codexPayload := buildSyntheticCodexStream(1000)
	codexCounts := make(map[StreamEventType]int)
	codexSess := &codexSession{}
	codexSt := newCodexTurnStreamState(func(ev StreamEvent) {
		codexCounts[ev.Type]++
		if ev.ToolName == "command_execution" && string(ev.ToolArgs) != `{"command":"go test -count=1 ./internal/adapter"}` {
			t.Errorf("unexpected Codex command ToolArgs: %s", string(ev.ToolArgs))
		}
	})
	if err := readCodexJSONLStream(bytes.NewReader(codexPayload), codexSess, codexSt); err != nil {
		t.Fatalf("readCodexJSONLStream failed: %v", err)
	}
	if codexSess.ProviderSessionID() != "01a2909e-43fb-7321-956a-d6fd1456dcd1" {
		t.Fatalf("unexpected codex thread id: %q", codexSess.ProviderSessionID())
	}
	if codexCounts[StreamThoughtDelta] != 375 || // 250 reasoning + 125 commentary
		codexCounts[StreamTextDelta] != 250 ||
		codexCounts[StreamToolCall] != 375 || // 125 cmd + 125 mcp + 125 file_change
		codexCounts[StreamToolCallUpdate] != 250 || // 125 cmd + 125 mcp completed
		codexCounts[StreamUsageUpdate] != 1 {
		t.Fatalf("unexpected Codex event counts: %+v", codexCounts)
	}
	if codexSt.toolCallsCount != 375 {
		t.Fatalf("expected 375 distinct Codex tool calls, got %d", codexSt.toolCallsCount)
	}
	if codexSt.lastUsage == nil || codexSt.lastUsage.InputTokens != 31535 || codexSt.lastUsage.OutputTokens != 710 {
		t.Fatalf("unexpected final Codex usage: %+v", codexSt.lastUsage)
	}
}

func TestBoundedLineReaderBoundaries(t *testing.T) {
	// Exact boundary, oversized in middle, and EOF without trailing newline.
	input := "12345\n" + strings.Repeat("A", 120) + "\n" + "tail-no-nl"
	lr := newBoundedLineReader(strings.NewReader(input), 10)

	l1, ov1, err1 := lr.readLine()
	if err1 != nil || ov1 || string(l1) != "12345\n" {
		t.Fatalf("line1 = (%q, %v, %v), want (%q, false, nil)", string(l1), ov1, err1, "12345\n")
	}
	l2, ov2, err2 := lr.readLine()
	if err2 != nil || !ov2 || len(l2) != 0 {
		t.Fatalf("line2 = (%q, %v, %v), want (\"\", true, nil)", string(l2), ov2, err2)
	}
	l3, ov3, err3 := lr.readLine()
	if err3 != io.EOF || ov3 || string(l3) != "tail-no-nl" {
		t.Fatalf("line3 = (%q, %v, %v), want (%q, false, io.EOF)", string(l3), ov3, err3, "tail-no-nl")
	}

	// Oversized final line at EOF without newline.
	lr2 := newBoundedLineReader(strings.NewReader(strings.Repeat("B", 50)), 10)
	l4, ov4, err4 := lr2.readLine()
	if err4 != io.EOF || !ov4 || len(l4) != 0 {
		t.Fatalf("oversized EOF = (%q, %v, %v), want (\"\", true, io.EOF)", string(l4), ov4, err4)
	}
}

func TestAgyPromptTurnSerializesConcurrentCalls(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	s := &agySession{
		adapter:     NewAgyAdapter(AgyConfig{}),
		stdin:       pw,
		stderr:      &limitedBuffer{max: 1024},
		sessionID:   "sid-serial",
		pendingRPCs: make(map[string]chan rpcMessage),
		pendingPerm: make(map[string]chan bool),
		waitDone:    make(chan struct{}),
		readerDone:  make(chan struct{}),
	}

	// Server handles two sequential session/prompt RPCs and verifies they never overlap.
	serverErr := make(chan error, 1)
	go func() {
		lr := newBoundedLineReader(pr, 64*1024)
		for i := 0; i < 2; i++ {
			line, _, err := lr.readLine()
			if err != nil {
				serverErr <- err
				return
			}
			var req rpcMessage
			if err := json.Unmarshal(bytes.TrimSpace(line), &req); err != nil {
				serverErr <- err
				return
			}
			var params struct {
				Prompt []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(req.Params, &params)
			tag := "unknown"
			if len(params.Prompt) > 0 {
				tag = params.Prompt[0].Text
			}
			time.Sleep(15 * time.Millisecond)
			s.handleSessionUpdate(json.RawMessage(fmt.Sprintf(`{"sessionId":"sid-serial","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"reply:%s"}}}`, tag)))
			s.dispatchIncoming(rpcMessage{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(`{"stopReason":"end_turn"}`),
			})
		}
		serverErr <- nil
	}()

	var wg sync.WaitGroup
	results := make([]string, 2)
	errs := make([]error, 2)
	for i, prompt := range []string{"turn-A", "turn-B"} {
		wg.Add(1)
		go func(idx int, p string) {
			defer wg.Done()
			res, err := s.PromptTurn(context.Background(), p, nil)
			results[idx] = res.Text
			errs[idx] = err
		}(i, prompt)
	}
	wg.Wait()
	if err := <-serverErr; err != nil {
		t.Fatalf("fake server error: %v", err)
	}
	for i, want := range []string{"reply:turn-A", "reply:turn-B"} {
		if errs[i] != nil {
			t.Fatalf("PromptTurn %d error: %v", i, errs[i])
		}
		if results[i] != want {
			t.Fatalf("PromptTurn %d text = %q, want %q (concurrent PromptTurn corrupted activeTurn!)", i, results[i], want)
		}
	}
}
