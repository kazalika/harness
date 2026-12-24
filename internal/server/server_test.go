package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/engine"
	"harness/internal/mcp"
	"harness/internal/server"
	"harness/internal/store"
	"harness/templates"
)

type testHarnessEnv struct {
	homeDir   string
	ws        *config.Workspace
	st        *store.Store
	eng       *engine.Engine
	srv       *server.Server
	agyMock   *adapter.MockAdapter
	codexMock *adapter.MockAdapter
	authToken string
	baseURL   string
}

func setupTestServer(t testing.TB, defaultScript adapter.MockTurnFunc) *testHarnessEnv {
	t.Helper()
	home := t.TempDir()
	if _, err := templates.BootstrapHome(home, false); err != nil {
		t.Fatalf("BootstrapHome: %v", err)
	}
	ws, err := config.Load(home)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	// Redirect scratch dir into temp dir so tests never create files in real ~/HarnessWorkspaces.
	localCfg := ws.Local
	localCfg.DefaultScratchDir = filepath.Join(home, "workspaces")
	if err := ws.SaveLocalConfig(localCfg); err != nil {
		t.Fatalf("SaveLocalConfig: %v", err)
	}

	st, err := store.New(filepath.Join(home, "state"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	tok, err := st.EnsureAuthToken()
	if err != nil {
		t.Fatalf("EnsureAuthToken: %v", err)
	}

	// Override both "agy" and "codex" with deterministic 0-token MockAdapters.
	agyMock := adapter.NewNamedMockAdapter("agy", defaultScript)
	codexMock := adapter.NewNamedMockAdapter("codex", defaultScript)

	eng, err := engine.New(engine.Options{
		Workspace:      ws,
		Store:          st,
		Adapters:       []adapter.BackendAdapter{agyMock, codexMock},
		CoalesceWindow: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	srv, err := server.New(server.Options{
		Engine:            eng,
		Port:              0, // Ephemeral port on 127.0.0.1:0
		AuthToken:         tok,
		QuotaCacheTTL:     10 * time.Second,
		HeartbeatInterval: 80 * time.Millisecond,
	})
	if err != nil {
		_ = eng.Close()
		t.Fatalf("server.New: %v", err)
	}

	ln, err := srv.Listen()
	if err != nil {
		_ = eng.Close()
		t.Fatalf("srv.Listen: %v", err)
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = eng.Close()
	})

	// Verify :0 dynamic port updated Engine's MCPEndpointURL automatically
	expectedMCP := fmt.Sprintf("http://127.0.0.1:%d/mcp", srv.Port())
	if got := eng.MCPEndpointURL(); got != expectedMCP {
		t.Fatalf("expected MCPEndpointURL %q, got %q", expectedMCP, got)
	}

	return &testHarnessEnv{
		homeDir:   home,
		ws:        ws,
		st:        st,
		eng:       eng,
		srv:       srv,
		agyMock:   agyMock,
		codexMock: codexMock,
		authToken: tok,
		baseURL:   srv.BaseURL(),
	}
}

func TestLoopbackOnlyAndBootstrapCookieCSRFDefense(t *testing.T) {
	env := setupTestServer(t, nil)

	// 0. Non-loopback host binding must be rejected.
	if _, err := server.New(server.Options{Engine: env.eng, Host: "0.0.0.0", Port: 4700}); err == nil {
		t.Fatalf("expected server.New to reject non-loopback host 0.0.0.0")
	}

	// 1. Opening / without session cookie serves login prompt page with strict CSP.
	noRedirectClient := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := noRedirectClient.Get(env.baseURL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if gotCSP := resp.Header.Get("Content-Security-Policy"); gotCSP != server.StrictCSP {
		t.Fatalf("unexpected CSP header on login page: %q", gotCSP)
	}
	if !strings.Contains(string(bodyBytes), "harness ui") || !strings.Contains(string(bodyBytes), "auth.token") {
		t.Fatalf("expected login prompt instructions on unauthenticated GET /, got: %s", string(bodyBytes))
	}
	const faviconLink = `<link rel="icon" type="image/svg+xml" href="/static/favicon.svg">`
	if !strings.Contains(string(bodyBytes), faviconLink) {
		t.Fatal("missing favicon on login page")
	}

	t.Run("PublicFavicon", func(t *testing.T) {
		ico, err := noRedirectClient.Get(env.baseURL + "/favicon.ico")
		if err != nil {
			t.Fatal(err)
		}
		ico.Body.Close()
		if ico.StatusCode != http.StatusFound || ico.Header.Get("Location") != "/static/favicon.svg" {
			t.Fatalf("unexpected favicon redirect: %s %q", ico.Status, ico.Header.Get("Location"))
		}
		svg, err := noRedirectClient.Get(env.baseURL + "/static/favicon.svg")
		if err != nil {
			t.Fatal(err)
		}
		svg.Body.Close()
		if svg.StatusCode != http.StatusOK || svg.Header.Get("Content-Type") != "image/svg+xml" {
			t.Fatalf("unexpected favicon response: %s %q", svg.Status, svg.Header.Get("Content-Type"))
		}
	})

	// 2. Unauthenticated /api/* must return 401.
	apiResp, err := noRedirectClient.Get(env.baseURL + "/api/system/status")
	if err != nil {
		t.Fatalf("GET /api/system/status: %v", err)
	}
	apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /api/system/status, got %d", apiResp.StatusCode)
	}

	// 3. Invalid bootstrap token returns 401.
	badBoot, err := noRedirectClient.Get(env.baseURL + "/auth/bootstrap?token=wrongtoken")
	if err != nil {
		t.Fatalf("GET /auth/bootstrap bad: %v", err)
	}
	badBoot.Body.Close()
	if badBoot.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid bootstrap token, got %d", badBoot.StatusCode)
	}

	// 4. Valid GET /auth/bootstrap?token=... sets HttpOnly; SameSite=Strict cookie and 303 redirects to /.
	jar, _ := cookiejar.New(nil)
	cookieClient := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	bootResp, err := cookieClient.Get(env.srv.BootstrapURL())
	if err != nil {
		t.Fatalf("GET BootstrapURL: %v", err)
	}
	bootResp.Body.Close()
	if bootResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 See Other from /auth/bootstrap, got %d", bootResp.StatusCode)
	}
	if loc := bootResp.Header.Get("Location"); loc != "/" {
		t.Fatalf("expected redirect Location '/', got %q", loc)
	}
	cookies := bootResp.Cookies()
	var sessCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == server.SessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteStrictMode || sessCookie.Path != "/" {
		t.Fatalf("expected HttpOnly SameSite=Strict Path=/ session cookie, got %+v", sessCookie)
	}

	// 5. Authenticated GET / now serves SPA index.html with strict CSP and autonomous assets.
	uiResp, err := cookieClient.Get(env.baseURL + "/")
	if err != nil {
		t.Fatalf("authenticated GET /: %v", err)
	}
	uiHTML, _ := io.ReadAll(uiResp.Body)
	uiResp.Body.Close()
	if gotCSP := uiResp.Header.Get("Content-Security-Policy"); gotCSP != server.StrictCSP {
		t.Fatalf("unexpected CSP header on index.html: %q", gotCSP)
	}
	if !strings.Contains(string(uiHTML), `/static/app.js`) {
		t.Fatalf("expected SPA index.html, got: %s", string(uiHTML))
	}
	if !strings.Contains(string(uiHTML), faviconLink) {
		t.Fatal("missing favicon on index.html")
	}

	// Verify embedded JS has zero external CDN links and escapes HTML entities.
	mdResp, err := cookieClient.Get(env.baseURL + "/static/markdown.js")
	if err != nil {
		t.Fatalf("GET /static/markdown.js: %v", err)
	}
	mdBytes, _ := io.ReadAll(mdResp.Body)
	mdResp.Body.Close()
	if !strings.Contains(string(mdBytes), "&lt;") || !strings.Contains(string(mdBytes), "&#39;") {
		t.Fatalf("expected HTML entity escaping in markdown.js")
	}

	// 6. Cross-Port Cookie Leakage defense: Sec-Fetch-Site: same-site (e.g. from 127.0.0.1:3000) MUST fail with 403 on GET, POST, and SSE!
	for _, tc := range []struct {
		name   string
		method string
		path   string
		sfs    string
		origin string
		want   int
	}{
		{"cross-port GET blocked by Sec-Fetch-Site same-site", http.MethodGet, "/api/system/status", "same-site", "", http.StatusForbidden},
		{"cross-site GET blocked by Sec-Fetch-Site cross-site", http.MethodGet, "/api/system/status", "cross-site", "", http.StatusForbidden},
		{"cross-port SSE blocked by Sec-Fetch-Site same-site", http.MethodGet, "/api/events", "same-site", "", http.StatusForbidden},
		{"cross-port POST blocked by foreign Origin :3000", http.MethodPost, "/api/chats", "same-origin", "http://127.0.0.1:3000", http.StatusForbidden},
		{"foreign domain Origin blocked", http.MethodPost, "/api/chats", "", "https://evil.example", http.StatusForbidden},
		{"POST with Sec-Fetch-Site none blocked", http.MethodPost, "/api/chats", "none", "", http.StatusForbidden},
		{"same-origin GET allowed", http.MethodGet, "/api/system/status", "same-origin", fmt.Sprintf("http://127.0.0.1:%d", env.srv.Port()), http.StatusOK},
		{"localhost matching port Origin allowed", http.MethodGet, "/api/system/status", "same-origin", fmt.Sprintf("http://localhost:%d", env.srv.Port()), http.StatusOK},
		{"direct browser navigation GET with Sec-Fetch-Site none allowed", http.MethodGet, "/api/system/status", "none", "", http.StatusOK},
	} {
		req, _ := http.NewRequest(tc.method, env.baseURL+tc.path, bytes.NewReader([]byte(`{}`)))
		if tc.sfs != "" {
			req.Header.Set("Sec-Fetch-Site", tc.sfs)
		}
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		res, dErr := cookieClient.Do(req)
		if dErr != nil {
			t.Fatalf("%s: %v", tc.name, dErr)
		}
		res.Body.Close()
		if res.StatusCode != tc.want {
			t.Fatalf("%s: expected HTTP %d, got %d", tc.name, tc.want, res.StatusCode)
		}
	}
}

type unavailableQuota struct {
	*adapter.MockAdapter
	err error
}

func (a unavailableQuota) QueryQuota(context.Context) (*adapter.QuotaSnapshot, error) {
	return nil, a.err
}

func TestSystemCatalogAndQuotaCache(t *testing.T) {
	env := setupTestServer(t, nil)
	client := &http.Client{Timeout: 5 * time.Second}

	doBearer := func(method, path string, body any, out any) int {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, env.baseURL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+env.authToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		if out != nil {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}

	env.agyMock.SetQuota(&adapter.QuotaSnapshot{
		Backend:   "agy",
		FetchedAt: time.Now().UTC(),
		Groups: []adapter.QuotaGroup{{
			Name: "Gemini",
			Buckets: []adapter.QuotaBucket{
				{ID: "gemini-5h", Name: "5h", Window: "5h", RemainingFraction: 0.85, RemainingPct: 85},
				{ID: "gemini-weekly", Name: "weekly", Window: "weekly", RemainingFraction: 0.90, RemainingPct: 90},
			},
		}},
	})

	env.eng.RegisterAdapter(unavailableQuota{env.codexMock, adapter.ErrBackendUnavailable})
	var single server.SystemStatusResponse
	if code := doBearer(http.MethodGet, "/api/system/status?quotas=1&refresh=1", nil, &single); code != 200 ||
		single.QuotaErrors != nil || single.Quotas["codex"] != nil || single.Quotas["agy"].MinRemainingPct() != 85 {
		t.Fatalf("optional CLI should be skipped: %+v", single)
	}
	env.eng.RegisterAdapter(env.codexMock)
	var st1 server.SystemStatusResponse
	if code := doBearer(http.MethodGet, "/api/system/status", nil, &st1); code != http.StatusOK {
		t.Fatalf("GET /api/system/status: %d", code)
	}
	if st1.ActiveProfileSet != "agy-default" || st1.Quota == nil || st1.Quota.MinRemainingPct() != 85 {
		t.Fatalf("unexpected initial status/quota: %+v", st1)
	}

	// Update mock quota: cached call returns 85%, ?refresh=1 returns 42%!
	env.agyMock.SetQuota(&adapter.QuotaSnapshot{
		Backend:   "agy",
		FetchedAt: time.Now().UTC(),
		Groups: []adapter.QuotaGroup{{
			Name: "Gemini",
			Buckets: []adapter.QuotaBucket{
				{ID: "gemini-5h", Name: "5h", Window: "5h", RemainingFraction: 0.42, RemainingPct: 42},
			},
		}},
	})
	var stCached server.SystemStatusResponse
	_ = doBearer(http.MethodGet, "/api/system/status", nil, &stCached)
	if stCached.Quota.MinRemainingPct() != 85 {
		t.Fatalf("expected cached quota 85%%, got %v", stCached.Quota.MinRemainingPct())
	}
	var stRefreshed server.SystemStatusResponse
	_ = doBearer(http.MethodGet, "/api/system/status?refresh=1", nil, &stRefreshed)
	if stRefreshed.Quota.MinRemainingPct() != 42 {
		t.Fatalf("expected refreshed quota 42%%, got %v", stRefreshed.Quota.MinRemainingPct())
	}

	// A partial failure must preserve agy while still updating Codex.
	env.codexMock.SetQuota(&adapter.QuotaSnapshot{Backend: "codex", Groups: []adapter.QuotaGroup{
		{Buckets: []adapter.QuotaBucket{{Window: "weekly", RemainingPct: 27}}},
	}})
	for _, failure := range []error{context.DeadlineExceeded, adapter.ErrBackendUnavailable, nil} {
		env.eng.RegisterAdapter(unavailableQuota{env.agyMock, failure})
		var partial server.SystemStatusResponse
		if code := doBearer(http.MethodGet, "/api/system/status?quotas=1&refresh=1", nil, &partial); code != 200 ||
			partial.HomeDir != "" || partial.QuotaErrors["agy"] == "" || len(partial.QuotaErrors) != 1 ||
			partial.Quotas["agy"].MinRemainingPct() != 42 || partial.Quotas["codex"].MinRemainingPct() != 27 {
			t.Fatalf("partial refresh: %+v", partial)
		}
		var cached server.SystemStatusResponse
		doBearer(http.MethodGet, "/api/system/status", nil, &cached)
		if cached.QuotaErrors["agy"] == "" || cached.Quota.MinRemainingPct() != 42 {
			t.Fatalf("lost cached quota: %+v", cached)
		}
	}
	env.eng.RegisterAdapter(env.agyMock)
	var recovered server.SystemStatusResponse
	doBearer(http.MethodGet, "/api/system/status?quotas=1&refresh=1", nil, &recovered)
	if len(recovered.QuotaErrors) != 0 || recovered.Quota.MinRemainingPct() != 42 {
		t.Fatalf("refresh after recovery: %+v", recovered)
	}

	// Switch profile set
	var psRes map[string]any
	if code := doBearer(http.MethodPost, "/api/system/profile-set", map[string]string{"profile_set": "agy-economy"}, &psRes); code != http.StatusOK {
		t.Fatalf("POST /api/system/profile-set failed: %d", code)
	}
	if psRes["active_profile_set"] != "agy-economy" {
		t.Fatalf("expected active_profile_set agy-economy, got %v", psRes["active_profile_set"])
	}

	// A preview uses the same topology parser without saving a catalog entry.
	var draft server.TeamCatalogItem
	code := doBearer(http.MethodPost, "/api/catalog/validate", map[string]any{
		"kind": "team", "id": "preview-only", "preview": true,
		"content": "entry: a\nmembers: [{id: a}, {id: b}]\ntopology: {edges: [a -> b]}\n",
	}, &draft)
	if code != http.StatusOK || draft.ID != "preview-only" || strings.Join(draft.Adjacency["a"], ",") != "b" {
		t.Fatalf("unexpected preview: %d %+v", code, draft)
	}
	if _, ok := env.ws.GetTeam(draft.ID); ok {
		t.Fatal("preview changed the catalog")
	}

	// Draft validation with non-portable path fails without writing to disk
	var valBad struct {
		Valid  bool                     `json:"valid"`
		Issues []config.ValidationIssue `json:"issues"`
	}
	_ = doBearer(http.MethodPost, "/api/catalog/validate", map[string]string{
		"kind":    "persona",
		"id":      "bad-persona",
		"content": "---\nid: bad-persona\nname: Bad\ndescription: Bad\n---\nHardcoded /home/alice/secret\n",
	}, &valBad)
	if valBad.Valid || len(valBad.Issues) == 0 {
		t.Fatalf("expected draft validation failure for hardcoded /home/alice path")
	}

	// Valid catalog upsert
	if code := doBearer(http.MethodPost, "/api/catalog/upsert", map[string]string{
		"kind":    "persona",
		"id":      "qa-specialist",
		"content": "---\nid: qa-specialist\nname: QA Specialist\ndescription: Test specialist\ndefault_tier: fast\nworkspace_access: readonly\npreferred_workspace_mode: shared\nsuggested_skills: []\n---\nVerify edge cases.\n",
	}, nil); code != http.StatusOK {
		t.Fatalf("expected 200 on catalog upsert, got %d", code)
	}
	if _, ok := env.ws.GetPersona("qa-specialist"); !ok {
		t.Fatalf("expected qa-specialist loaded in Workspace after upsert")
	}
}

func TestChatAsyncSSEResumePermissionsPromoteAndTeamRunMCP(t *testing.T) {
	// Script:
	// - Chat ("chat"): requests interactive permission on turn 1, then replies with architectural notes.
	// - Team Run ("starter-pair": entry="coder" [can_complete=true], peer="reviewer"):
	//   * coder turn 1: reads promoted "chat-context.md" via /mcp board_read_artifact, writes "result.md" via board_write_artifact, sends review request to "reviewer" via team_send.
	//   * reviewer turn 1: reads "result.md" and replies to "coder" via team_send.
	//   * coder turn 2: calls team_complete_run with recommended_artifacts=["result.md", "chat-context.md"].
	env := setupTestServer(t, nil)

	env.agyMock.SetAgentScript("chat", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.TurnIndex == 1 {
			allowed, err := in.RequestApproval(ctx, "bash", "Run read-only diagnostic", map[string]string{"cmd": "ls"})
			if err != nil {
				return adapter.MockTurnOutput{}, err
			}
			if !allowed {
				return adapter.MockTurnOutput{Text: "Permission was denied."}, nil
			}
		}
		return adapter.MockTurnOutput{
			Thought:   "Analyzing request safely...",
			ToolCalls: []string{"read_file"},
			Text:      fmt.Sprintf("Chat response from %s: ready to promote!", in.Model),
		}, nil
	})

	env.agyMock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.AgentTurnIndex == 1 {
			artTxt, isErr, err := in.CallMCP(ctx, "board_read_artifact", map[string]any{"name": "chat-context.md"})
			if err != nil || isErr || !strings.Contains(artTxt, "Design caching layer") {
				return adapter.MockTurnOutput{}, fmt.Errorf("expected promoted chat-context.md on board, got err=%v isErr=%v txt=%s", err, isErr, artTxt)
			}
			_, isErr, err = in.CallMCP(ctx, "board_write_artifact", map[string]any{
				"name":    "result.md",
				"summary": "Caching implementation report",
				"content": "# Caching Layer\n\nImplemented LRU cache with 0-allocation lookup.\n",
				"mode":    "overwrite",
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("board_write_artifact failed: %v", err)
			}
			_, isErr, err = in.CallMCP(ctx, "team_send", map[string]any{
				"to":            "reviewer",
				"summary":       "Please review result.md against chat-context.md",
				"artifact_refs": []string{"result.md", "chat-context.md"},
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("coder team_send failed: %v (isErr=%v)", err, isErr)
			}
			return adapter.MockTurnOutput{Thought: "Implemented and sent to reviewer.", Text: "Sent to reviewer."}, nil
		}
		_, isErr, err := in.CallMCP(ctx, "team_complete_run", map[string]any{
			"status":                "success",
			"summary":               "Caching layer delivered and verified.",
			"recommended_artifacts": []string{"result.md", "chat-context.md"},
		})
		if err != nil || isErr {
			return adapter.MockTurnOutput{}, fmt.Errorf("team_complete_run failed: %v", err)
		}
		return adapter.MockTurnOutput{Text: "Completed team run."}, nil
	})

	env.agyMock.SetAgentScript("reviewer", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		_, isErr, err := in.CallMCP(ctx, "team_send", map[string]any{
			"to":            "coder",
			"summary":       "LGTM! Architecture and concurrency bounds look clean.",
			"artifact_refs": []string{"result.md"},
		})
		if err != nil || isErr {
			return adapter.MockTurnOutput{}, fmt.Errorf("reviewer team_send failed: %v", err)
		}
		return adapter.MockTurnOutput{Text: "Reviewed result.md and approved."}, nil
	})

	client := &http.Client{Timeout: 10 * time.Second}
	doAPI := func(method, path string, body any, out any) int {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, env.baseURL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+env.authToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		if out != nil {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}

	// 1. Create Single Chat in supervised mode so RequestApproval exercises permission endpoint.
	var chat store.ChatRecord
	if code := doAPI(http.MethodPost, "/api/chats", map[string]any{
		"tier":     "coder",
		"autonomy": "supervised",
	}, &chat); code != http.StatusCreated {
		t.Fatalf("POST /api/chats expected 201, got %d", code)
	}

	extra := t.TempDir()
	var updated store.ChatRecord
	if code := doAPI(http.MethodPost, "/api/chats/"+chat.ID+"/context", map[string]any{"context_paths": []string{chat.Cwd, extra, extra}}, &updated); code != 200 || len(updated.ContextPaths) != 1 {
		t.Fatalf("update context: %d %+v", code, updated)
	}
	if code := doAPI(http.MethodPost, "/api/chats/"+chat.ID+"/context", map[string]any{"context_paths": []string{filepath.Join(extra, "missing")}}, nil); code != 400 {
		t.Fatalf("missing path: %d", code)
	}
	// 2. Open live SSE stream BEFORE sending message.
	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, env.baseURL+"/api/chats/"+chat.ID+"/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+env.authToken)
	sseResp, err := (&http.Client{}).Do(sseReq)
	if err != nil {
		t.Fatalf("open chat SSE: %v", err)
	}
	defer sseResp.Body.Close()

	// 3. POST /api/chats/{id}/messages must immediately return 202 Accepted while turn awaits approval!
	if code := doAPI(http.MethodPost, "/api/chats/"+chat.ID+"/messages", map[string]string{
		"text": "Design caching layer for high-throughput service",
	}, nil); code != http.StatusAccepted {
		t.Fatalf("POST /api/chats/{id}/messages expected 202 Accepted, got %d", code)
	}

	// Read SSE stream, approve permission when permission_requested arrives, and wait for assistant_message.
	var receivedEvents []store.Event
	scanner := bufio.NewScanner(sseResp.Body)
	var dataBuf []string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(dataBuf) > 0 {
				var ev store.Event
				if json.Unmarshal([]byte(strings.Join(dataBuf, "\n")), &ev) == nil {
					receivedEvents = append(receivedEvents, ev)
					if ev.Type == "permission_requested" {
						var perm adapter.PermissionRequest
						_ = json.Unmarshal(ev.Payload, &perm)
						if code := doAPI(http.MethodPost, fmt.Sprintf("/api/chats/%s/permissions/%s", chat.ID, perm.RequestID), map[string]bool{"allow": true}, nil); code != http.StatusOK {
							t.Fatalf("resolve chat permission failed: %d", code)
						}
					}
					if ev.Type == "assistant_message" {
						break
					}
				}
				dataBuf = nil
			}
			continue
		}
		if strings.HasPrefix(line, "data: ") {
			dataBuf = append(dataBuf, strings.TrimPrefix(line, "data: "))
		}
	}
	if len(receivedEvents) < 3 {
		t.Fatalf("expected streamed chat events, got %d", len(receivedEvents))
	}

	// 4. Test SSE Last-Event-ID replay: reconnect with Last-Event-ID = second-to-last seq -> must receive strictly 1 event!
	cutoffSeq := receivedEvents[len(receivedEvents)-2].Seq
	lastSeq := receivedEvents[len(receivedEvents)-1].Seq
	replayCtx, cancelReplay := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelReplay()
	replayReq, _ := http.NewRequestWithContext(replayCtx, http.MethodGet, env.baseURL+"/api/chats/"+chat.ID+"/events", nil)
	replayReq.Header.Set("Authorization", "Bearer "+env.authToken)
	replayReq.Header.Set("Last-Event-ID", fmt.Sprintf("%d", cutoffSeq))
	replayResp, err := (&http.Client{}).Do(replayReq)
	if err != nil {
		t.Fatalf("open replay SSE: %v", err)
	}
	defer replayResp.Body.Close()

	replayScanner := bufio.NewScanner(replayResp.Body)
	var firstReplayed store.Event
	for replayScanner.Scan() {
		line := replayScanner.Text()
		if strings.HasPrefix(line, "data: ") {
			_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &firstReplayed)
			break
		}
	}
	if firstReplayed.Seq != lastSeq {
		t.Fatalf("Last-Event-ID=%d expected first replayed seq=%d, got %d", cutoffSeq, lastSeq, firstReplayed.Seq)
	}

	// 5. Switch model on chat (cross-provider to codex)
	var switched store.ChatRecord
	if code := doAPI(http.MethodPost, "/api/chats/"+chat.ID+"/model", map[string]string{
		"backend": "codex",
		"model":   "gpt-5.4",
		"effort":  "high",
	}, &switched); code != http.StatusOK {
		t.Fatalf("switch model failed: %d", code)
	}
	if switched.Backend != "codex" || switched.Model != "gpt-5.4" {
		t.Fatalf("unexpected switched chat: %+v", switched)
	}

	// 6. Promote Chat to Team Run ("starter-pair")!
	var promotedRun store.RunRecord
	if code := doAPI(http.MethodPost, "/api/chats/"+chat.ID+"/promote", map[string]any{
		"team_id":     "starter-pair",
		"profile_set": "agy-default",
	}, &promotedRun); code != http.StatusCreated {
		t.Fatalf("POST /api/chats/{id}/promote expected 201, got %d", code)
	}

	if len(promotedRun.ContextPaths) != 1 || promotedRun.ContextPaths[0] != updated.ContextPaths[0] {
		t.Fatal("context lost on promotion")
	}
	// 7. Stream Team Run SSE events with Last-Event-ID=1 until run_completed!
	runSSECtx, cancelRunSSE := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelRunSSE()
	runReq, _ := http.NewRequestWithContext(runSSECtx, http.MethodGet, env.baseURL+"/api/runs/"+promotedRun.ID+"/events", nil)
	runReq.Header.Set("Authorization", "Bearer "+env.authToken)
	runReq.Header.Set("Last-Event-ID", "1")
	runResp, err := (&http.Client{}).Do(runReq)
	if err != nil {
		t.Fatalf("open run SSE: %v", err)
	}
	defer runResp.Body.Close()

	runScanner := bufio.NewScanner(runResp.Body)
	var sawRunCompleted bool
	for runScanner.Scan() {
		line := runScanner.Text()
		if strings.HasPrefix(line, "data: ") {
			var ev store.Event
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil {
				if ev.Seq <= 1 {
					t.Fatalf("run SSE violated Last-Event-ID=1: received seq %d", ev.Seq)
				}
				if ev.Type == "run_completed" {
					sawRunCompleted = true
					break
				}
				if ev.Type == "run_failed" {
					t.Fatalf("promoted run failed unexpectedly: %s", string(ev.Payload))
				}
			}
		}
	}
	if !sawRunCompleted {
		t.Fatalf("expected run_completed on promoted Team Run SSE stream")
	}

	// 8. Verify Artifacts REST list & ?download=1 Content-Disposition attachment.
	var arts []store.ArtifactMeta
	if code := doAPI(http.MethodGet, "/api/runs/"+promotedRun.ID+"/artifacts", nil, &arts); code != http.StatusOK {
		t.Fatalf("list artifacts failed: %d", code)
	}
	if len(arts) < 2 {
		t.Fatalf("expected chat-context.md and result.md on board, got %+v", arts)
	}

	dlReq, _ := http.NewRequest(http.MethodGet, env.baseURL+"/api/runs/"+promotedRun.ID+"/artifacts/result.md?download=1", nil)
	dlReq.Header.Set("Authorization", "Bearer "+env.authToken)
	dlResp, err := client.Do(dlReq)
	if err != nil {
		t.Fatalf("download artifact: %v", err)
	}
	dlBytes, _ := io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if cd := dlResp.Header.Get("Content-Disposition"); !strings.Contains(cd, `attachment; filename="result.md"`) {
		t.Fatalf("expected attachment Content-Disposition, got %q", cd)
	}
	if !strings.Contains(string(dlBytes), "LRU cache") {
		t.Fatalf("unexpected downloaded artifact content: %s", string(dlBytes))
	}

	// 9. Directly verify /mcp endpoint auth & protocol mounting on the same server.
	getMCPResp, err := client.Get(env.baseURL + "/mcp")
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}
	getMCPResp.Body.Close()
	if getMCPResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET /mcp, got %d", getMCPResp.StatusCode)
	}

	unauthMCPResp, err := client.Post(env.baseURL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatalf("POST /mcp unauth: %v", err)
	}
	unauthMCPResp.Body.Close()
	if unauthMCPResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated POST /mcp, got %d", unauthMCPResp.StatusCode)
	}

	agentTok, err := env.eng.MCPServer().RegisterAgent(mcp.AgentContext{
		ChatID:         chat.ID,
		AgentID:        "chat",
		HasHarnessMeta: true,
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	mcpReq, _ := http.NewRequest(http.MethodPost, env.baseURL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcpReq.Header.Set("Authorization", "Bearer "+agentTok)
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpResp, err := client.Do(mcpReq)
	if err != nil {
		t.Fatalf("POST /mcp auth: %v", err)
	}
	mcpBody, _ := io.ReadAll(mcpResp.Body)
	mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusOK || !strings.Contains(string(mcpBody), "meta_upsert_entity") {
		t.Fatalf("expected meta_upsert_entity in /mcp tools/list response, got status=%d body=%s", mcpResp.StatusCode, string(mcpBody))
	}

	// 10. Clean up chat & run via DELETE endpoints.
	if code := doAPI(http.MethodDelete, "/api/chats/"+chat.ID, nil, nil); code != http.StatusOK {
		t.Fatalf("DELETE /api/chats/%s failed: %d", chat.ID, code)
	}
	if code := doAPI(http.MethodDelete, "/api/runs/"+promotedRun.ID, nil, nil); code != http.StatusOK {
		t.Fatalf("DELETE /api/runs/%s failed: %d", promotedRun.ID, code)
	}
}

func TestRunInteractiveAskUserPermissionsPauseResumeAndStop(t *testing.T) {
	env := setupTestServer(t, nil)

	env.agyMock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.AgentTurnIndex == 1 {
			// Request tool permission, then call team_ask_user!
			allowed, err := in.RequestApproval(ctx, "edit_file", "Edit main.go", map[string]string{"path": "main.go"})
			if err != nil || !allowed {
				return adapter.MockTurnOutput{}, fmt.Errorf("permission not granted: err=%v allowed=%v", err, allowed)
			}
			ans, isErr, err := in.CallMCP(ctx, "team_ask_user", map[string]any{
				"question": "Should we target Redis or in-memory cache?",
			})
			if err != nil || isErr {
				return adapter.MockTurnOutput{}, fmt.Errorf("team_ask_user failed: %v", err)
			}
			if !strings.Contains(ans, "in-memory") {
				return adapter.MockTurnOutput{}, fmt.Errorf("unexpected user answer: %q", ans)
			}
			// Wait briefly after answer so test can exercise Pause -> Resume -> Stop cleanly, or complete on turn 2.
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "reviewer",
				"summary": "User confirmed in-memory cache.",
			})
			return adapter.MockTurnOutput{Text: "Proceeding with in-memory cache."}, nil
		}
		return adapter.MockTurnOutput{Text: "Done turn."}, nil
	})

	env.agyMock.SetAgentScript("reviewer", func(ctx context.Context, _ adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		// Hold briefly so Pause/Resume/Stop can be exercised deterministically.
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return adapter.MockTurnOutput{}, ctx.Err()
		}
		return adapter.MockTurnOutput{Text: "Review done."}, nil
	})

	client := &http.Client{Timeout: 10 * time.Second}
	doAPI := func(method, path string, body any, out any) int {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, env.baseURL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+env.authToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		if out != nil {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}

	unattended := false
	var run store.RunRecord
	if code := doAPI(http.MethodPost, "/api/runs", map[string]any{
		"team_id":    "starter-pair",
		"goal":       "Interactive run control test",
		"autonomy":   "supervised",
		"unattended": unattended,
	}, &run); code != http.StatusCreated {
		t.Fatalf("POST /api/runs expected 201, got %d", code)
	}

	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelSSE()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, env.baseURL+"/api/runs/"+run.ID+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+env.authToken)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("open run SSE: %v", err)
	}
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev store.Event
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
			continue
		}
		if ev.Type == "permission_requested" {
			var perm adapter.PermissionRequest
			_ = json.Unmarshal(ev.Payload, &perm)
			// Omit agent_id intentionally to test server's auto-resolution from events.jsonl!
			if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/permissions/%s", run.ID, perm.RequestID), map[string]any{
				"allow": true,
			}, nil); code != http.StatusOK {
				t.Fatalf("resolve run permission failed: %d", code)
			}
		}
		if ev.Type == "agent_asked_user" {
			if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/messages", run.ID), map[string]any{
				"target_agent_id": ev.AgentID,
				"text":            "Use in-memory cache",
				"interrupt":       false,
			}, nil); code != http.StatusOK {
				t.Fatalf("POST /api/runs/{id}/messages failed: %d", code)
			}
		}
		if ev.Type == "turn_started" && ev.AgentID == "reviewer" {
			break
		}
	}

	// Pause -> Resume -> Stop
	var paused store.RunRecord
	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/pause", run.ID), map[string]any{}, &paused); code != http.StatusOK || paused.Status != store.RunStatusPaused {
		t.Fatalf("expected paused status, got code=%d status=%s", code, paused.Status)
	}
	var resumed store.RunRecord
	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/resume", run.ID), map[string]any{}, &resumed); code != http.StatusOK || resumed.Status != store.RunStatusRunning {
		t.Fatalf("expected running status after resume, got code=%d status=%s", code, resumed.Status)
	}
	var stopped store.RunRecord
	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/stop", run.ID), map[string]any{}, &stopped); code != http.StatusOK || stopped.Status != store.RunStatusStopped {
		t.Fatalf("expected stopped status, got code=%d status=%s", code, stopped.Status)
	}
	// Stopping an active run must NOT record false turn_cancelled_or_failed events!
	stopEvents, _ := env.st.ReadRunEvents(run.ID, 0)
	for _, ev := range stopEvents {
		if ev.Type == "turn_cancelled_or_failed" {
			t.Fatalf("expected no turn_cancelled_or_failed on user StopRun, got: %s", string(ev.Payload))
		}
	}
}

