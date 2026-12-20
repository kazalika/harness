package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/engine"
	"harness/internal/server"
	"harness/internal/store"
	"harness/templates"
)

func mockAdaptersForCLI(script adapter.MockTurnFunc) []adapter.BackendAdapter {
	return []adapter.BackendAdapter{
		adapter.NewNamedMockAdapter("agy", script),
		adapter.NewNamedMockAdapter("codex", script),
	}
}

func TestCLIInitValidateAndDoctor(t *testing.T) {
	home := t.TempDir()
	mocks := mockAdaptersForCLI(nil)

	// 1. harness doctor auto-bootstraps $HARNESS_HOME and prints JSON report with 0 LLM tokens.
	var docOut, docErr bytes.Buffer
	code := runCLI(context.Background(), []string{"--home", home, "doctor", "--json"}, strings.NewReader(""), &docOut, &docErr, mocks)
	if code != 0 {
		t.Fatalf("doctor --json failed (%d): %s", code, docErr.String())
	}
	var rep cliDoctorReport
	if err := json.Unmarshal(docOut.Bytes(), &rep); err != nil {
		t.Fatalf("decode doctor json: %v\nraw: %s", err, docOut.String())
	}
	if !rep.AutoBootstrapped || !rep.ConfigValid || !rep.GitAttributesLF {
		t.Fatalf("unexpected doctor report: %+v", rep)
	}
	if len(rep.SubscriptionQuotas) == 0 {
		t.Fatalf("expected mock subscription quota buckets in doctor report")
	}

	// 2. harness validate passes on clean bootstrapped home.
	var valOut, valErr bytes.Buffer
	if code := runCLI(context.Background(), []string{"validate", "--home", home}, strings.NewReader(""), &valOut, &valErr, mocks); code != 0 {
		t.Fatalf("validate expected 0, got %d: %s", code, valErr.String())
	}

	// 3. Introduce invalid file -> harness validate exits 1.
	badPersona := filepath.Join(home, "personas", "broken.md")
	if err := os.WriteFile(badPersona, []byte("---\nid: mismatch\nname: Broken\ndescription: Broken\n---\nbody\n"), 0o644); err != nil {
		t.Fatalf("write broken persona: %v", err)
	}
	valOut.Reset()
	if code := runCLI(context.Background(), []string{"--home", home, "validate"}, strings.NewReader(""), &valOut, &valErr, mocks); code != 1 {
		t.Fatalf("expected validate exit code 1 on broken persona, got %d", code)
	}
}

