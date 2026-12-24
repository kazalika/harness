package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/engine"
	"harness/web"
)

// Options configures the local Harness HTTP + SSE + /mcp daemon server.
type Options struct {
	Executable, Version string
	Hot                 bool
	Engine              *engine.Engine
	Host                string
	Port                int // 0 binds an ephemeral port on 127.0.0.1 and updates Engine.SetMCPEndpointURL
	AuthToken           string
	QuotaCacheTTL       time.Duration
	HeartbeatInterval   time.Duration
}

type quotaCacheState struct {
	fetchedAt   time.Time
	QuotaErrors map[string]string                 `json:"quota_errors,omitempty"`
	Quotas      map[string]*adapter.QuotaSnapshot `json:"quotas,omitempty"`
	Quota       *adapter.QuotaSnapshot            `json:"quota,omitempty"`
}

// Server serves the unified loopback REST API, SSE streams, embedded Web UI, and /mcp coordination bus.
type Server struct {
	up                updater
	eng               *engine.Engine
	host              string
	configuredPort    int
	actualPort        atomic.Int32
	authToken         string
	quotaCacheTTL     time.Duration
	heartbeatInterval time.Duration

	staticFS  fs.FS
	indexHTML []byte
	handler   http.Handler
	httpSrv   *http.Server
	ipv6Ln    net.Listener

	bgCtx    context.Context
	bgCancel context.CancelFunc

	sessionsMu sync.RWMutex
	sessions   map[string]time.Time

	quotaMu    sync.Mutex
	quotaCache quotaCacheState
}

// New creates a new loopback Server instance.
func New(opts Options) (*Server, error) {
	if opts.Engine == nil {
		return nil, fmt.Errorf("server requires engine.Engine")
	}

	srvCfg := opts.Engine.Workspace().EffectiveServer()
	host := strings.TrimSpace(opts.Host)
	if host == "" {
		host = strings.TrimSpace(srvCfg.Host)
	}
	if host == "" || strings.EqualFold(host, "localhost") {
		host = config.DefaultHost
	}
	if host != "127.0.0.1" {
		return nil, fmt.Errorf("refusing to bind non-loopback host %q: harness daemon must listen strictly on 127.0.0.1", host)
	}

	port := opts.Port
	if port < 0 {
		return nil, fmt.Errorf("invalid port %d", port)
	}

	authToken := strings.TrimSpace(opts.AuthToken)
	if authToken == "" {
		var err error
		authToken, err = opts.Engine.Store().EnsureAuthToken()
		if err != nil {
			return nil, fmt.Errorf("ensure daemon auth token: %w", err)
		}
	}

	quotaTTL := opts.QuotaCacheTTL
	if quotaTTL <= 0 {
		quotaTTL = 30 * time.Second
	}
	hbInterval := opts.HeartbeatInterval
	if hbInterval <= 0 {
		hbInterval = 15 * time.Second
	}

	stFS, err := web.StaticFS()
	if err != nil {
		return nil, fmt.Errorf("load embedded web static FS: %w", err)
	}
	idxBytes, err := fs.ReadFile(stFS, "index.html")
	if err != nil {
		return nil, fmt.Errorf("read embedded index.html: %w", err)
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())

	s := &Server{
		eng:               opts.Engine,
		host:              "127.0.0.1",
		configuredPort:    port,
		authToken:         authToken,
		quotaCacheTTL:     quotaTTL,
		heartbeatInterval: hbInterval,
		staticFS:          stFS,
		indexHTML:         idxBytes,
		bgCtx:             bgCtx,
		bgCancel:          bgCancel,
		sessions:          make(map[string]time.Time),
	}
	if port > 0 {
		s.actualPort.Store(int32(port))
		s.eng.SetMCPEndpointURL(fmt.Sprintf("http://127.0.0.1:%d/mcp", port))
	}

	if err := s.initUpgrade(opts); err != nil {
		bgCancel()
		return nil, err
	}
	s.handler = s.buildRoutes()
	s.httpSrv = &http.Server{
		Handler:           s.handler,
		BaseContext:       func(net.Listener) context.Context { return s.bgCtx },
		ReadHeaderTimeout: 10 * time.Second,
		// WriteTimeout is intentionally 0 so long-lived SSE streams and MCP ask_user calls do not drop.
	}
	return s, nil
}

// Handler returns the root HTTP handler (useful for tests).
func (s *Server) Handler() http.Handler {
	return s.handler
}

// AuthToken returns the daemon authentication token.
func (s *Server) AuthToken() string {
	return s.authToken
}

// Port returns the actual bound TCP port (or configured port before Listen).
func (s *Server) Port() int {
	if p := int(s.actualPort.Load()); p > 0 {
		return p
	}
	return s.configuredPort
}

// BaseURL returns "http://127.0.0.1:<port>".
func (s *Server) BaseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", s.Port())
}