func TestSystemAutonomyEndpointAndLiveFullAccessOnChatAndRun(t *testing.T) {
	env := setupTestServer(t, nil)
	client := &http.Client{Timeout: 8 * time.Second}

	doAPI := func(method, path string, body any, out any) int {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, env.baseURL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+env.authToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		if out != nil {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}

	// 1. POST /api/system/autonomy updates local.yaml and GET /api/system/status reflects default_autonomy.
	var sysAutoRes map[string]string
	if code := doAPI(http.MethodPost, "/api/system/autonomy", map[string]string{"default_autonomy": "full-access"}, &sysAutoRes); code != http.StatusOK {
		t.Fatalf("POST /api/system/autonomy expected 200, got %d", code)
	}
	if sysAutoRes["default_autonomy"] != "full-auto" {
		t.Fatalf("expected default_autonomy=full-auto, got %+v", sysAutoRes)
	}
	var st server.SystemStatusResponse
	if code := doAPI(http.MethodGet, "/api/system/status", nil, &st); code != http.StatusOK || st.DefaultAutonomy != "full-auto" {
		t.Fatalf("GET /api/system/status expected default_autonomy=full-auto, got code=%d val=%q", code, st.DefaultAutonomy)
	}

	// New chat with empty autonomy inherits system default_autonomy (full-auto)!
	var inheritedChat store.ChatRecord
	if code := doAPI(http.MethodPost, "/api/chats", map[string]any{"tier": "fast"}, &inheritedChat); code != http.StatusCreated {
		t.Fatalf("POST /api/chats: %d", code)
	}
	if inheritedChat.Autonomy != "full-auto" {
		t.Fatalf("expected chat with empty autonomy to inherit full-auto, got %q", inheritedChat.Autonomy)
	}

	// 2. Supervised chat blocked on permission -> live POST /api/chats/{id}/model {"autonomy": "full-access"} unblocks it!
	chatPermBlocked := make(chan struct{}, 1)
	env.agyMock.SetAgentScript("chat", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		select {
		case chatPermBlocked <- struct{}{}:
		default:
		}
		allowed, err := in.RequestApproval(ctx, "run_command", "Run integration script", map[string]string{"cmd": "./test.sh"})
		if err != nil || !allowed {
			return adapter.MockTurnOutput{}, fmt.Errorf("chat permission not approved: allowed=%v err=%v", allowed, err)
		}
		return adapter.MockTurnOutput{Text: "Chat unblocked via live full-access!"}, nil
	})

	var supChat store.ChatRecord
	if code := doAPI(http.MethodPost, "/api/chats", map[string]any{"tier": "coder", "autonomy": "supervised"}, &supChat); code != http.StatusCreated {
		t.Fatalf("create supervised chat: %d", code)
	}
	if code := doAPI(http.MethodPost, "/api/chats/"+supChat.ID+"/messages", map[string]string{"text": "Run script"}, nil); code != http.StatusAccepted {
		t.Fatalf("send chat msg: %d", code)
	}
	<-chatPermBlocked
	time.Sleep(25 * time.Millisecond)

	var upgradedChat store.ChatRecord
	if code := doAPI(http.MethodPost, "/api/chats/"+supChat.ID+"/model", map[string]string{"autonomy": "full-access"}, &upgradedChat); code != http.StatusOK {
		t.Fatalf("upgrade chat autonomy: %d", code)
	}
	if upgradedChat.Autonomy != "full-auto" {
		t.Fatalf("expected upgradedChat.Autonomy=full-auto, got %q", upgradedChat.Autonomy)
	}

	// Wait for assistant_message in chat events
	deadline := time.Now().Add(3 * time.Second)
	chatDone := false
	for time.Now().Before(deadline) {
		var detail server.ChatDetailResponse
		_ = doAPI(http.MethodGet, "/api/chats/"+supChat.ID, nil, &detail)
		for _, ev := range detail.Events {
			if ev.Type == "assistant_message" {
				chatDone = true
			}
		}
		if chatDone {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !chatDone {
		t.Fatalf("expected supervised chat to finish turn after live full-access switch")
	}

	// 3. Supervised Team Run blocked on permission -> POST /api/runs/{id}/autonomy {"autonomy": "full-access"} unblocks & completes!
	runPermBlocked := make(chan struct{}, 1)
	env.agyMock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		select {
		case runPermBlocked <- struct{}{}:
		default:
		}
		allowed, err := in.RequestApproval(ctx, "run_command", "Build binary", map[string]string{"cmd": "make build"})
		if err != nil || !allowed {
			return adapter.MockTurnOutput{}, fmt.Errorf("run permission not approved: allowed=%v err=%v", allowed, err)
		}
		_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
			"status":  "success",
			"summary": "Completed after live POST /api/runs/{id}/autonomy!",
		})
		return adapter.MockTurnOutput{Text: "Done."}, nil
	})

	unattended := false
	var run store.RunRecord
	if code := doAPI(http.MethodPost, "/api/runs", map[string]any{
		"team_id":    "starter-pair",
		"goal":       "Test live POST /api/runs/{id}/autonomy",
		"autonomy":   "supervised",
		"unattended": unattended,
	}, &run); code != http.StatusCreated {
		t.Fatalf("start supervised run: %d", code)
	}
	<-runPermBlocked
	time.Sleep(25 * time.Millisecond)

	var upgradedRun store.RunRecord
	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/autonomy", run.ID), map[string]string{
		"autonomy": "full-access",
		"agent_id": "",
	}, &upgradedRun); code != http.StatusOK {
		t.Fatalf("POST /api/runs/{id}/autonomy expected 200, got %d", code)
	}
	if upgradedRun.Autonomy != "full-auto" {
		t.Fatalf("expected upgradedRun.Autonomy=full-auto, got %q", upgradedRun.Autonomy)
	}

	finalRec, err := env.eng.WaitForRun(context.Background(), run.ID)
	if err != nil || finalRec.Status != store.RunStatusCompleted {
		t.Fatalf("expected run to complete after live full-access switch, got %+v err=%v", finalRec, err)
	}
}