func TestCLIUpAttachesToRunningDaemonWithoutPortConflict(t *testing.T) {
	home := t.TempDir()
	if _, err := templates.BootstrapHome(home, false); err != nil {
		t.Fatalf("BootstrapHome: %v", err)
	}
	ws, err := config.Load(home)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.New(filepath.Join(home, "state"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	tok, err := st.EnsureAuthToken()
	if err != nil {
		t.Fatalf("EnsureAuthToken: %v", err)
	}

	mocks := mockAdaptersForCLI(nil)
	eng, err := engine.New(engine.Options{Workspace: ws, Store: st, Adapters: mocks})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	srv, err := server.New(server.Options{Engine: eng, Port: 0, AuthToken: tok})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatalf("srv.Listen: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	// Running `harness up --port <runningPort>` must NOT fail with "address already in use";
	// it must detect our running daemon and print the bootstrap URL cleanly!
	var out, errBuf bytes.Buffer
	code := runCLI(
		context.Background(),
		[]string{"--home", home, "up", "--port", fmt.Sprintf("%d", srv.Port())},
		strings.NewReader(""),
		&out,
		&errBuf,
		mocks,
	)
	if code != 0 {
		t.Fatalf("expected harness up to attach with exit 0, got %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "already running") || !strings.Contains(out.String(), srv.BootstrapURL()) {
		t.Fatalf("expected bootstrap URL in output, got: %s", out.String())
	}
}

func TestCLIChatRunRunsAndBenchZeroTokens(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()

	mocks := mockAdaptersForCLI(func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		// In Team Runs, entry completes immediately so CLI run & bench finish in <50ms.
		if in.Config.CoordinationMCP != nil && in.Config.AgentID != "" && in.Config.AgentID != "chat" {
			_, _, _ = in.CallMCP(ctx, "board_write_artifact", map[string]any{
				"name":    "summary.md",
				"summary": "Automated summary",
				"content": "# Team Deliverable\nDone.\n",
			})
			_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":                "success",
				"summary":               "Completed deterministically in 0 tokens.",
				"recommended_artifacts": []string{"summary.md"},
			})
		}
		return adapter.MockTurnOutput{
			Thought: "Quick check",
			Text:    fmt.Sprintf("Reply(%s/%s)", in.AgentIDOrDefault(), in.Model),
		}, nil
	})

	// 1. Interactive `harness chat -a full-access` session: send prompt -> switch model -> switch autonomy -> quit
	chatInput := "Hello from CLI test\n/model codex/gpt-5.4\n/autonomy supervised\nSecond turn after switch\n/quit\n"
	var chatOut, chatErr bytes.Buffer
	if code := runCLI(context.Background(), []string{"--home", home, "chat", "-a", "full-access", "-C", workDir}, strings.NewReader(chatInput), &chatOut, &chatErr, mocks); code != 0 {
		t.Fatalf("harness chat failed (%d): %s", code, chatErr.String())
	}
	if !strings.Contains(chatOut.String(), "Reply(chat/") || !strings.Contains(chatOut.String(), "switched -> codex / gpt-5.4") || !strings.Contains(chatOut.String(), "switched autonomy -> supervised") {
		t.Fatalf("unexpected chat output:\n%s", chatOut.String())
	}

	// 2. `harness run --team starter-pair --autonomy full-access --goal ... --json`
	var runOut, runErr bytes.Buffer
	if code := runCLI(context.Background(), []string{
		"--home", home, "run",
		"--team", "starter-pair",
		"--autonomy", "full-access",
		"--goal", "Verify CLI team execution",
		"-C", workDir,
		"--json",
	}, strings.NewReader(""), &runOut, &runErr, mocks); code != 0 {
		t.Fatalf("harness run failed (%d): %s", code, runErr.String())
	}
	var parsedRun struct {
		Run          store.RunRecord      `json:"run"`
		ArtifactsDir string               `json:"artifacts_dir"`
		Artifacts    []store.ArtifactMeta `json:"artifacts"`
	}
	if err := json.Unmarshal(runOut.Bytes(), &parsedRun); err != nil {
		t.Fatalf("decode run --json: %v\nraw: %s", err, runOut.String())
	}
	if parsedRun.Run.Status != store.RunStatusCompleted || parsedRun.Run.Autonomy != "full-auto" || len(parsedRun.Artifacts) == 0 {
		t.Fatalf("expected completed full-auto run with summary.md artifact, got %+v", parsedRun)
	}

	// 3. `harness runs list` and `harness runs show <id>`
	var listOut, listErr bytes.Buffer
	if code := runCLI(context.Background(), []string{"--home", home, "runs", "list"}, strings.NewReader(""), &listOut, &listErr, mocks); code != 0 {
		t.Fatalf("harness runs list failed: %s", listErr.String())
	}
	if !strings.Contains(listOut.String(), parsedRun.Run.ID) {
		t.Fatalf("expected run ID %s in runs list:\n%s", parsedRun.Run.ID, listOut.String())
	}

	var showOut, showErr bytes.Buffer
	if code := runCLI(context.Background(), []string{"--home", home, "runs", "show", parsedRun.Run.ID}, strings.NewReader(""), &showOut, &showErr, mocks); code != 0 {
		t.Fatalf("harness runs show failed: %s", showErr.String())
	}
	if !strings.Contains(showOut.String(), "summary.md") {
		t.Fatalf("expected summary.md artifact path in runs show output:\n%s", showOut.String())
	}

	// Compare the starter pair with a test-only second team.
	pair, err := os.ReadFile(filepath.Join(home, "teams", "starter-pair.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	second := strings.Replace(string(pair), "id: starter-pair", "id: test-pair", 1)
	second = strings.Replace(second, "max_total_turns: 12", "max_total_turns: 6", 1)
	if err := os.WriteFile(filepath.Join(home, "teams", "test-pair.yaml"), []byte(second), 0644); err != nil {
		t.Fatal(err)
	}
	var benchOut, benchErr bytes.Buffer
	if code := runCLI(context.Background(), []string{
		"--home", home, "bench",
		"--teams", "starter-pair,test-pair",
		"--goal", "Benchmark the starter pair",
		"-C", workDir,
		"--json",
	}, strings.NewReader(""), &benchOut, &benchErr, mocks); code != 0 {
		t.Fatalf("harness bench failed (%d): %s", code, benchErr.String())
	}
	var benchRep engine.BenchmarkReport
	if err := json.Unmarshal(benchOut.Bytes(), &benchRep); err != nil {
		t.Fatalf("decode bench --json: %v", err)
	}
	if len(benchRep.Results) != 2 {
		t.Fatalf("expected 2 benchmark results, got %d", len(benchRep.Results))
	}

	// 5. `harness runs autonomy <run_id> full-access --agent reviewer` on a paused run
	st, err := store.New(filepath.Join(home, "state"))
	if err != nil {
		t.Fatal(err)
	}
	pausedRec, err := st.CreateRun(store.RunRecord{
		TeamID:        "starter-pair",
		EntryAgentID:  "coder",
		Goal:          "Paused run for CLI autonomy subcommand",
		Cwd:           workDir,
		Autonomy:      "supervised",
		StopCondition: "on_complete",
		Status:        store.RunStatusPaused,
		Agents: map[string]store.AgentStateSnapshot{
			"coder":    {AgentID: "coder", Autonomy: "supervised", Status: store.AgentStatusIdle},
			"reviewer": {AgentID: "reviewer", Autonomy: "supervised", Status: store.AgentStatusIdle},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var autoOut, autoErr bytes.Buffer
	if code := runCLI(context.Background(), []string{
		"--home", home, "runs", "autonomy", pausedRec.ID, "full-access", "--agent", "reviewer",
	}, strings.NewReader(""), &autoOut, &autoErr, mocks); code != 0 {
		t.Fatalf("harness runs autonomy --agent failed (%d): %s", code, autoErr.String())
	}
	checkRec, _ := st.GetRun(pausedRec.ID)
	if checkRec.Agents["reviewer"].Autonomy != "full-auto" || checkRec.Agents["coder"].Autonomy != "supervised" || checkRec.Autonomy != "mixed" {
		t.Fatalf("expected reviewer=full-auto, coder=supervised, run=mixed; got %+v", checkRec)
	}
}

func TestCLIRunsSendAskAndContinueMultiRound(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()

	agyMock := adapter.NewNamedMockAdapter("agy", nil)
	codexMock := adapter.NewNamedMockAdapter("codex", nil)

	agyMock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		switch in.AgentTurnIndex {
		case 1:
			_, _, _ = in.CallMCP(ctx, "board_write_artifact", map[string]any{
				"name":    "notes.md",
				"summary": "Task 1 deliverable",
				"content": "v1 complete\n",
				"mode":    "overwrite",
			})
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "reviewer",
				"summary": "Verify notes.md v1",
			})
			return adapter.MockTurnOutput{Text: "Coder sent Task 1 to reviewer."}, nil
		case 2:
			_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":  "success",
				"summary": "CLI Task 1 completed.",
			})
			return adapter.MockTurnOutput{Text: "CLI Task 1 finalized."}, nil
		case 3:
			_, _, _ = in.CallMCP(ctx, "board_write_artifact", map[string]any{
				"name":    "notes.md",
				"summary": "Task 2 deliverable",
				"content": "v2 complete\n",
				"mode":    "append",
			})
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "reviewer",
				"summary": "Verify notes.md v2",
			})
			return adapter.MockTurnOutput{Text: "Coder sent Task 2 to reviewer."}, nil
		default:
			_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":  "success",
				"summary": "CLI Task 2 completed.",
			})
			return adapter.MockTurnOutput{Text: "CLI Task 2 finalized."}, nil
		}
	})

	agyMock.SetAgentScript("reviewer", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		switch in.AgentTurnIndex {
		case 1:
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "coder",
				"summary": "v1 LGTM",
			})
			return adapter.MockTurnOutput{Text: "Reviewer approved v1."}, nil
		case 2:
			// Q&A round: pure text answer without team_send!
			return adapter.MockTurnOutput{Text: "CLI Q&A answer from @reviewer: notes.md v1 is verified."}, nil
		default:
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "coder",
				"summary": "v2 LGTM",
			})
			return adapter.MockTurnOutput{Text: "Reviewer approved v2."}, nil
		}
	})

	mocks := []adapter.BackendAdapter{agyMock, codexMock}

	// 1. Run Task 1 via `harness run`
	var runOut, runErr bytes.Buffer
	if code := runCLI(context.Background(), []string{
		"--home", home, "run",
		"--team", "starter-pair",
		"--goal", "CLI Task 1",
		"-C", workDir,
		"--max-turns", "4",
		"--json",
	}, strings.NewReader(""), &runOut, &runErr, mocks); code != 0 {
		t.Fatalf("harness run Task 1 failed (%d): %s", code, runErr.String())
	}
	var parsed1 struct {
		Run store.RunRecord `json:"run"`
	}
	if err := json.Unmarshal(runOut.Bytes(), &parsed1); err != nil {
		t.Fatalf("unmarshal Task 1: %v", err)
	}
	runID := parsed1.Run.ID
	if parsed1.Run.Status != store.RunStatusCompleted {
		t.Fatalf("expected Task 1 completed, got %s", parsed1.Run.Status)
	}

	// 2. Enable full-access on the completed run via `harness runs autonomy <id> full-access`
	var autoOut, autoErr bytes.Buffer
	if code := runCLI(context.Background(), []string{
		"--home", home, "runs", "autonomy", runID, "full-access",
	}, strings.NewReader(""), &autoOut, &autoErr, mocks); code != 0 {
		t.Fatalf("harness runs autonomy on completed run failed (%d): %s", code, autoErr.String())
	}

	// 3. Ask @reviewer a question via `harness runs ask <id> "..." --to reviewer`
	var askOut, askErr bytes.Buffer
	if code := runCLI(context.Background(), []string{
		"--home", home, "runs", "ask", runID, "What is in notes.md?", "--to", "reviewer",
	}, strings.NewReader(""), &askOut, &askErr, mocks); code != 0 {
		t.Fatalf("harness runs ask failed (%d): %s", code, askErr.String())
	}
	if !strings.Contains(askOut.String(), "CLI Q&A answer from @reviewer") || !strings.Contains(askOut.String(), "waiting_user") {
		t.Fatalf("expected @reviewer answer and waiting_user in CLI output, got:\n%s", askOut.String())
	}

	// 4. Send Task 2 via `harness runs send <id> "..." --to coder`
	var sendOut, sendErr bytes.Buffer
	if code := runCLI(context.Background(), []string{
		"--home", home, "runs", "send", runID, "Task 2: Deliver v2", "--to", "coder",
	}, strings.NewReader(""), &sendOut, &sendErr, mocks); code != 0 {
		t.Fatalf("harness runs send Task 2 failed (%d): %s", code, sendErr.String())
	}
	if !strings.Contains(sendOut.String(), "CLI Task 2 completed.") || !strings.Contains(sendOut.String(), "turns=7") {
		t.Fatalf("expected Task 2 report and turns=7 in CLI output, got:\n%s", sendOut.String())
	}
}

