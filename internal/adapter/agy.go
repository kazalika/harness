package adapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

var forbiddenSubagentTools = map[string]bool{
	"invoke_subagent": true,
	"define_subagent": true,
	"swarm":           true,
	"run_workflow":    true,
	"Task":            true,
}

// AgyConfig configures AgyAdapter binary location, state isolation directory, and grace periods.
type AgyConfig struct {
	BinaryPath        string
	StateDir          string        // e.g. ~/.harness/state (isolated dir created at <StateDir>/agy-gemini)
	RealGeminiDir     string        // Optional override for ~/.gemini (used in tests)
	KillGracePeriod   time.Duration // Default 3s
	CancelGracePeriod time.Duration // Default 3s
}

// AgyAdapter implements BackendAdapter for Antigravity CLI (`agy acp --stdio` + `agy usage --json`).
type AgyAdapter struct {
	cfg AgyConfig
}

// NewAgyAdapter creates an AgyAdapter with sensible defaults.
func NewAgyAdapter(cfg AgyConfig) *AgyAdapter {
	if strings.TrimSpace(cfg.BinaryPath) == "" {
		cfg.BinaryPath = "agy"
	}
	if cfg.KillGracePeriod <= 0 {
		cfg.KillGracePeriod = 3 * time.Second
	}
	if cfg.CancelGracePeriod <= 0 {
		cfg.CancelGracePeriod = 3 * time.Second
	}
	return &AgyAdapter{cfg: cfg}
}

func (a *AgyAdapter) Name() string {
	return "agy"
}

func (a *AgyAdapter) resolveBinary() (string, error) {
	bin := strings.TrimSpace(a.cfg.BinaryPath)
	if bin == "" {
		bin = "agy"
	}
	if p, err := exec.LookPath(bin); err == nil {
		return p, nil
	}
	// When using default bare "agy" and daemon PATH lacks user-local bin dirs, check OS-specific fallbacks.
	if cand, ok := resolveDefaultFallbackBinary(bin, "agy"); ok {
		return cand, nil
	}
	return "", fmt.Errorf("agy binary %q not found in PATH", bin)
}

func (a *AgyAdapter) realGeminiDir() (string, error) {
	if strings.TrimSpace(a.cfg.RealGeminiDir) != "" {
		return a.cfg.RealGeminiDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home for ~/.gemini: %w", err)
	}
	return filepath.Join(home, ".gemini"), nil
}

// EnsureIsolatedGeminiDir prepares <StateDir>/agy-gemini with a POSIX symlink
// antigravity-cli -> <RealGeminiDir>/antigravity-cli and an empty config/mcp_config.json.
func (a *AgyAdapter) EnsureIsolatedGeminiDir() (string, error) {
	if strings.TrimSpace(a.cfg.StateDir) == "" {
		return "", fmt.Errorf("AgyAdapter StateDir is required when IsolateGlobalMCP is enabled")
	}
	realGemini, err := a.realGeminiDir()
	if err != nil {
		return "", err
	}

	isoDir := filepath.Join(a.cfg.StateDir, "agy-gemini")
	cfgDir := filepath.Join(isoDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		return "", fmt.Errorf("create isolated gemini config dir: %w", err)
	}

	mcpCfgPath := filepath.Join(cfgDir, "mcp_config.json")
	const emptyMCP = "{\"mcpServers\":{}}\n"
	if existing, err := os.ReadFile(mcpCfgPath); err != nil || string(existing) != emptyMCP {
		if err := os.WriteFile(mcpCfgPath, []byte(emptyMCP), 0o644); err != nil {
			return "", fmt.Errorf("write isolated mcp_config.json: %w", err)
		}
	}

	targetAuthDir := filepath.Join(realGemini, "antigravity-cli")
	linkPath := filepath.Join(isoDir, "antigravity-cli")
	if fi, err := os.Lstat(linkPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			if dest, rErr := os.Readlink(linkPath); rErr == nil && dest == targetAuthDir {
				return isoDir, nil
			}
		}
		_ = os.RemoveAll(linkPath)
	}
	if err := os.Symlink(targetAuthDir, linkPath); err != nil {
		return "", fmt.Errorf("symlink %s -> %s: %w", linkPath, targetAuthDir, err)
	}
	return isoDir, nil
}

// Doctor checks agy binary installation, OAuth token presence, and CLI execution status.
func (a *AgyAdapter) Doctor(ctx context.Context) (BackendHealth, error) {
	health := BackendHealth{
		Backend: "agy",
		Details: make(map[string]string),
	}

	resolvedBin, err := a.resolveBinary()
	if err != nil {
		health.Ready = false
		health.Message = fmt.Sprintf("agy binary %q not found in PATH", a.cfg.BinaryPath)
		return health, nil
	}
	health.BinaryPath = resolvedBin

	// Check version lightly (--version)
	verCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	verCmd := exec.CommandContext(verCtx, resolvedBin, "--version")
	configureCommandContextGroup(verCmd)
	if out, vErr := verCmd.CombinedOutput(); vErr == nil {
		health.Version = strings.TrimSpace(string(out))
	}

	// Check Google One OAuth directory presence without reading token secret content.
	if realGemini, gErr := a.realGeminiDir(); gErr == nil {
		oauthPath := filepath.Join(realGemini, "antigravity-cli", "antigravity-oauth-token")
		if info, sErr := os.Stat(oauthPath); sErr == nil && !info.IsDir() && info.Size() > 0 {
			health.Authenticated = true
			health.Details["oauth_token"] = "present"
		} else {
			health.Details["oauth_token"] = "missing"
			if os.IsNotExist(sErr) {
				probe, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				if snap, err := a.QueryQuota(probe); err == nil && len(snap.Groups) > 0 {
					health.Authenticated = true
					health.Details["oauth_token"] = "cli_keychain"
				}
			}
		}
	}

	health.Ready = true
	if health.Authenticated {
		health.Message = "agy ACP runtime ready and authenticated"
	} else {
		health.Message = "agy binary found (run 'agy login' if OAuth session is not initialized)"
	}
	return health, nil
}