func TestHTTPContinuousTeamRunAutonomyOnCompletedQAAnswersAndSecondTask(t *testing.T) {
	env := setupTestServer(t, nil)

	env.agyMock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		switch in.AgentTurnIndex {
		case 1:
			// Round 1 (Task 1)
			_, _, _ = in.CallMCP(ctx, "board_write_artifact", map[string]any{
				"name":    "api.md",
				"summary": "Task 1 API spec",
				"content": "# API v1\nGET /health\n",
				"mode":    "overwrite",
			})
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":            "reviewer",
				"summary":       "Review API v1",
				"artifact_refs": []string{"api.md"},
			})
			return adapter.MockTurnOutput{Text: "Coder drafted API v1."}, nil

		case 2:
			_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":                "success",
				"summary":               "Task 1 API v1 delivered.",
				"recommended_artifacts": []string{"api.md"},
			})
			return adapter.MockTurnOutput{Text: "Task 1 done."}, nil

		case 3:
			// Round 3 (Task 2): must auto-approve because POST /api/runs/{id}/autonomy upgraded completed run to full-access!
			allowed, err := in.RequestApproval(ctx, "run_command", "Run load benchmark", map[string]string{"cmd": "hey"})
			if err != nil || !allowed {
				return adapter.MockTurnOutput{}, fmt.Errorf("expected full-access set on completed run to auto-approve: allowed=%v err=%v", allowed, err)
			}
			_, _, _ = in.CallMCP(ctx, "board_write_artifact", map[string]any{
				"name":    "api.md",
				"summary": "Task 2 streaming endpoint",
				"content": "POST /stream\n",
				"mode":    "append",
			})
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":            "reviewer",
				"summary":       "Review API v2 streaming endpoint",
				"artifact_refs": []string{"api.md"},
			})
			return adapter.MockTurnOutput{Text: "Coder added API v2."}, nil

		default:
			_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
				"status":                "success",
				"summary":               "Task 2 API v2 delivered in same Team Run.",
				"recommended_artifacts": []string{"api.md"},
			})
			return adapter.MockTurnOutput{Text: "Task 2 done."}, nil
		}
	})

	env.agyMock.SetAgentScript("reviewer", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		switch in.AgentTurnIndex {
		case 1:
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "coder",
				"summary": "API v1 LGTM.",
			})
			return adapter.MockTurnOutput{Text: "Reviewed API v1."}, nil

		case 2:
			// Round 2 (Q&A): answer user directly without calling team_send!
			art, isErr, err := in.CallMCP(ctx, "board_read_artifact", map[string]any{"name": "api.md"})
			if err != nil || isErr || !strings.Contains(art, "GET /health") {
				return adapter.MockTurnOutput{}, fmt.Errorf("expected api.md preserved in Q&A, got err=%v art=%s", err, art)
			}
			return adapter.MockTurnOutput{Text: "Answer from @reviewer: GET /health is stateless and lock-free."}, nil

		default:
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":      "coder",
				"summary": "API v2 LGTM.",
			})
			return adapter.MockTurnOutput{Text: "Reviewed API v2."}, nil
		}
	})

	client := &http.Client{Timeout: 10 * time.Second}
	doAPI := func(method, path string, body any, out any) int {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, env.baseURL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+env.authToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		if out != nil {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}

	// 1. Start Run with tight max_total_turns=4 (Task 1 uses 3 turns) in supervised mode.
	var started store.RunRecord
	if code := doAPI(http.MethodPost, "/api/runs", map[string]any{
		"team_id":         "starter-pair",
		"goal":            "Task 1: Deliver API v1",
		"autonomy":        "supervised",
		"max_total_turns": 4,
	}, &started); code != http.StatusCreated {
		t.Fatalf("POST /api/runs: %d", code)
	}

	r1, err := env.eng.WaitForRun(context.Background(), started.ID)
	if err != nil || r1.Status != store.RunStatusCompleted {
		t.Fatalf("expected Task 1 completed, got %+v err=%v", r1, err)
	}
	reviewerSID := r1.Agents["reviewer"].ProviderSessionID
	coderSID := r1.Agents["coder"].ProviderSessionID
	if reviewerSID == "" || coderSID == "" {
		t.Fatalf("expected persisted session IDs after Task 1, got coder=%q reviewer=%q", coderSID, reviewerSID)
	}

	// 2. Enable Full Access on the COMPLETED run via POST /api/runs/{id}/autonomy.
	var autoUpdated store.RunRecord
	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/autonomy", started.ID), map[string]string{
		"autonomy": "full-access",
	}, &autoUpdated); code != http.StatusOK || autoUpdated.Autonomy != "full-auto" {
		t.Fatalf("expected 200 full-auto on completed run autonomy update, got code=%d autonomy=%q", code, autoUpdated.Autonomy)
	}

	// 3. Send Q&A question to @reviewer on the completed run via POST /api/runs/{id}/messages and watch SSE!
	evBeforeQA, _ := env.st.ReadRunEvents(started.ID, 0)
	var afterSeq int64
	for _, ev := range evBeforeQA {
		if ev.Seq > afterSeq {
			afterSeq = ev.Seq
		}
	}

	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, fmt.Sprintf("%s/api/runs/%s/events?after_seq=%d", env.baseURL, started.ID, afterSeq), nil)
	sseReq.Header.Set("Authorization", "Bearer "+env.authToken)
	sseResp, err := (&http.Client{}).Do(sseReq)
	if err != nil {
		t.Fatalf("open run SSE: %v", err)
	}
	defer sseResp.Body.Close()

	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/messages", started.ID), map[string]any{
		"target_agent_id": "reviewer",
		"text":            "Is GET /health lock-free?",
	}, nil); code != http.StatusOK {
		t.Fatalf("POST /api/runs/{id}/messages on completed run expected 200, got %d", code)
	}

	scanner := bufio.NewScanner(sseResp.Body)
	sawContinued := false
	sawWaitingUser := false
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev store.Event
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
			continue
		}
		if ev.Type == "run_continued" {
			sawContinued = true
		}
		if ev.Type == "run_waiting_user" {
			sawWaitingUser = true
			break
		}
	}
	if !sawContinued || !sawWaitingUser {
		t.Fatalf("expected run_continued and run_waiting_user on SSE during Q&A, got continued=%v waiting_user=%v", sawContinued, sawWaitingUser)
	}

	r2, err := env.eng.WaitForRun(context.Background(), started.ID)
	if err != nil || r2.Status != store.RunStatusWaitingUser {
		t.Fatalf("expected waiting_user after Q&A, got %+v err=%v", r2, err)
	}
	if env.agyMock.ActiveSessions() != 0 {
		t.Fatalf("expected 0 active processes during waiting_user hibernation, got %d", env.agyMock.ActiveSessions())
	}

	// 4. Send Task 2 to @coder via POST /api/runs/{id}/messages on the same SSE stream -> must complete Task 2 with fresh round budget!
	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/messages", started.ID), map[string]any{
		"target_agent_id": "coder",
		"text":            "Task 2: Add POST /stream endpoint",
	}, nil); code != http.StatusOK {
		t.Fatalf("POST /api/runs/{id}/messages Task 2 failed: %d", code)
	}

	sawTask2Completed := false
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev store.Event
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
			continue
		}
		if ev.Type == "run_completed" {
			sawTask2Completed = true
			break
		}
	}
	if !sawTask2Completed {
		t.Fatalf("expected 2nd run_completed event on SSE for Task 2")
	}

	var detail server.RunDetailResponse
	if code := doAPI(http.MethodGet, "/api/runs/"+started.ID, nil, &detail); code != http.StatusOK {
		t.Fatalf("GET /api/runs/{id}: %d", code)
	}
	if detail.Status != store.RunStatusCompleted || detail.Metrics.TotalTurns != 7 {
		t.Fatalf("expected status=completed and summed TotalTurns=7 (3+1+3), got status=%s turns=%d", detail.Status, detail.Metrics.TotalTurns)
	}

	// 5. Verify embedded Web UI static assets include continuous Team Room textarea, Continue / Send, and run_continued divider.
	for path, needles := range map[string][]string{
		"/static/app.js":         {"run_continued", "./views/room.js", "./actions.js", "./submissions.js"},
		"/static/views/room.js":  {`<textarea id="run-msg-input"`, "Продолжить", "ready / waiting_user"},
		"/static/actions.js":     {"bindActions"},
		"/static/submissions.js": {"bindSubmissions"},
	} {
		resp, err := client.Get(env.baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %s, read error %v", path, resp.Status, err)
		}
		for _, needle := range needles {
			if !bytes.Contains(body, []byte(needle)) {
				t.Fatalf("expected %q in embedded %s", needle, path)
			}
		}
	}
}

