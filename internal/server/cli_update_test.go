package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/engine"
	"harness/internal/store"
)

type serverFakeCLIAdapter struct {
	name string

	mu          sync.Mutex
	info        adapter.CLIInstallInfo
	models      []adapter.ModelInfo
	turnStarted chan struct{}
	turnRelease chan struct{}
}

func (f *serverFakeCLIAdapter) Name() string { return f.name }
func (f *serverFakeCLIAdapter) Doctor(_ context.Context) (adapter.BackendHealth, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return adapter.BackendHealth{Backend: f.name, Ready: true, Version: f.info.CurrentVersion, Authenticated: true}, nil
}
func (f *serverFakeCLIAdapter) ListModels(_ context.Context) ([]adapter.ModelInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]adapter.ModelInfo, len(f.models))
	copy(out, f.models)
	return out, nil
}
func (f *serverFakeCLIAdapter) QueryQuota(_ context.Context) (*adapter.QuotaSnapshot, error) {
	return nil, nil
}
func (f *serverFakeCLIAdapter) StartSession(_ context.Context, _ adapter.SessionConfig) (adapter.AgentSession, error) {
	return &serverFakeCLISession{parent: f}, nil
}
func (f *serverFakeCLIAdapter) InspectCLI(_ context.Context) (adapter.CLIInstallInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info, nil
}
func (f *serverFakeCLIAdapter) UpdateCLI(_ context.Context, onLine func(line string)) error {
	if onLine != nil {
		onLine("downloading " + f.name + " 2.0.0")
		onLine("installed " + f.name + " 2.0.0")
	}
	f.mu.Lock()
	f.info.CurrentVersion = f.name + " 2.0.0"
	f.models = []adapter.ModelInfo{{ID: f.name + "-next", DisplayName: "Next Model", Backend: f.name}}
	f.mu.Unlock()
	return nil
}
func (f *serverFakeCLIAdapter) InvalidateModelCache() {}

type serverFakeCLISession struct {
	parent *serverFakeCLIAdapter
}

func (s *serverFakeCLISession) ProviderSessionID() string { return "sid-1" }
func (s *serverFakeCLISession) PromptTurn(ctx context.Context, _ string, _ adapter.StreamHandler) (adapter.TurnResult, error) {
	s.parent.mu.Lock()
	st := s.parent.turnStarted
	rel := s.parent.turnRelease
	s.parent.mu.Unlock()
	if st != nil {
		select {
		case st <- struct{}{}:
		default:
		}
	}
	if rel != nil {
		select {
		case <-rel:
		case <-ctx.Done():
			return adapter.TurnResult{}, ctx.Err()
		}
	}
	return adapter.TurnResult{ProviderSessionID: "sid-1", Text: "ok", StopReason: "end_turn"}, nil
}
func (s *serverFakeCLISession) SetModel(_ context.Context, _, _ string) error           { return nil }
func (s *serverFakeCLISession) SetAutonomy(_ context.Context, _ adapter.AutonomyMode) error { return nil }
func (s *serverFakeCLISession) ResolvePermission(_ context.Context, _ string, _ bool) error { return nil }
func (s *serverFakeCLISession) CancelTurn(_ context.Context) error                      { return nil }
func (s *serverFakeCLISession) Close() error                                            { return nil }