// BootstrapURL returns the one-step browser authentication URL.
func (s *Server) BootstrapURL() string {
	return fmt.Sprintf("%s/auth/bootstrap?token=%s", s.BaseURL(), s.authToken)
}

// Listen binds strictly to loopback 127.0.0.1:<port> on macOS/Linux, and on WSL2 binds 0.0.0.0:<port>
// guarded by a loopback/Hyper-V-host filter because Windows 11's wslrelay.exe only forwards ports to
// Windows localhost/127.0.0.1 when the Linux socket binds INADDR_ANY (0.0.0.0).
func (s *Server) Listen() (net.Listener, error) {
	bindIP := "127.0.0.1"
	wslMode := isWSL2Runtime()
	if wslMode {
		bindIP = "0.0.0.0"
	}
	addr := net.JoinHostPort(bindIP, strconv.Itoa(s.configuredPort))
	rawLn, err := net.Listen("tcp4", addr)
	if err != nil {
		return nil, err
	}
	actualPort := s.configuredPort
	if tcpAddr, ok := rawLn.Addr().(*net.TCPAddr); ok {
		actualPort = tcpAddr.Port
		s.actualPort.Store(int32(tcpAddr.Port))
		s.eng.SetMCPEndpointURL(fmt.Sprintf("http://127.0.0.1:%d/mcp", tcpAddr.Port))
	}
	ln := rawLn
	if wslMode {
		ln = &wslLocalGuardListener{Listener: rawLn}
	}
	if actualPort > 0 {
		if ln6, err6 := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(actualPort))); err6 == nil {
			s.ipv6Ln = ln6
		}
	}
	return ln, nil
}

func isWSL2Runtime() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	b, err := os.ReadFile("/proc/version")
	if err != nil {
		return false
	}
	lower := strings.ToLower(string(b))
	return strings.Contains(lower, "microsoft") || strings.Contains(lower, "wsl")
}

type wslLocalGuardListener struct {
	net.Listener
}

func (l *wslLocalGuardListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if tcpRemote, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
			ip := tcpRemote.IP
			if ip != nil && !ip.IsLoopback() && !ip.IsPrivate() {
				_ = conn.Close()
				continue
			}
		}
		return conn, nil
	}
}

// Serve accepts HTTP connections on an existing listener (and the companion [::1] loopback listener if bound).
func (s *Server) Serve(ln net.Listener) error {
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
		s.actualPort.Store(int32(tcpAddr.Port))
		s.eng.SetMCPEndpointURL(fmt.Sprintf("http://127.0.0.1:%d/mcp", tcpAddr.Port))
	}
	if s.ipv6Ln != nil {
		ln6 := s.ipv6Ln
		go func() {
			_ = s.httpSrv.Serve(ln6)
		}()
	}
	err := s.httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// ListenAndServe binds to 127.0.0.1:<port> and serves until Shutdown.