func TestHTTPMemberOverridesOnStartPromoteAndLiveUpdateRunMember(t *testing.T) {
	env := setupTestServer(t, nil)

	client := &http.Client{Timeout: 10 * time.Second}
	doAPI := func(method, path string, body any, out any) int {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, env.baseURL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+env.authToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		if out != nil {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}

	// 1. Validation rejections on POST /api/runs with invalid member_overrides -> 400 Bad Request
	if code := doAPI(http.MethodPost, "/api/runs", map[string]any{
		"team_id": "starter-pair",
		"goal":    "Invalid member override",
		"member_overrides": map[string]any{
			"unknown_role": map[string]any{"model": "gpt-6.3-astra"},
		},
	}, nil); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown role in member_overrides, got %d", code)
	}
	if code := doAPI(http.MethodPost, "/api/runs", map[string]any{
		"team_id": "starter-pair",
		"goal":    "Invalid persona override",
		"member_overrides": map[string]any{
			"coder": map[string]any{"persona_id": "missing-persona"},
		},
	}, nil); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown persona in member_overrides, got %d", code)
	}

	// 2. Script hybrid run on starter-pair:
	// - coder starts on codex / gpt-6.3-astra / supervised (blocks on permission until POST /api/runs/{id}/members/coder switches model + full-access!)
	// - reviewer starts on agy / Gemini 4 Carbon / curator persona
	coderBlocked := make(chan struct{}, 1)
	var coderCodexModels []string
	var reviewerAgyPersonaOK bool
	var coderAgyHydratedOK bool

	env.codexMock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		coderCodexModels = append(coderCodexModels, in.Model)
		if in.AgentTurnIndex == 1 {
			select {
			case coderBlocked <- struct{}{}:
			default:
			}
			allowed, err := in.RequestApproval(ctx, "run_command", "Run build", map[string]string{"cmd": "make test"})
			if err != nil || !allowed {
				return adapter.MockTurnOutput{}, fmt.Errorf("permission not approved: %v", err)
			}
			_, _, _ = in.CallMCP(ctx, "board_write_artifact", map[string]any{
				"name":    "plan.md",
				"summary": "Hybrid override plan",
				"content": "# Plan\nBuilt by codex coder.",
				"mode":    "overwrite",
			})
			_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
				"to":            "reviewer",
				"summary":       "Review plan.md",
				"artifact_refs": []string{"plan.md"},
			})
			return adapter.MockTurnOutput{Text: "Sent plan.md to reviewer."}, nil
		}
		_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
			"status":                "success",
			"summary":               "Round 1 delivered with live same-backend model switch.",
			"recommended_artifacts": []string{"plan.md"},
		})
		return adapter.MockTurnOutput{Text: "Completed round 1."}, nil
	})

	env.agyMock.SetAgentScript("reviewer", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if strings.Contains(in.Config.SystemPromptAppend, "curator") && in.Model == "Gemini 4 Carbon" {
			reviewerAgyPersonaOK = true
		}
		_, _, _ = in.CallMCP(ctx, "team_send", map[string]any{
			"to":      "coder",
			"summary": "Approved plan.md.",
		})
		return adapter.MockTurnOutput{Text: "Reviewer approved."}, nil
	})

	env.agyMock.SetAgentScript("coder", func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		if in.Model == "Gemini 4 Carbon" && strings.Contains(in.Config.SystemPromptAppend, "reviewer") &&
			strings.Contains(in.Prompt, "Portable Context Hydration") {
			coderAgyHydratedOK = true
		}
		_, _, _ = in.CallMCP(ctx, "team_complete_run", map[string]any{
			"status":  "success",
			"summary": "Completed follow-up after cross-backend POST /api/runs/{id}/members/coder!",
		})
		return adapter.MockTurnOutput{Text: "Completed follow-up on agy."}, nil
	})

	var run store.RunRecord
	if code := doAPI(http.MethodPost, "/api/runs", map[string]any{
		"team_id": "starter-pair",
		"goal":    "Verify HTTP member_overrides and POST /api/runs/{id}/members/{agentID}",
		"member_overrides": map[string]any{
			"coder": map[string]any{
				"backend":  "codex",
				"model":    "gpt-6.3-astra",
				"effort":   "medium",
				"autonomy": "supervised",
				"skills":   []string{"harness-meta"},
			},
			"reviewer": map[string]any{
				"persona_id": "curator",
				"backend":    "agy",
				"model":      "Gemini 4 Carbon",
				"effort":     "high",
				"autonomy":   "workspace-auto",
			},
		},
	}, &run); code != http.StatusCreated {
		t.Fatalf("POST /api/runs with member_overrides expected 201, got %d", code)
	}
	if run.Agents["coder"].Backend != "codex" || run.Agents["reviewer"].PersonaID != "curator" {
		t.Fatalf("unexpected initial run agent snapshots: %+v", run.Agents)
	}

	// Error cases on POST /api/runs/{id}/members/{agentID}: 404 unknown run, 400 unknown agent
	if code := doAPI(http.MethodPost, "/api/runs/run_nonexistent_404/members/coder", map[string]any{"model": "gpt-6.2-sol"}, nil); code != http.StatusNotFound {
		t.Fatalf("expected 404 on nonexistent run, got %d", code)
	}
	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/members/unknown_role", run.ID), map[string]any{"model": "gpt-6.2-sol"}, nil); code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown agentID, got %d", code)
	}

	// Wait until coder blocks on supervised permission, then call POST /api/runs/{id}/members/coder to switch model + full-access live!
	select {
	case <-coderBlocked:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for coder permission request")
	}
	time.Sleep(25 * time.Millisecond)

	var livePatched store.RunRecord
	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/members/coder", run.ID), map[string]any{
		"model":    "gpt-6.2-sol",
		"effort":   "high",
		"autonomy": "full-access",
	}, &livePatched); code != http.StatusOK {
		t.Fatalf("POST /api/runs/{id}/members/coder expected 200, got %d", code)
	}
	if livePatched.Agents["coder"].Model != "gpt-6.2-sol" || livePatched.Agents["coder"].Autonomy != "full-auto" {
		t.Fatalf("unexpected livePatched coder snapshot: %+v", livePatched.Agents["coder"])
	}

	r1, err := env.eng.WaitForRun(context.Background(), run.ID)
	if err != nil || r1.Status != store.RunStatusCompleted {
		t.Fatalf("expected round 1 completion, got %+v err=%v", r1, err)
	}
	if len(coderCodexModels) < 2 || coderCodexModels[0] != "gpt-6.3-astra" || coderCodexModels[1] != "gpt-6.2-sol" {
		t.Fatalf("expected live SetModel on codex coder (gpt-6.3-astra -> gpt-6.2-sol), got %v", coderCodexModels)
	}
	if !reviewerAgyPersonaOK {
		t.Fatalf("expected reviewer to run with overridden curator persona and Gemini 4 Carbon")
	}

	// 3. Switch coder from codex -> agy + reviewer persona on the COMPLETED run, then send follow-up task!
	var postCompletePatched store.RunRecord
	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/members/coder", run.ID), map[string]any{
		"persona_id": "reviewer",
		"backend":    "agy",
		"model":      "Gemini 4 Carbon",
		"effort":     "high",
	}, &postCompletePatched); code != http.StatusOK {
		t.Fatalf("POST /api/runs/{id}/members/coder on completed run expected 200, got %d", code)
	}
	if postCompletePatched.Agents["coder"].Backend != "agy" || postCompletePatched.Agents["coder"].ProviderSessionID != "" {
		t.Fatalf("expected backend=agy and cleared ProviderSessionID for hydration, got %+v", postCompletePatched.Agents["coder"])
	}

	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/runs/%s/messages", run.ID), map[string]any{
		"target_agent_id": "coder",
		"text":            "Finish polish on agy backend",
	}, nil); code != http.StatusOK {
		t.Fatalf("POST /api/runs/{id}/messages failed: %d", code)
	}
	r2, err := env.eng.WaitForRun(context.Background(), run.ID)
	if err != nil || r2.Status != store.RunStatusCompleted || !coderAgyHydratedOK {
		t.Fatalf("expected follow-up completion on agy with reviewer + ContextHydrator: r2=%+v hydratedOK=%v err=%v", r2, coderAgyHydratedOK, err)
	}

	// 4. Also verify POST /api/chats/{id}/promote accepts member_overrides!
	var chat store.ChatRecord
	if code := doAPI(http.MethodPost, "/api/chats", map[string]any{"title": "UI Draft"}, &chat); code != http.StatusCreated {
		t.Fatalf("POST /api/chats failed: %d", code)
	}
	var promoted store.RunRecord
	if code := doAPI(http.MethodPost, fmt.Sprintf("/api/chats/%s/promote", chat.ID), map[string]any{
		"team_id": "starter-pair",
		"goal":    "Promoted run with member_overrides",
		"member_overrides": map[string]any{
			"coder": map[string]any{
				"persona_id": "reviewer",
				"backend":    "agy",
				"model":      "Gemini 4 Carbon",
				"autonomy":   "full-access",
			},
		},
	}, &promoted); code != http.StatusCreated {
		t.Fatalf("POST /api/chats/{id}/promote with member_overrides expected 201, got %d", code)
	}
	if promoted.MemberOverrides["coder"].PersonaID != "reviewer" || promoted.Agents["coder"].Model != "Gemini 4 Carbon" {
		t.Fatalf("expected member_overrides applied to promoted run, got overrides=%+v agent=%+v", promoted.MemberOverrides, promoted.Agents["coder"])
	}
	_, _ = env.eng.WaitForRun(context.Background(), promoted.ID)
}