// ListModels queries `agy models` (TSV output) and falls back to the empirical spike catalog.
func (a *AgyAdapter) ListModels(ctx context.Context) ([]ModelInfo, error) {
	resolvedBin, err := a.resolveBinary()
	if err != nil {
		return DefaultAgyModels(), nil
	}

	cmdCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, resolvedBin, "models")
	configureCommandContextGroup(cmd)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return DefaultAgyModels(), nil
	}

	var models []ModelInfo
	scanner := bufio.NewScanner(&stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		id := strings.TrimSpace(parts[0])
		if id == "" {
			continue
		}
		display := id
		if len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
			display = strings.TrimSpace(parts[1])
		}
		models = append(models, ModelInfo{
			ID:          id,
			DisplayName: display,
			Backend:     "agy",
			QuotaGroup:  QuotaGroupForModel(id),
		})
	}
	if len(models) == 0 {
		return DefaultAgyModels(), nil
	}
	return models, nil
}

type agyUsageResponse struct {
	Status  string `json:"status"`
	Command struct {
		Name string `json:"name"`
		Data struct {
			Description string `json:"description"`
			Groups      []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Buckets     []struct {
					ID                string  `json:"id"`
					Name              string  `json:"name"`
					Description       string  `json:"description"`
					Window            string  `json:"window"`
					RemainingFraction float64 `json:"remaining_fraction"`
					ResetTime         string  `json:"reset_time,omitempty"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

// QueryQuota executes `agy usage --json` and parses command.data.groups[].buckets[].
func (a *AgyAdapter) QueryQuota(ctx context.Context) (*QuotaSnapshot, error) {
	resolvedBin, err := a.resolveBinary()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBackendUnavailable, err)
	}

	cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, resolvedBin, "usage", "--json")
	configureCommandContextGroup(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("agy usage --json failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	return ParseAgyUsageJSON(stdout.Bytes())
}

// ParseAgyUsageJSON parses the JSON payload produced by `agy usage --json`.
func ParseAgyUsageJSON(raw []byte) (*QuotaSnapshot, error) {
	var parsed agyUsageResponse
	if err := json.Unmarshal(bytes.TrimSpace(raw), &parsed); err != nil {
		return nil, fmt.Errorf("decode agy usage json: %w", err)
	}

	if !strings.EqualFold(parsed.Status, "SUCCESS") {
		return nil, fmt.Errorf("agy usage did not succeed")
	}
	snap := &QuotaSnapshot{
		Backend:   "agy",
		FetchedAt: time.Now().UTC(),
		Groups:    make([]QuotaGroup, 0, len(parsed.Command.Data.Groups)),
	}
	for _, g := range parsed.Command.Data.Groups {
		qg := QuotaGroup{
			Name:        g.Name,
			Description: g.Description,
			Buckets:     make([]QuotaBucket, 0, len(g.Buckets)),
		}
		for _, b := range g.Buckets {
			qb := QuotaBucket{
				ID:                b.ID,
				Name:              b.Name,
				Description:       b.Description,
				Window:            b.Window,
				RemainingFraction: b.RemainingFraction,
				RemainingPct:      b.RemainingFraction * 100.0,
			}
			if strings.TrimSpace(b.ResetTime) != "" {
				if ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(b.ResetTime)); err == nil {
					utc := ts.UTC()
					qb.ResetTime = &utc
				}
			}
			qg.Buckets = append(qg.Buckets, qb)
		}
		snap.Groups = append(snap.Groups, qg)
	}
	return snap, nil
}

// StartSession launches `agy acp --stdio`, performs ACP handshake, creates or loads the session,
// and explicitly configures model + mode (preventing the session/load model-reset trap).
func (a *AgyAdapter) StartSession(ctx context.Context, cfg SessionConfig) (AgentSession, error) {
	resolvedBin, err := a.resolveBinary()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBackendUnavailable, err)
	}

	cfg.Autonomy = NormalizeAutonomyMode(string(cfg.Autonomy))

	args := []string{"acp", "--stdio"}
	if cfg.IsolateGlobalMCP {
		isoDir, err := a.EnsureIsolatedGeminiDir()
		if err != nil {
			return nil, err
		}
		args = append(args, "--gemini-dir", isoDir)
	}
	if cfg.Unattended && cfg.Autonomy == AutonomyWorkspaceAuto {
		args = append(args, "--sandbox")
	}

	// Do NOT bind process lifetime to StartSession's short request ctx; session outlives StartSession until Close().
	cmd := exec.Command(resolvedBin, args...)
	if strings.TrimSpace(cfg.Cwd) != "" {
		cmd.Dir = cfg.Cwd
	}
	configureProcessGroup(cmd)

	// Merge environment variables (including skill required_env from local.env).
	envList := os.Environ()
	for k, v := range cfg.Env {
		envList = append(envList, k+"="+v)
	}
	cmd.Env = envList

	// Control pipe so child wrappers on POSIX systems can detect sudden parent death via FD EOF.
	ctrlRead, ctrlWrite := attachControlPipe(cmd)
	closeCtrlPipe := func() {
		if ctrlRead != nil {
			_ = ctrlRead.Close()
		}
		if ctrlWrite != nil {
			_ = ctrlWrite.Close()
		}
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		closeCtrlPipe()
		return nil, fmt.Errorf("agy stdin pipe: %w", err)
	}
	// Use an explicit os.Pipe for stdout rather than cmd.StdoutPipe() so cmd.Wait()
	// can run concurrently with readLoop without violating the os/exec.StdoutPipe contract.
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		closeCtrlPipe()
		return nil, fmt.Errorf("agy stdout pipe: %w", err)
	}
	cmd.Stdout = stdoutWrite

	var stderrBuf limitedBuffer
	stderrBuf.max = 32 * 1024
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		_ = stdin.Close()
		closeCtrlPipe()
		return nil, fmt.Errorf("start agy acp: %w", err)
	}
	_ = stdoutWrite.Close() // child owns write end; readLoop owns stdoutRead until EOF
	if ctrlRead != nil {
		_ = ctrlRead.Close() // child owns read end; parent holds ctrlWrite until Close()
	}

	sess := &agySession{
		adapter:     a,
		cfg:         cfg,
		cmd:         cmd,
		stdin:       stdin,
		ctrlWrite:   ctrlWrite,
		stderr:      &stderrBuf,
		waitDone:    make(chan struct{}),
		readerDone:  make(chan struct{}),
		pendingRPCs: make(map[string]chan rpcMessage),
		pendingPerm: make(map[string]chan bool),
	}

	go func() {
		_ = cmd.Wait()
		close(sess.waitDone)
	}()
	go func() {
		defer stdoutRead.Close()
		sess.readLoop(stdoutRead)
	}()

	if err := sess.handshakeAndInitSession(ctx); err != nil {
		_ = sess.Close()
		return nil, err
	}
	return sess, nil
}

// --- JSON-RPC 2.0 ACP Session ---

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

type activeTurnState struct {
	ctx            context.Context
	handler        StreamHandler
	done           chan struct{}
	seenToolCalls  map[string]bool
	toolCallsCount int
	textBuilder    strings.Builder
	lastUsage      *TokenUsage
}

type agySession struct {
	adapter   *AgyAdapter
	cfg       SessionConfig
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	ctrlWrite *os.File
	stderr    *limitedBuffer

	writeMu sync.Mutex
	nextID  atomic.Int64

	rpcMu       sync.Mutex
	pendingRPCs map[string]chan rpcMessage
	closed      bool

	autonomyMu sync.Mutex

	permMu      sync.Mutex
	pendingPerm map[string]chan bool

	promptMu   sync.Mutex
	turnMu     sync.Mutex
	activeTurn *activeTurnState

	sessionMu sync.RWMutex
	sessionID string

	waitDone   chan struct{}
	readerDone chan struct{}
	closeOnce  sync.Once
}

func (s *agySession) ProviderSessionID() string {
	s.sessionMu.RLock()
	defer s.sessionMu.RUnlock()
	return s.sessionID
}

func (s *agySession) setProviderSessionID(id string) {
	s.sessionMu.Lock()
	s.sessionID = id
	s.sessionMu.Unlock()
}

func normalizeRPCIDKey(raw json.RawMessage) string {
	return strings.TrimSpace(string(raw))
}

func (s *agySession) sendRawJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal rpc message: %w", err)
	}
	data = append(data, '\n')

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.stdin.Write(data); err != nil {
		return fmt.Errorf("write to agy acp stdin: %w", err)
	}
	return nil
}

func (s *agySession) callRPC(ctx context.Context, method string, params any, resultOut any) error {
	idNum := s.nextID.Add(1)
	rawID := json.RawMessage(fmt.Sprintf("%d", idNum))
	idKey := normalizeRPCIDKey(rawID)

	respCh := make(chan rpcMessage, 1)
	s.rpcMu.Lock()
	if s.closed {
		s.rpcMu.Unlock()
		return ErrSessionClosed
	}
	s.pendingRPCs[idKey] = respCh
	s.rpcMu.Unlock()

	defer func() {
		s.rpcMu.Lock()
		delete(s.pendingRPCs, idKey)
		s.rpcMu.Unlock()
	}()

	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("marshal %s params: %w", method, err)
		}
		rawParams = b
	}

	req := rpcMessage{
		JSONRPC: "2.0",
		ID:      rawID,
		Method:  method,
		Params:  rawParams,
	}
	if err := s.sendRawJSON(req); err != nil {
		return err
	}

	select {
	case resp, ok := <-respCh:
		if !ok {
			return fmt.Errorf("%w (stderr: %s)", ErrSessionClosed, strings.TrimSpace(s.stderr.String()))
		}
		if resp.Error != nil {
			return resp.Error
		}
		if resultOut != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, resultOut); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.readerDone:
		// Check if response arrived right before readerDone closed.
		select {
		case resp, ok := <-respCh:
			if ok {
				if resp.Error != nil {
					return resp.Error
				}
				if resultOut != nil && len(resp.Result) > 0 {
					return json.Unmarshal(resp.Result, resultOut)
				}
				return nil
			}
		default:
		}
		return fmt.Errorf("agy acp process exited unexpectedly while calling %s (stderr: %s)", method, strings.TrimSpace(s.stderr.String()))
	}
}

func (s *agySession) notifyRPC(method string, params any) error {
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	return s.sendRawJSON(rpcMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  rawParams,
	})
}

var (
	sessionUpdateMethodNeedle = []byte(`"session/update"`)
	jsonNullBytes             = []byte("null")
)

type rawJSONSlice []byte

func (r *rawJSONSlice) UnmarshalJSON(data []byte) error {
	*r = data
	return nil
}

type acpSessionUpdateEnvelope struct {
	ID     rawJSONSlice           `json:"id,omitempty"`
	Method string                 `json:"method,omitempty"`
	Params acpSessionUpdateParams `json:"params"`
}

func hasRPCID(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, jsonNullBytes)
}

func (s *agySession) readLoop(r io.Reader) {
	defer func() {
		close(s.readerDone)
		s.rpcMu.Lock()
		s.closed = true
		for k, ch := range s.pendingRPCs {
			delete(s.pendingRPCs, k)
			close(ch)
		}
		s.rpcMu.Unlock()
	}()

	lr := newBoundedLineReader(r, maxAdapterLineBytes)
	for {
		line, oversized, err := lr.readLine()
		if !oversized && len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 && trimmed[0] == '{' {
				if bytes.Contains(trimmed, sessionUpdateMethodNeedle) {
					var env acpSessionUpdateEnvelope
					if uErr := json.Unmarshal(trimmed, &env); uErr == nil {
						if env.Method == "session/update" && !hasRPCID(env.ID) {
							s.applySessionUpdate(&env.Params)
						} else {
							var msg rpcMessage
							if mErr := json.Unmarshal(trimmed, &msg); mErr == nil {
								s.dispatchIncoming(msg)
							}
						}
					}
				} else {
					var msg rpcMessage
					if uErr := json.Unmarshal(trimmed, &msg); uErr == nil {
						s.dispatchIncoming(msg)
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *agySession) dispatchIncoming(msg rpcMessage) {
	hasID := hasRPCID(msg.ID)

	switch {
	case msg.Method != "" && hasID:
		// Server -> Client RPC request (e.g. session/request_permission with string `"id": "1"`).
		// Must handle in its own goroutine so reader loop stays unblocked!
		go s.handleServerRequest(msg)

	case msg.Method != "" && !hasID:
		// Server -> Client notification (e.g. session/update).
		if msg.Method == "session/update" {
			s.handleSessionUpdate(msg.Params)
		}

	case msg.Method == "" && hasID:
		// Response to a Client -> Server RPC call.
		key := normalizeRPCIDKey(msg.ID)
		s.rpcMu.Lock()
		ch, ok := s.pendingRPCs[key]
		s.rpcMu.Unlock()
		if ok {
			select {
			case ch <- msg:
			default:
			}
		}
	}
}

func (s *agySession) handshakeAndInitSession(ctx context.Context) error {
	initParams := map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo": map[string]any{
			"name":    "harness",
			"version": "0.2.0",
		},
	}
	var initRes map[string]any
	if err := s.callRPC(ctx, "initialize", initParams, &initRes); err != nil {
		return fmt.Errorf("agy acp initialize: %w", err)
	}

	addDirs := make([]string, 0, len(s.cfg.ReadOnlySkillDirs)+len(s.cfg.ExtraWriteDirs))
	for _, d := range s.cfg.ReadOnlySkillDirs {
		if strings.TrimSpace(d) != "" {
			addDirs = append(addDirs, d)
		}
	}
	for _, d := range s.cfg.writeDirs() {
		if strings.TrimSpace(d) != "" {
			addDirs = append(addDirs, d)
		}
	}

	mcpServers := buildAgyMCPServers(s.cfg.CoordinationMCP, s.cfg.ExternalMCPs)

	cwd := s.cfg.Cwd
	if strings.TrimSpace(cwd) == "" {
		cwd, _ = os.Getwd()
	}

	var sid string
	if strings.TrimSpace(s.cfg.ResumeProviderSessionID) != "" {
		sid = strings.TrimSpace(s.cfg.ResumeProviderSessionID)
		loadParams := map[string]any{
			"sessionId":             sid,
			"cwd":                   cwd,
			"additionalDirectories": addDirs,
			"mcpServers":            mcpServers,
		}
		var loadRes struct {
			SessionID string `json:"sessionId"`
		}
		if err := s.callRPC(ctx, "session/load", loadParams, &loadRes); err != nil {
			var rErr *rpcError
			if errors.As(err, &rErr) && rErr.Code == -32601 {
				if err2 := s.callRPC(ctx, "session/resume", loadParams, &loadRes); err2 != nil {
					return fmt.Errorf("agy acp session/resume: %w", err2)
				}
			} else {
				return fmt.Errorf("agy acp session/load: %w", err)
			}
		}
		if loadRes.SessionID != "" {
			sid = loadRes.SessionID
		}
	} else {
		newParams := map[string]any{
			"cwd":                   cwd,
			"additionalDirectories": addDirs,
			"mcpServers":            mcpServers,
		}
		sysAppend := strings.TrimSpace(s.cfg.SystemPromptAppend)
		if strings.TrimSpace(s.cfg.BootstrapBrief) != "" {
			if sysAppend != "" {
				sysAppend = sysAppend + "\n\n" + strings.TrimSpace(s.cfg.BootstrapBrief)
			} else {
				sysAppend = strings.TrimSpace(s.cfg.BootstrapBrief)
			}
		}
		if sysAppend != "" {
			newParams["_meta"] = map[string]any{
				"antigravity": map[string]any{
					"systemPrompt": map[string]any{
						"append": sysAppend,
					},
				},
			}
		}

		var newRes struct {
			SessionID string `json:"sessionId"`
		}
		if err := s.callRPC(ctx, "session/new", newParams, &newRes); err != nil {
			return fmt.Errorf("agy acp session/new: %w", err)
		}
		if strings.TrimSpace(newRes.SessionID) == "" {
			return fmt.Errorf("agy acp session/new returned empty sessionId")
		}
		sid = newRes.SessionID
	}

	s.setProviderSessionID(sid)

	// CRITICAL (AGY_PROTOCOL_SPIKE.md §5.5): ALWAYS apply session/set_model and session/set_mode
	// after BOTH session/new AND session/load, because session/load resets model & mode to defaults!
	if err := s.SetModel(ctx, s.cfg.Model, s.cfg.Effort); err != nil {
		return err
	}
	modeID := s.effectiveACPMode()
	if err := s.callRPC(ctx, "session/set_mode", map[string]any{
		"sessionId": sid,
		"modeId":    modeID,
	}, nil); err != nil {
		return fmt.Errorf("agy acp session/set_mode(%s): %w", modeID, err)
	}

	return nil
}

func buildAgyMCPServers(coord *MCPClientConfig, externals []ExternalMCPServer) []map[string]any {
	mcpServers := make([]map[string]any, 0, 1+len(externals))
	coordName := "harness"
	if coord != nil && strings.TrimSpace(coord.EndpointURL) != "" {
		if strings.TrimSpace(coord.ServerName) != "" {
			coordName = strings.TrimSpace(coord.ServerName)
		}
		headers := []map[string]string{}
		if coord.BearerToken != "" {
			headers = append(headers, map[string]string{
				"name":  "Authorization",
				"value": "Bearer " + coord.BearerToken,
			})
		}
		mcpServers = append(mcpServers, map[string]any{
			"type":    "http",
			"name":    coordName,
			"url":     strings.TrimSpace(coord.EndpointURL),
			"headers": headers,
		})
	}

	for _, ext := range externals {
		name := strings.TrimSpace(ext.Name)
		if name == "" || strings.EqualFold(name, "harness") || strings.EqualFold(name, coordName) {
			continue
		}
		typ := strings.ToLower(strings.TrimSpace(ext.Type))
		urlStr := strings.TrimSpace(ext.URL)
		cmdStr := strings.TrimSpace(ext.Command)
		isHTTP := typ == "http" || (typ == "" && urlStr != "" && cmdStr == "")

		if isHTTP && urlStr != "" {
			headers := []map[string]string{}
			if len(ext.Headers) > 0 {
				hKeys := make([]string, 0, len(ext.Headers))
				for k := range ext.Headers {
					if strings.TrimSpace(k) != "" {
						hKeys = append(hKeys, k)
					}
				}
				sort.Strings(hKeys)
				for _, k := range hKeys {
					headers = append(headers, map[string]string{
						"name":  strings.TrimSpace(k),
						"value": ext.Headers[k],
					})
				}
			}
			mcpServers = append(mcpServers, map[string]any{
				"type":    "http",
				"name":    name,
				"url":     urlStr,
				"headers": headers,
			})
			continue
		}

		if cmdStr != "" {
			args := []string{}
			if len(ext.Args) > 0 {
				args = append(args, ext.Args...)
			}
			env := []map[string]string{}
			if len(ext.Env) > 0 {
				eKeys := make([]string, 0, len(ext.Env))
				for k := range ext.Env {
					if strings.TrimSpace(k) != "" {
						eKeys = append(eKeys, k)
					}
				}
				sort.Strings(eKeys)
				for _, k := range eKeys {
					env = append(env, map[string]string{
						"name":  strings.TrimSpace(k),
						"value": ext.Env[k],
					})
				}
			}
			mcpServers = append(mcpServers, map[string]any{
				"name":    name,
				"command": cmdStr,
				"args":    args,
				"env":     env,
			})
		}
	}
	return mcpServers
}

func (s *agySession) isAttachedExternalMCP(serverName string) bool {
	serverName = strings.TrimSpace(serverName)
	if serverName == "" {
		return false
	}
	for _, m := range s.cfg.ExternalMCPs {
		if strings.EqualFold(strings.TrimSpace(m.Name), serverName) {
			return true
		}
	}
	return false
}

func effectiveACPModeFor(autonomy AutonomyMode) string {
	switch NormalizeAutonomyMode(string(autonomy)) {
	case AutonomySupervised:
		return "default"
	case AutonomyFullAuto, AutonomyWorkspaceAuto, "":
		return "auto"
	default:
		return "default"
	}
}

func (s *agySession) getAutonomy() AutonomyMode {
	s.sessionMu.RLock()
	defer s.sessionMu.RUnlock()
	return NormalizeAutonomyMode(string(s.cfg.Autonomy))
}

func (s *agySession) effectiveACPMode() string {
	return effectiveACPModeFor(s.getAutonomy())
}

// SetAutonomy updates the autonomy mode on a live ACP session.
// When ACP mode changes, session/set_mode completes BEFORE committing local autonomy
// or unblocking pending interactive permissions so the CLI never resumes in a stale mode.
func (s *agySession) SetAutonomy(ctx context.Context, mode AutonomyMode) error {
	norm := NormalizeAutonomyMode(string(mode))
	if norm == "" {
		norm = AutonomyWorkspaceAuto
	}

	s.autonomyMu.Lock()
	defer s.autonomyMu.Unlock()

	s.sessionMu.RLock()
	prevACPMode := effectiveACPModeFor(s.cfg.Autonomy)
	sid := s.sessionID
	s.sessionMu.RUnlock()

	if sid == "" {
		return fmt.Errorf("session not initialized")
	}

	nextACPMode := effectiveACPModeFor(norm)
	if prevACPMode != nextACPMode {
		if err := s.callRPC(ctx, "session/set_mode", map[string]any{
			"sessionId": sid,
			"modeId":    nextACPMode,
		}, nil); err != nil {
			return fmt.Errorf("agy acp session/set_mode(%s): %w", nextACPMode, err)
		}
	}

	s.sessionMu.Lock()
	s.cfg.Autonomy = norm
	s.sessionMu.Unlock()

	if norm == AutonomyFullAuto {
		s.permMu.Lock()
		for _, ch := range s.pendingPerm {
			select {
			case ch <- true:
			default:
			}
		}
		s.permMu.Unlock()
	}

	return nil
}

// SetModel updates the model and effort on a live ACP session via session/set_model.
func (s *agySession) SetModel(ctx context.Context, model, effort string) error {
	sid := s.ProviderSessionID()
	if sid == "" {
		return fmt.Errorf("session not initialized")
	}
	normalized := NormalizeAgyModel(model, effort)
	if err := s.callRPC(ctx, "session/set_model", map[string]any{
		"sessionId": sid,
		"modelId":   normalized,
	}, nil); err != nil {
		return fmt.Errorf("agy acp session/set_model(%s): %w", normalized, err)
	}
	return nil
}

type acpUsage struct {
	InputTokens       int64 `json:"inputTokens"`
	OutputTokens      int64 `json:"outputTokens"`
	CachedReadTokens  int64 `json:"cachedReadTokens"`
	CachedWriteTokens int64 `json:"cachedWriteTokens"`
	ThoughtTokens     int64 `json:"thoughtTokens"`
	TotalTokens       int64 `json:"totalTokens"`
}

func (u acpUsage) normalized() *TokenUsage {
	// ACP normally reports fresh input. Some versions already include the cache.
	input := u.InputTokens
	cached := u.CachedReadTokens + u.CachedWriteTokens
	inclusive := input >= cached && u.TotalTokens > 0 &&
		(input+u.OutputTokens == u.TotalTokens || input+u.OutputTokens+u.ThoughtTokens == u.TotalTokens)
	if !inclusive {
		input += cached
	}
	// Some ACP responses count thoughts separately in the reported total.
	output := max(u.OutputTokens, u.TotalTokens-input)
	return &TokenUsage{
		InputTokens: input, OutputTokens: output,
		CachedReadTokens: u.CachedReadTokens, CachedWriteTokens: u.CachedWriteTokens,
		ThoughtTokens: u.ThoughtTokens, TotalTokens: input + output,
	}
}

type acpPromptResponse struct {
	StopReason string    `json:"stopReason"`
	Usage      *acpUsage `json:"usage,omitempty"`
}

// PromptTurn executes a turn via `session/prompt`, streaming updates and intercepting permissions.
func (s *agySession) PromptTurn(ctx context.Context, prompt string, handler StreamHandler) (TurnResult, error) {
	s.promptMu.Lock()
	defer s.promptMu.Unlock()

	sid := s.ProviderSessionID()
	if sid == "" {
		return TurnResult{}, fmt.Errorf("session not initialized")
	}

	start := time.Now()
	ts := &activeTurnState{
		ctx:           ctx,
		handler:       handler,
		done:          make(chan struct{}),
		seenToolCalls: make(map[string]bool),
	}

	s.turnMu.Lock()
	s.activeTurn = ts
	s.turnMu.Unlock()

	defer func() {
		s.turnMu.Lock()
		if s.activeTurn == ts {
			s.activeTurn = nil
		}
		s.turnMu.Unlock()
		close(ts.done)
	}()

	params := map[string]any{
		"sessionId": sid,
		"prompt": []map[string]string{
			{"type": "text", "text": prompt},
		},
	}

	var resp acpPromptResponse
	callErr := s.callRPC(ctx, "session/prompt", params, &resp)
	if errors.Is(callErr, context.Canceled) || errors.Is(callErr, context.DeadlineExceeded) {
		// Only an external caller can wait for activeTurn to clear. This
		// goroutine owns it until the deferred cleanup above.
		if err := s.notifyRPC("session/cancel", map[string]string{"sessionId": sid}); err != nil {
			callErr = errors.Join(callErr, err)
		}
	}

	s.turnMu.Lock()
	toolCalls := ts.toolCallsCount
	finalText := ts.textBuilder.String()
	usage := ts.lastUsage
	s.turnMu.Unlock()

	if resp.Usage != nil {
		usage = resp.Usage.normalized()
	}

	res := TurnResult{
		ProviderSessionID: sid,
		StopReason:        resp.StopReason,
		ToolCallsCount:    toolCalls,
		DurationMs:        time.Since(start).Milliseconds(),
		Text:              finalText,
		Usage:             usage,
	}

	if callErr != nil {
		return res, callErr
	}

	if handler != nil {
		handler(StreamEvent{
			Type:  StreamTurnCompleted,
			Text:  finalText,
			Usage: usage,
		})
	}
	return res, nil
}

type acpSessionUpdateParams struct {
	SessionID string `json:"sessionId"`
	Update    struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Title         string          `json:"title,omitempty"`
		MessageID     string          `json:"messageId,omitempty"`
		Content        rawJSONSlice    `json:"content,omitempty"`
		RawOutput      rawJSONSlice    `json:"rawOutput,omitempty"`
		RawOutputSnake rawJSONSlice    `json:"raw_output,omitempty"`
		ToolCallID     string          `json:"toolCallId,omitempty"`
		Name          string          `json:"name,omitempty"`
		Status        string          `json:"status,omitempty"`
		Kind          string          `json:"kind,omitempty"`
		Args          json.RawMessage `json:"args,omitempty"`
		Used          int64           `json:"used,omitempty"`
		Size          int64           `json:"size,omitempty"`
		Meta          *struct {
			Antigravity *struct {
				TurnUsage *acpUsage `json:"turnUsage,omitempty"`
			} `json:"antigravity,omitempty"`
		} `json:"_meta,omitempty"`
	} `json:"update"`
}

// fastExtractTextField parses flat JSON objects with simple unescaped string fields
// (e.g. {"type":"text","text":"..."}) without reflection or a nested json.Unmarshal.
// Any escape sequence, nested value, duplicate "text" key, or invalid UTF-8 falls back to encoding/json.
func fastExtractTextField(trimmed []byte) (string, bool) {
	n := len(trimmed)
	if n < 2 || trimmed[0] != '{' || trimmed[n-1] != '}' {
		return "", false
	}
	i := 1
	skipWS := func() {
		for i < n {
			switch trimmed[i] {
			case ' ', '\t', '\n', '\r':
				i++
			default:
				return
			}
		}
	}
	scanSimpleString := func() ([]byte, bool) {
		if i >= n || trimmed[i] != '"' {
			return nil, false
		}
		i++
		start := i
		for i < n {
			c := trimmed[i]
			if c == '"' {
				res := trimmed[start:i]
				i++
				return res, true
			}
			if c == '\\' || c < 0x20 {
				return nil, false
			}
			i++
		}
		return nil, false
	}

	skipWS()
	if i < n && trimmed[i] == '}' {
		i++
		skipWS()
		return "", i == n
	}

	var textBytes []byte
	foundText := false
	for {
		key, ok := scanSimpleString()
		if !ok {
			return "", false
		}
		skipWS()
		if i >= n || trimmed[i] != ':' {
			return "", false
		}
		i++
		skipWS()
		val, ok := scanSimpleString()
		if !ok {
			return "", false
		}
		if string(key) == "text" {
			if foundText {
				return "", false
			}
			foundText = true
			textBytes = val
		}
		skipWS()
		if i >= n {
			return "", false
		}
		if trimmed[i] == ',' {
			i++
			skipWS()
			continue
		}
		if trimmed[i] == '}' {
			i++
			skipWS()
			if i != n {
				return "", false
			}
			if !foundText {
				return "", true
			}
			if !utf8.Valid(textBytes) {
				return "", false
			}
			return string(textBytes), true
		}
		return "", false
	}
}

func extractACPTextContent(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	switch trimmed[0] {
	case '{':
		if txt, ok := fastExtractTextField(trimmed); ok {
			return txt
		}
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
		if len(trimmed) >= 2 && trimmed[len(trimmed)-1] == '"' {
			inner := trimmed[1 : len(trimmed)-1]
			simple := true
			for _, c := range inner {
				if c == '\\' || c == '"' || c < 0x20 {
					simple = false
					break
				}
			}
			if simple && utf8.Valid(inner) {
				return string(inner)
			}
		}
		var str string
		if err := json.Unmarshal(trimmed, &str); err == nil {
			return str
		}
	}
	return ""
}

func (s *agySession) handleSessionUpdate(rawParams json.RawMessage) {
	var p acpSessionUpdateParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return
	}
	s.applySessionUpdate(&p)
}

func (s *agySession) applySessionUpdate(p *acpSessionUpdateParams) {
	s.turnMu.Lock()
	ts := s.activeTurn
	if ts == nil {
		s.turnMu.Unlock()
		return
	}
	handler := ts.handler

	var ev *StreamEvent
	switch p.Update.SessionUpdate {
	case "session_info_update":
		if p.Update.Title != "" {
			ev = &StreamEvent{
				Type:  StreamSessionInfo,
				Title: p.Update.Title,
			}
		}

	case "agent_thought_chunk":
		txt := extractACPTextContent(p.Update.Content)
		if txt != "" {
			ev = &StreamEvent{
				Type:      StreamThoughtDelta,
				Text:      txt,
				MessageID: p.Update.MessageID,
			}
		}

	case "agent_message_chunk":
		txt := extractACPTextContent(p.Update.Content)
		if txt != "" {
			ts.textBuilder.WriteString(txt)
			ev = &StreamEvent{
				Type:      StreamTextDelta,
				Text:      txt,
				MessageID: p.Update.MessageID,
			}
		}

	case "tool_call":
		tcID := p.Update.ToolCallID
		if tcID == "" {
			tcID = fmt.Sprintf("anon_%d", ts.toolCallsCount+1)
		}
		if !ts.seenToolCalls[tcID] {
			ts.seenToolCalls[tcID] = true
			ts.toolCallsCount++
		}
		rawOut := p.Update.RawOutput
		if len(rawOut) == 0 {
			rawOut = p.Update.RawOutputSnake
		}
		ev = &StreamEvent{
			Type:       StreamToolCall,
			ToolCallID: p.Update.ToolCallID,
			ToolName:   p.Update.Name,
			ToolStatus: p.Update.Status,
			ToolKind:   p.Update.Kind,
			Title:      p.Update.Title,
			ToolArgs:   p.Update.Args,
			ToolResult: extractAgyToolResult(p.Update.Content, rawOut, p.Update.Status),
		}

	case "tool_call_update":
		rawOut := p.Update.RawOutput
		if len(rawOut) == 0 {
			rawOut = p.Update.RawOutputSnake
		}
		ev = &StreamEvent{
			Type:       StreamToolCallUpdate,
			ToolCallID: p.Update.ToolCallID,
			ToolName:   p.Update.Name,
			ToolStatus: p.Update.Status,
			ToolKind:   p.Update.Kind,
			Title:      p.Update.Title,
			ToolArgs:   p.Update.Args,
			ToolResult: extractAgyToolResult(p.Update.Content, rawOut, p.Update.Status),
		}

	case "usage_update":
		var u *TokenUsage
		if p.Update.Meta != nil && p.Update.Meta.Antigravity != nil && p.Update.Meta.Antigravity.TurnUsage != nil {
			u = p.Update.Meta.Antigravity.TurnUsage.normalized()
			ts.lastUsage = u
		}
		ev = &StreamEvent{
			Type:        StreamUsageUpdate,
			ContextUsed: p.Update.Used,
			ContextSize: p.Update.Size,
			Usage:       u,
		}
	}
	s.turnMu.Unlock()

	if ev != nil && handler != nil {
		handler(*ev)
	}
}

type acpPermissionParams struct {
	SessionID string `json:"sessionId"`
	ToolCall  struct {
		ToolCallID string          `json:"toolCallId"`
		Name       string          `json:"name"`
		Args       json.RawMessage `json:"args"`
		Status     string          `json:"status"`
		Kind       string          `json:"kind"`
		Title      string          `json:"title"`
	} `json:"toolCall"`
	Options []struct {
		OptionID string `json:"optionId"`
		Name     string `json:"name"`
		Kind     string `json:"kind"`
	} `json:"options"`
}

func (s *agySession) handleServerRequest(msg rpcMessage) {
	if msg.Method != "session/request_permission" {
		// Standard JSON-RPC -32601 Method not found, preserving exact raw ID.
		_ = s.sendRawJSON(rpcMessage{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Error: &rpcError{
				Code:    -32601,
				Message: "Method not found",
			},
		})
		return
	}

	var p acpPermissionParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		_ = s.replyPermission(msg.ID, "deny")
		return
	}

	allowOptID, denyOptID := "allow", "deny"
	for _, opt := range p.Options {
		if opt.OptionID == "allow" || strings.HasPrefix(opt.Kind, "allow") {
			allowOptID = opt.OptionID
			break
		}
	}
	for _, opt := range p.Options {
		if opt.OptionID == "deny" || strings.HasPrefix(opt.Kind, "reject") || strings.HasPrefix(opt.Kind, "deny") {
			denyOptID = opt.OptionID
			break
		}
	}

	decision, immediate := s.evaluatePermissionPolicy(p)
	if immediate {
		if decision {
			_ = s.replyPermission(msg.ID, allowOptID)
		} else {
			_ = s.replyPermission(msg.ID, denyOptID)
		}
		return
	}

	// Interactive approval required (`supervised` or non-unattended external prompt in `workspace-auto`).
	var reqIDStr string
	if err := json.Unmarshal(msg.ID, &reqIDStr); err != nil || reqIDStr == "" {
		reqIDStr = strings.Trim(string(msg.ID), `" `)
	}

	permReq := PermissionRequest{
		RequestID:  reqIDStr,
		SessionID:  p.SessionID,
		ToolCallID: p.ToolCall.ToolCallID,
		ToolName:   p.ToolCall.Name,
		Kind:       p.ToolCall.Kind,
		Title:      p.ToolCall.Title,
		Args:       p.ToolCall.Args,
	}

	waitCh := make(chan bool, 1)
	s.permMu.Lock()
	// Re-check after acquiring permMu so a concurrent SetAutonomy(FullAuto) cannot
	// finish draining pendingPerm right before we register waitCh.
	if s.getAutonomy() == AutonomyFullAuto {
		s.permMu.Unlock()
		_ = s.replyPermission(msg.ID, allowOptID)
		return
	}
	s.pendingPerm[reqIDStr] = waitCh
	s.permMu.Unlock()

	defer func() {
		s.permMu.Lock()
		delete(s.pendingPerm, reqIDStr)
		s.permMu.Unlock()
	}()

	s.turnMu.Lock()
	ts := s.activeTurn
	var turnCtx context.Context
	var handler StreamHandler
	if ts != nil {
		turnCtx = ts.ctx
		handler = ts.handler
	}
	s.turnMu.Unlock()
	if turnCtx == nil {
		turnCtx = context.Background()
	}

	if handler != nil {
		handler(StreamEvent{
			Type:       StreamPermissionRequested,
			Permission: &permReq,
		})
	}
	if s.cfg.OnPermissionRequest != nil {
		s.cfg.OnPermissionRequest(turnCtx, permReq)
	}

	allowed := false
	select {
	case allowed = <-waitCh:
	case <-turnCtx.Done():
		allowed = false
	case <-s.readerDone:
		return
	}

	if s.cfg.OnPermissionResolved != nil {
		s.cfg.OnPermissionResolved(reqIDStr, allowed)
	}
	if handler != nil {
		val := allowed
		handler(StreamEvent{
			Type:              StreamPermissionResolved,
			Permission:        &permReq,
			PermissionAllowed: &val,
		})
	}

	if allowed {
		_ = s.replyPermission(msg.ID, allowOptID)
	} else {
		_ = s.replyPermission(msg.ID, denyOptID)
	}
}

func (s *agySession) evaluatePermissionPolicy(p acpPermissionParams) (allow bool, immediate bool) {
	toolName := p.ToolCall.Name

	// 1. Always auto-allow calls to our own coordination MCP server ("harness"),
	// and auto-allow explicitly attached external MCP servers when Autonomy != AutonomySupervised.
	if toolName == "call_mcp_tool" {
		var mcpArgs struct {
			ServerName  string `json:"ServerName"`
			ServerAlt   string `json:"serverName"`
			ServerSnake string `json:"server_name"`
		}
		if err := json.Unmarshal(p.ToolCall.Args, &mcpArgs); err == nil {
			srv := mcpArgs.ServerName
			if srv == "" {
				srv = mcpArgs.ServerAlt
			}
			if srv == "" {
				srv = mcpArgs.ServerSnake
			}
			expectedSrv := "harness"
			if s.cfg.CoordinationMCP != nil && s.cfg.CoordinationMCP.ServerName != "" {
				expectedSrv = s.cfg.CoordinationMCP.ServerName
			}
			if strings.EqualFold(srv, expectedSrv) {
				return true, true
			}
			if s.getAutonomy() != AutonomySupervised && s.isAttachedExternalMCP(srv) {
				return true, true
			}
		}
	}

	// 2. Always auto-deny built-in CLI subagent spawning inside Team Runs.
	forbidSubagents := s.cfg.DisableBuiltinSubagents || (s.cfg.RunID != "" && s.cfg.CoordinationMCP != nil)
	if forbidSubagents && forbiddenSubagentTools[toolName] {
		return false, true
	}

	// 3. Autonomy mode policy (§5.7 AGY_PROTOCOL_SPIKE.md).
	switch s.getAutonomy() {
	case AutonomyFullAuto:
		return true, true

	case AutonomyWorkspaceAuto, "":
		if s.cfg.Unattended {
			// Overnight unattended mode: immediately deny any unexpected external permission prompt!
			return false, true
		}
		return false, false

	case AutonomySupervised:
		if s.cfg.Unattended {
			return false, true
		}
		return false, false

	default:
		if s.cfg.Unattended {
			return false, true
		}
		return false, false
	}
}

func (s *agySession) replyPermission(rawID json.RawMessage, optionID string) error {
	// Echo rawID byte-for-byte so string IDs like `"id": "1"` match agy's pending promise!
	return s.sendRawJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      rawID,
		"result": map[string]any{
			"outcome": map[string]any{
				"outcome":  "selected",
				"optionId": optionID,
			},
		},
	})
}