func TestCLIPack(t *testing.T) {
	home := t.TempDir()
	if _, err := templates.BootstrapHome(home, false); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "pack.tar.gz")
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"export", "-o", file}, 0},
		{[]string{"import", file, "--sha256", "bad"}, 1},
		{[]string{"import", file, "--force"}, 0},
		{[]string{"push", "owner/repo"}, 1},
		{[]string{"pull", "--repo", "--tag", "bad"}, 1},
		{[]string{"export", "--force"}, 2},
	} {
		var out bytes.Buffer
		if code := runCLI(context.Background(), append([]string{"--home", home, "pack"}, tc.args...), strings.NewReader(""), &out, &out, nil); code != tc.code {
			t.Fatalf("%v: code %d: %s", tc.args, code, out.String())
		}
	}
}

func TestCLIPackHelp(t *testing.T) {
	for _, op := range []string{"export", "import", "pull", "push"} {
		for _, arg := range []string{"-h", "--help"} {
			var out bytes.Buffer
			code := runCLI(context.Background(), []string{"--home", t.TempDir(), "pack", op, arg}, strings.NewReader(""), &out, &out, nil)
			if code != 0 || !strings.Contains(out.String(), "harness pack "+op+" ") {
				t.Errorf("%s %s: code %d: %s", op, arg, code, out.String())
			}
		}
	}
}