func TestFilePeek(t *testing.T) {
	env := setupTestServer(t, nil)
	// Match the canonical grants stored by engine.normalizeContext. On Windows
	// the temporary directory may contain a short (8.3) path component.
	canonicalTempDir := func() string {
		t.Helper()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	parent := canonicalTempDir()
	root := filepath.Join(parent, "repo")
	for _, dir := range []string{"src", ".git", "config"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{"src/a.go": "package a\n", "../outside": "private", ".env": "private", "config/.env.local": "private", ".git/config": "private", "local.yaml": "private", "x.PEM": "private", "large": strings.Repeat("a\n", 150000), "binary": "a\x00b"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	symlinksOK := true
	for name, dest := range map[string]string{"link": "../outside", "up": "..", "secret": ".env", "ok": "src/a.go"} {
		if err := os.Symlink(dest, filepath.Join(root, name)); err != nil {
			if runtime.GOOS == "windows" {
				symlinksOK = false
				break
			}
			t.Fatal(err)
		}
	}
	extra := canonicalTempDir()
	focus := filepath.Join(parent, "spec.md")
	for _, p := range []string{focus, filepath.Join(extra, "doc"), filepath.Join(extra, ".envdev")} {
		if err := os.WriteFile(p, []byte("ok"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if symlinksOK {
		if err := os.Symlink(filepath.Join(parent, "outside"), filepath.Join(extra, "escape")); err != nil {
			if runtime.GOOS == "windows" {
				symlinksOK = false
			} else {
				t.Fatal(err)
			}
		}
	}
	c, err := env.st.CreateChat(store.ChatRecord{Cwd: root, ContextPaths: []string{extra, focus}, FocusFiles: []string{focus}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := env.st.CreateRun(store.RunRecord{Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	chat, run := "chat_id="+c.ID, "run_id="+r.ID
	dirStatus := http.StatusBadRequest
	if runtime.GOOS == "windows" {
		// openCanonical rejects directories before the handler can stat them.
		dirStatus = http.StatusForbidden
	}
	cases := []struct {
		scope, path string
		want        int
	}{
		{chat, filepath.Join(extra, "doc"), 200}, {chat, focus, 200}, {chat, filepath.Join(extra, ".envdev"), 403}, {run, focus, 403},
		{chat, "src/a.go", 200}, {chat, filepath.Join(root, "src/a.go"), 200},
		{chat, "../outside", 403}, {chat, filepath.Join(parent, "outside"), 403},
		{chat, ".env", 403}, {chat, "config/.env.local", 403}, {chat, ".git/config", 403}, {chat, "local.yaml", 403}, {chat, "x.PEM", 403},
		{chat, "src", dirStatus}, {chat, "binary", 415}, {chat, "large", 200}, {chat, "", 400}, {"", "src/a.go", 400}, {chat + "&" + run, "src/a.go", 400}, {"chat_id=missing", "src/a.go", 404}, {chat, "missing", 404}, {chat, "unauthorized", 401},
	}
	if symlinksOK {
		cases = append(cases,
			struct {
				scope, path string
				want        int
			}{chat, filepath.Join(extra, "escape"), 403},
			struct {
				scope, path string
				want        int
			}{run, "ok", 200},
			struct {
				scope, path string
				want        int
			}{chat, "link", 403},
			struct {
				scope, path string
				want        int
			}{chat, "up/outside", 403},
			struct {
				scope, path string
				want        int
			}{chat, "secret", 403},
		)
	}
	for _, tc := range cases {
		t.Run(tc.scope+"/"+tc.path, func(t *testing.T) {
			req, err := http.NewRequest("GET", env.baseURL+"/api/files/peek?"+tc.scope+"&path="+url.QueryEscape(tc.path), nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want != 401 {
				req.Header.Set("Authorization", "Bearer "+env.authToken)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("got %d want %d", resp.StatusCode, tc.want)
			}
			if tc.want != 200 {
				return
			}
			var got struct {
				Content, Path string
				Truncated     bool
				Lines         int `json:"total_lines"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			if tc.path == "large" {
				if !got.Truncated || len(got.Content) != 256<<10 {
					t.Fatal("invalid truncation")
				}
			} else if tc.path == focus || tc.path == filepath.Join(extra, "doc") {
				if got.Content != "ok" {
					t.Fatal("invalid external source")
				}
			} else if got.Content != "package a\n" || got.Path != "src/a.go" || got.Lines != 1 || got.Truncated {
				t.Fatal("invalid source")
			}
		})
	}
}

func TestDrainRejectsMessagesAndForceCancels(t *testing.T) {
	env := setupTestServer(t, nil)
	ctx, finish, err := env.eng.ReserveChat(context.Background(), "chat")
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	env.eng.BeginDrain(false)
	for _, path := range []string{"/api/chats/chat/messages", "/api/runs/run/messages"} {
		req, err := http.NewRequest("POST", env.baseURL+path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+env.authToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 503 {
			t.Fatal(resp.Status)
		}
	}
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	env.eng.BeginDrain(true)
	if ctx.Err() != context.Canceled {
		t.Fatal("active turn not canceled")
	}
	if err := env.srv.SaveSessions(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(env.st.StateDir(), "session.token"))
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		t.Fatal(info, err)
	}
	// FileMode on Windows does not represent the file's ACL.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("session.token permissions: %04o", info.Mode().Perm())
	}
}

func TestRunDetailSnapshotAndSSEResume(t *testing.T) {
	env := setupTestServer(t, nil)
	run, err := env.st.CreateRun(store.RunRecord{Goal: "snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	get := func(path string) io.ReadCloser {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, env.baseURL+"/api/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+env.authToken)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("%s: %s", path, resp.Status)
		}
		return resp.Body
	}
	path := "runs/" + run.ID
	detail := func(query string) server.RunDetailResponse {
		t.Helper()
		body := get(path + query)
		defer body.Close()
		var d server.RunDetailResponse
		if err := json.NewDecoder(body).Decode(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := detail(""); d.Events == nil || len(d.Events) != 0 || d.LastSeq != 0 {
		t.Fatalf("empty snapshot: %+v", d)
	}

	var journal bytes.Buffer
	enc := json.NewEncoder(&journal)
	var seq int64
	add := func(kind, agent, payload string) {
		seq += 2 // The cursor must be independent of array length.
		if err := enc.Encode(store.Event{Seq: seq, Type: kind, AgentID: agent, Payload: json.RawMessage(payload)}); err != nil {
			t.Fatal(err)
		}
	}
	add("turn_started", "a", "{}")
	for i := 0; i < 2100; i++ {
		add("thought_delta", "a", `{"text":"я "}`)
	}
	add("thought_delta", "b", `{"text":"other"}`)
	add("message_queued", "a", `{"to":"b","summary":"hi"}`)
	add("tool_call", "a", `{"tool_name":"read"}`)
	add("tool_call_update", "a", `{"tool_status":"completed"}`)
	add("turn_completed", "a", `{"text":"done","usage":{"total_tokens":42}}`)
	add("turn_started", "a", "{}")
	add("text_delta", "a", `{"text":"keep","extra":1}`)
	for i := 0; i < 2100; i++ {
		add("text_delta", "a", `{"text":"x"}`)
	}
	journal.WriteString(`{"seq":`) // Recovery belongs to the writer, never to GET.
	file := filepath.Join(env.st.RunDir(run.ID), "events.jsonl")
	if err := os.WriteFile(file, journal.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	tail := detail("")
	if tail.TotalEvents != seq/2 || tail.LastSeq != seq || tail.OldestSeq != seq-998 || !tail.HasMore || len(tail.Events) != 1 || tail.Events[0].Seq != seq {
		t.Fatalf("default tail cursors: %+v", tail)
	}
	pageBody := get(fmt.Sprintf("%s/events_page?before_seq=%d", path, tail.OldestSeq))
	defer pageBody.Close()
	var page server.EventsPageResponse
	if err := json.NewDecoder(pageBody).Decode(&page); err != nil || page.OldestSeq != seq-1598 || page.NewestSeq != seq-1000 || page.LastSeq != seq || !page.HasMore || len(page.Events) != 1 || page.Events[0].Seq != page.NewestSeq {
		t.Fatalf("page: %+v %v", page, err)
	}
	d := detail("?tail_limit=0")
	if d.ID != run.ID || d.Goal != run.Goal || d.LastSeq != seq || len(d.Events) != 10 {
		t.Fatalf("snapshot id=%q goal=%q cursor=%d events=%d", d.ID, d.Goal, d.LastSeq, len(d.Events))
	}
	for i, want := range []string{"{}", `{"text":"` + strings.Repeat("я ", 2100) + `"}`,
		`{"text":"other"}`, `{"to":"b","summary":"hi"}`, `{"tool_name":"read"}`,
		`{"tool_status":"completed"}`, `{"text":"done","usage":{"total_tokens":42}}`, "{}",
		`{"text":"keep","extra":1}`, `{"text":"` + strings.Repeat("x", 2100) + `"}`} {
		if got := string(d.Events[i].Payload); got != want {
			t.Fatalf("event %d: got %q, want %q", i, got, want)
		}
	}
	if d.Events[1].Type != "thought_delta" || d.Events[2].AgentID != "b" || d.Events[9].Type != "text_delta" {
		t.Fatal("delta boundary lost")
	}
	if refresh := detail("?events=0"); refresh.ID != run.ID || len(refresh.Events) != 0 {
		t.Fatal("expected metadata only")
	}
	if data, err := os.ReadFile(file); err != nil || !bytes.Equal(data, journal.Bytes()) {
		t.Fatalf("GET changed journal or failed to read: %v", err)
	}
	appendMessage := func() {
		if _, err := env.st.AppendRunEvent(run.ID, "user_message", "a", map[string]string{"text": "next"}); err != nil {
			t.Fatal(err)
		}
	}
	appendMessage()
	stream := get(fmt.Sprintf("%s/events?after_seq=%d", path, d.LastSeq))
	defer stream.Close()
	appendMessage()
	scan := bufio.NewScanner(stream)
	for n := int64(1); n <= 2; {
		if !scan.Scan() {
			t.Fatalf("missing SSE event %d: %v", n, scan.Err())
		}
		if data, ok := strings.CutPrefix(scan.Text(), "data: "); ok {
			var ev store.Event
			if err := json.Unmarshal([]byte(data), &ev); err != nil || ev.Seq != seq+n || ev.Type != "user_message" {
				t.Fatalf("unexpected SSE event %s: %v", data, err)
			}
			n++
		}
	}

	env.st.SetJournalRotateBytes(1)
	if _, err = env.st.AppendRunEvent(run.ID, "permission_requested", "b", map[string]string{"request_id": "req"}); err != nil {
		t.Fatal(err)
	}
	if _, err = env.st.AppendRunEvent(run.ID, "agent_asked_user", "b", map[string]string{"question": "port?"}); err != nil {
		t.Fatal(err)
	}
	appendMessage()
	for _, query := range []string{"?events=0", "?tail_limit=1"} {
		p := detail(query)
		if p.LastSeq != seq+5 || len(p.PendingPermissions) != 1 || p.PendingPermissions[0].RequestID != "req" || len(p.PendingQuestions) != 1 || p.PendingQuestions[0].Question != "port?" {
			t.Fatalf("pending requests missing %s: %+v", query, p)
		}
	}
	chat, err := env.st.CreateChat(store.ChatRecord{})
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []string{"one", "two"} {
		if _, err := env.st.AppendChatEvent(chat.ID, "text_delta", "assistant", map[string]string{"text": chunk}); err != nil {
			t.Fatal(err)
		}
	}
	body := get("chats/" + chat.ID)
	defer body.Close()
	var c server.ChatDetailResponse
	if err := json.NewDecoder(body).Decode(&c); err != nil || c.LastSeq != 2 || len(c.Events) != 1 || string(c.Events[0].Payload) != `{"text":"onetwo"}` {
		t.Fatalf("chat snapshot: %+v, %v", c, err)
	}
}