// ResolvePermission resolves a pending interactive permission prompt.
func (s *agySession) ResolvePermission(_ context.Context, requestID string, allow bool) error {
	s.permMu.Lock()
	ch, ok := s.pendingPerm[requestID]
	s.permMu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrPermissionNotFound, requestID)
	}
	select {
	case ch <- allow:
	default:
	}
	return nil
}

// CancelTurn sends `session/cancel` and terminates the process group if it does not stop within grace period.
func (s *agySession) CancelTurn(ctx context.Context) error {
	sid := s.ProviderSessionID()
	if sid != "" {
		_ = s.notifyRPC("session/cancel", map[string]any{"sessionId": sid})
	}

	grace := s.adapter.cfg.CancelGracePeriod
	if grace <= 0 {
		grace = 3 * time.Second
	}

	s.turnMu.Lock()
	ts := s.activeTurn
	var turnDone <-chan struct{}
	if ts != nil {
		turnDone = ts.done
	}
	s.turnMu.Unlock()
	if ts == nil {
		return nil
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	timer := time.NewTimer(grace)
	defer timer.Stop()

	if turnDone != nil {
		select {
		case <-turnDone:
			return nil
		case <-s.waitDone:
			return nil
		case <-ctxDone:
			return ctx.Err()
		case <-timer.C:
		}
	} else {
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			s.turnMu.Lock()
			busy := s.activeTurn != nil
			s.turnMu.Unlock()
			if !busy {
				return nil
			}
			select {
			case <-s.waitDone:
				return nil
			case <-ctxDone:
				return ctx.Err()
			case <-timer.C:
				goto checkBusy
			case <-ticker.C:
			}
		}
	}

checkBusy:
	s.turnMu.Lock()
	stillBusy := s.activeTurn != nil
	s.turnMu.Unlock()
	if stillBusy {
		return s.Close()
	}
	return nil
}

// Close cleanly shuts down the `agy acp` process group (`SIGTERM -> 3s -> SIGKILL` to `-pgid`).
func (s *agySession) Close() error {
	s.closeOnce.Do(func() {
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
		if s.ctrlWrite != nil {
			_ = s.ctrlWrite.Close()
		}
		terminateProcessGroup(s.cmd, s.waitDone, s.adapter.cfg.KillGracePeriod)
	})
	return nil
}

type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	total := len(p)
	if l.max > 0 && l.buf.Len()+len(p) > l.max {
		avail := l.max - l.buf.Len()
		if avail > 0 {
			_, _ = l.buf.Write(p[:avail])
		}
		return total, nil
	}
	return l.buf.Write(p)
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}