func (s *Server) ListenAndServe() error {
	ln, err := s.Listen()
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Shutdown closes HTTP and SSE connections. Engine.Close joins the chat executors.
func (s *Server) Shutdown(ctx context.Context) error {
	s.bgCancel()
	if s.ipv6Ln != nil {
		_ = s.ipv6Ln.Close()
	}
	err := s.httpSrv.Shutdown(ctx)
	// A client can still be sending a request body after all turns have drained.
	// Close its socket before exec so a slow request cannot strand a stopped daemon.
	if errors.Is(err, context.DeadlineExceeded) {
		log.Print("HTTP shutdown timed out, closing remaining connections")
		err = s.httpSrv.Close()
	}
	return err
}

func (s *Server) buildRoutes() http.Handler {
	rootMux := http.NewServeMux()

	// 1. Agent coordination MCP bus (authenticates via HARNESS_AGENT_TOKEN inside MCPHandler).
	rootMux.Handle("/mcp", s.eng.MCPHandler())

	// 2. Browser session bootstrap & logout.
	rootMux.HandleFunc("GET /auth/bootstrap", s.handleAuthBootstrap)
	rootMux.HandleFunc("POST /auth/bootstrap", s.handleAuthBootstrap)
	rootMux.HandleFunc("POST /auth/logout", s.handleAuthLogout)

	// 3. Protected REST + SSE API (/api/*).
	apiMux := http.NewServeMux()

	// System & Catalog
	apiMux.HandleFunc("GET /api/system/status", s.handleSystemStatus)
	apiMux.HandleFunc("GET /api/system/upgrade/check", s.checkUpgrade)
	apiMux.HandleFunc("POST /api/system/upgrade", s.startUpgrade)
	apiMux.HandleFunc("GET /api/files/peek", s.handleFilePeek)
	apiMux.HandleFunc("POST /api/system/profile-set", s.handleSetProfileSet)
	apiMux.HandleFunc("POST /api/system/autonomy", s.handleSetSystemAutonomy)
	apiMux.HandleFunc("GET /api/catalog", s.handleGetCatalog)
	apiMux.HandleFunc("POST /api/catalog/upsert", s.handleUpsertCatalog)
	apiMux.HandleFunc("POST /api/catalog/validate", s.handleValidateCatalog)

	// Single Chat API
	apiMux.HandleFunc("GET /api/chats", s.handleListChats)
	apiMux.HandleFunc("POST /api/chats", s.handleCreateChat)
	apiMux.HandleFunc("GET /api/chats/{id}", s.handleGetChat)
	apiMux.HandleFunc("DELETE /api/chats/{id}", s.handleDeleteChat)
	apiMux.HandleFunc("POST /api/chats/{id}/messages", s.handleSendChatMessage)
	apiMux.HandleFunc("POST /api/chats/{id}/model", s.handleSwitchChatModel)
	apiMux.HandleFunc("POST /api/chats/{id}/cancel", s.handleCancelChatTurn)
	apiMux.HandleFunc("POST /api/chats/{id}/permissions/{reqID}", s.handleResolveChatPermission)
	apiMux.HandleFunc("POST /api/chats/{id}/context", s.handleChatContext)
	apiMux.HandleFunc("POST /api/chats/{id}/promote", s.handlePromoteChat)
	apiMux.HandleFunc("GET /api/chats/{id}/events", s.handleChatEventsSSE)

	// Team Runs API
	apiMux.HandleFunc("GET /api/runs", s.handleListRuns)
	apiMux.HandleFunc("POST /api/runs", s.handleStartRun)
	apiMux.HandleFunc("GET /api/runs/{id}", s.handleGetRun)
	apiMux.HandleFunc("DELETE /api/runs/{id}", s.handleDeleteRun)
	apiMux.HandleFunc("POST /api/runs/{id}/messages", s.handleSendRunMessage)
	apiMux.HandleFunc("POST /api/runs/{id}/pause", s.handlePauseRun)
	apiMux.HandleFunc("POST /api/runs/{id}/resume", s.handleResumeRun)
	apiMux.HandleFunc("POST /api/runs/{id}/wrapup", s.handleWrapUpRun)
	apiMux.HandleFunc("POST /api/runs/{id}/stop", s.handleStopRun)
	apiMux.HandleFunc("POST /api/runs/{id}/autonomy", s.handleSetRunAutonomy)
	apiMux.HandleFunc("POST /api/runs/{id}/members", s.handleAddRunMember)
	apiMux.HandleFunc("DELETE /api/runs/{id}/members/{agentID}", s.handleRemoveRunMember)
	apiMux.HandleFunc("POST /api/runs/{id}/members/{agentID}", s.handleUpdateRunMember)
	apiMux.HandleFunc("POST /api/runs/{id}/permissions/{reqID}", s.handleResolveRunPermission)
	apiMux.HandleFunc("GET /api/runs/{id}/artifacts", s.handleListRunArtifacts)
	apiMux.HandleFunc("GET /api/runs/{id}/artifacts/{name}", s.handleGetRunArtifact)
	apiMux.HandleFunc("GET /api/runs/{id}/events_page", s.handleRunEventsPage)
	apiMux.HandleFunc("GET /api/runs/{id}/events", s.handleRunEventsSSE)

	// Global SSE stream
	apiMux.HandleFunc("GET /api/events", s.handleGlobalEventsSSE)

	// Track 1: Chat Queue
	apiMux.HandleFunc("DELETE /api/chats/{id}/queue/{msgID}", s.handleEditChatQueue)
	apiMux.HandleFunc("POST /api/chats/{id}/queue/{msgID}/promote", s.handleEditChatQueue)

	// Track 2: In-Harness CLI inspection & upgrades
	apiMux.HandleFunc("GET /api/system/cli", s.handleListCLIs)
	apiMux.HandleFunc("POST /api/system/cli/{backend}/update", s.handleUpdateCLI)

	// Track 3: analytics and model notes.
	apiMux.HandleFunc("GET /api/stats", s.handleStats)
	apiMux.HandleFunc("GET /api/models/insights", s.handleInsights)
	apiMux.HandleFunc("PUT /api/models/notes", s.handleModelNote)

	rootMux.Handle("/api/", s.withAPISecurity(s.guardDrain(apiMux)))

	// 4. Embedded static assets & SPA root.
	fileServer := http.FileServer(http.FS(s.staticFS))
	rootMux.Handle("/static/", http.StripPrefix("/static/", s.withStaticHeaders(fileServer)))
	rootMux.Handle("GET /favicon.ico", http.RedirectHandler("/static/favicon.svg", http.StatusFound))
	rootMux.HandleFunc("GET /{$}", s.handleUIRoot)

	return rootMux
}

func (s *Server) withStaticHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleUIRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	setHTMLSecurityHeaders(w)
	if !s.hasValidCookieSession(r) {
		s.renderLoginPromptPage(w, http.StatusOK, "")
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.indexHTML)
}