func TestServerCLIEndpointsAndCatalogUpdatedBroadcast(t *testing.T) {
	home := t.TempDir()
	if _, err := config.EnsureHome(home); err != nil {
		t.Fatalf("EnsureHome: %v", err)
	}
	ws, err := config.Load(home)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.New(home)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}

	agyAd := &serverFakeCLIAdapter{
		name: "agy",
		info: adapter.CLIInstallInfo{
			Backend:        "agy",
			Installed:      true,
			BinaryPath:     "/srv/u/.local/bin/agy",
			ResolvedPath:   "/srv/u/.local/bin/agy",
			CurrentVersion: "agy 1.6.4",
			Origin:         adapter.CLIOriginStandalone,
			ManagedBy:      "standalone",
			CanAutoUpdate:  true,
			UpgradeHint:    "agy update",
		},
		models: []adapter.ModelInfo{{ID: "agy-old", DisplayName: "Old", Backend: "agy"}},
	}
	codexAd := &serverFakeCLIAdapter{
		name: "codex",
		info: adapter.CLIInstallInfo{
			Backend:        "codex",
			Installed:      true,
			BinaryPath:     "/usr/local/bin/codex",
			ResolvedPath:   "/usr/local/lib/node_modules/@openai/codex/bin/codex",
			CurrentVersion: "codex 0.179.0",
			Origin:         adapter.CLIOriginNpm,
			ManagedBy:      "npm",
			CanAutoUpdate:  false,
			UpgradeHint:    "npm i -g @openai/codex",
		},
	}

	eng, err := engine.New(engine.Options{
		Workspace:      ws,
		Store:          st,
		Adapters:       []adapter.BackendAdapter{agyAd, codexAd},
		CoalesceWindow: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	srv, err := New(Options{Engine: eng, Port: 0})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	authReq := func(method, path string) *http.Request {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+srv.AuthToken())
		return req
	}

	// 1. GET /api/system/cli lists both providers cleanly.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, authReq("GET", "/api/system/cli"))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/system/cli status = %d: %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Providers []engine.CLIProviderStatus `json:"providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode providers: %v", err)
	}
	if len(listResp.Providers) != 2 || listResp.Providers[0].Backend != "agy" || !listResp.Providers[0].CanAutoUpdate || listResp.Providers[1].Origin != adapter.CLIOriginNpm {
		t.Fatalf("unexpected providers response: %+v", listResp.Providers)
	}

	// 2. Invalid backend -> 400 Bad Request.
	recBad := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBad, authReq("POST", "/api/system/cli/invalid/update"))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid backend status = %d, want 400", recBad.Code)
	}

	// 3. Non-standalone (npm) codex -> 409 Conflict with upgrade_hint.
	recNpm := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recNpm, authReq("POST", "/api/system/cli/codex/update"))
	if recNpm.Code != http.StatusConflict || !strings.Contains(recNpm.Body.String(), "npm i -g @openai/codex") {
		t.Fatalf("npm update status=%d body=%s", recNpm.Code, recNpm.Body.String())
	}

	// 4. Active agy turn -> 409 Conflict with active_turns=1.
	chatRec, err := eng.CreateChat(context.Background(), engine.CreateChatParams{
		Title: "Busy", Cwd: t.TempDir(), Backend: "agy", Model: "agy-old",
	})
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	turnStarted := make(chan struct{}, 1)
	turnRelease := make(chan struct{})
	agyAd.mu.Lock()
	agyAd.turnStarted = turnStarted
	agyAd.turnRelease = turnRelease
	agyAd.mu.Unlock()
	turnDone := make(chan struct{})
	go func() {
		_, _ = eng.SendChatMessage(context.Background(), chatRec.ID, "busy")
		close(turnDone)
	}()
	<-turnStarted

	recBusy := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBusy, authReq("POST", "/api/system/cli/agy/update"))
	if recBusy.Code != http.StatusConflict || !strings.Contains(recBusy.Body.String(), `"active_turns":1`) {
		t.Fatalf("busy update status=%d body=%s", recBusy.Code, recBusy.Body.String())
	}

	close(turnRelease)
	<-turnDone
	agyAd.mu.Lock()
	agyAd.turnStarted = nil
	agyAd.turnRelease = nil
	agyAd.mu.Unlock()

	// 5. Idle agy update -> 200 SSE stream with log + done events AND global catalog_updated event!
	globalCh, cancelGlobal := st.SubscribeAll()
	defer cancelGlobal()

	recOK := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recOK, authReq("POST", "/api/system/cli/agy/update"))
	if recOK.Code != http.StatusOK {
		t.Fatalf("idle update status=%d body=%s", recOK.Code, recOK.Body.String())
	}
	if ct := recOK.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}

	var sawLog, sawDone bool
	var doneModels []adapter.ModelInfo
	scanner := bufio.NewScanner(recOK.Body)
	var curEvent string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			curEvent = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			raw := strings.TrimPrefix(line, "data: ")
			switch curEvent {
			case "log":
				if strings.Contains(raw, "downloading agy 2.0.0") {
					sawLog = true
				}
			case "done":
				var payload struct {
					OK     bool                `json:"ok"`
					Models []adapter.ModelInfo `json:"models"`
				}
				if err := json.Unmarshal([]byte(raw), &payload); err == nil && payload.OK {
					sawDone = true
					doneModels = payload.Models
				}
			}
		}
	}
	if !sawLog || !sawDone || len(doneModels) != 1 || doneModels[0].ID != "agy-next" {
		t.Fatalf("unexpected SSE stream: sawLog=%v sawDone=%v models=%+v", sawLog, sawDone, doneModels)
	}

	// Verify global catalog_updated broadcast arrived!
	foundCatalog := false
	deadline := time.After(2 * time.Second)
	for !foundCatalog {
		select {
		case ev := <-globalCh:
			if ev.Type == "catalog_updated" {
				foundCatalog = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for global catalog_updated event")
		}
	}

	// 6. Draining daemon rejects CLI updates with 503.
	eng.BeginDrain(false)
	recDrain := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recDrain, authReq("POST", "/api/system/cli/agy/update"))
	if recDrain.Code != http.StatusServiceUnavailable {
		t.Fatalf("draining update status = %d, want 503", recDrain.Code)
	}
}
