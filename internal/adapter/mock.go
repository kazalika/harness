package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MockTurnInput gives a scripted MockAdapter handler full visibility and helpers for a turn.
type MockTurnInput struct {
	SessionID       string
	Config          SessionConfig
	TurnIndex       int // 1-based turn index within this AgentSession instance
	AgentTurnIndex  int // 1-based cumulative turn index for this AgentID across session resets/hibernations
	Model           string
	Effort          string
	Prompt          string
	Emit            StreamHandler
	RequestApproval func(ctx context.Context, toolName, title string, args any) (bool, error)
	CallMCP         func(ctx context.Context, toolName string, args any) (text string, isError bool, err error)
}

// MockTurnOutput describes the deterministic output emitted by a scripted MockAdapter turn.
type MockTurnOutput struct {
	SessionTitle string
	Thought      string
	Text         string
	ToolCalls    []string
	StopReason   string
	Usage        *TokenUsage
}

// MockTurnFunc is a deterministic 0-token turn handler for tests.
type MockTurnFunc func(ctx context.Context, in MockTurnInput) (MockTurnOutput, error)

// SessionStartRecord logs every StartSession call for hibernation / hydration assertions.
type SessionStartRecord struct {
	RunID                   string
	AgentID                 string
	Model                   string
	Effort                  string
	Autonomy                AutonomyMode
	WorkspaceAccess         string
	ResumeProviderSessionID string
	AssignedSessionID       string
	BootstrapBrief          string
	SystemPromptAppend      string
	Cwd                     string
	ExternalMCPs            []ExternalMCPServer
}

// MockAdapter implements BackendAdapter deterministically in-memory for 0-token unit and E2E tests.
type MockAdapter struct {
	mu            sync.Mutex
	name          string
	agentScripts  map[string]MockTurnFunc
	defaultScript MockTurnFunc
	agentTurns    map[string]int
	quota         *QuotaSnapshot
	starts        []SessionStartRecord

	activeCount int32
	peakActive  int32
	seq         atomic.Int64
	httpClient  *http.Client
}

// NewMockAdapter creates a deterministic MockAdapter (name defaults to "mock").
func NewMockAdapter(defaultScript MockTurnFunc) *MockAdapter {
	return NewNamedMockAdapter("mock", defaultScript)
}

// NewNamedMockAdapter creates a MockAdapter with a custom backend name (useful for testing cross-backend hydration).
func NewNamedMockAdapter(name string, defaultScript MockTurnFunc) *MockAdapter {
	if strings.TrimSpace(name) == "" {
		name = "mock"
	}
	if defaultScript == nil {
		defaultScript = func(_ context.Context, in MockTurnInput) (MockTurnOutput, error) {
			return MockTurnOutput{
				Text:       fmt.Sprintf("mock-ok (%s/%s)", in.AgentIDOrDefault(), in.Model),
				StopReason: "end_turn",
				Usage: &TokenUsage{
					InputTokens:  100,
					OutputTokens: 25,
					TotalTokens:  125,
				},
			}, nil
		}
	}
	return &MockAdapter{
		name:          name,
		agentScripts:  make(map[string]MockTurnFunc),
		defaultScript: defaultScript,
		agentTurns:    make(map[string]int),
		httpClient:    &http.Client{Timeout: 15 * time.Second},
	}
}

func (in MockTurnInput) AgentIDOrDefault() string {
	if in.Config.AgentID != "" {
		return in.Config.AgentID
	}
	return "chat"
}

func (m *MockAdapter) Name() string {
	return m.name
}

// SetAgentScript binds a scripted handler to a specific AgentID.
func (m *MockAdapter) SetAgentScript(agentID string, fn MockTurnFunc) {
	m.mu.Lock()
	m.agentScripts[agentID] = fn
	m.mu.Unlock()
}

// SetDefaultScript sets the fallback handler when no per-agent handler matches.
func (m *MockAdapter) SetDefaultScript(fn MockTurnFunc) {
	m.mu.Lock()
	m.defaultScript = fn
	m.mu.Unlock()
}

// SetQuota configures the QuotaSnapshot returned by QueryQuota.
func (m *MockAdapter) SetQuota(snap *QuotaSnapshot) {
	m.mu.Lock()
	m.quota = snap
	m.mu.Unlock()
}

// ActiveSessions returns the current number of unclosed MockAdapter sessions.
func (m *MockAdapter) ActiveSessions() int {
	return int(atomic.LoadInt32(&m.activeCount))
}

// PeakActiveSessions returns the high-water mark of concurrently alive sessions.
func (m *MockAdapter) PeakActiveSessions() int {
	return int(atomic.LoadInt32(&m.peakActive))
}

// StartRecords returns a copy of all StartSession invocations observed by this adapter.
func (m *MockAdapter) StartRecords() []SessionStartRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SessionStartRecord, len(m.starts))
	copy(out, m.starts)
	return out
}

func (m *MockAdapter) Doctor(_ context.Context) (BackendHealth, error) {
	return BackendHealth{
		Backend:       m.name,
		Ready:         true,
		BinaryPath:    "in-memory-mock",
		Version:       "mock-v2.0",
		Authenticated: true,
		Message:       "deterministic 0-token mock backend ready",
	}, nil
}

func (m *MockAdapter) ListModels(_ context.Context) ([]ModelInfo, error) {
	return []ModelInfo{
		{ID: "mock-fast", DisplayName: "Mock Fast", Backend: m.name, AllowedEfforts: []string{"low", "medium", "high"}},
		{ID: "mock-frontier", DisplayName: "Mock Frontier", Backend: m.name, AllowedEfforts: []string{"low", "medium", "high"}},
	}, nil
}

func (m *MockAdapter) QueryQuota(_ context.Context) (*QuotaSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.quota == nil {
		return &QuotaSnapshot{
			Backend:   m.name,
			FetchedAt: time.Now().UTC(),
			Groups: []QuotaGroup{
				{
					Name: "Mock Group",
					Buckets: []QuotaBucket{
						{ID: "gemini-5h", Name: "5h", Window: "5h", RemainingFraction: 1.0, RemainingPct: 100.0},
						{ID: "gemini-weekly", Name: "weekly", Window: "weekly", RemainingFraction: 1.0, RemainingPct: 100.0},
					},
				},
			},
		}, nil
	}
	cp := *m.quota
	return &cp, nil
}

func (m *MockAdapter) StartSession(_ context.Context, cfg SessionConfig) (AgentSession, error) {
	cfg.Autonomy = NormalizeAutonomyMode(string(cfg.Autonomy))
	sid := strings.TrimSpace(cfg.ResumeProviderSessionID)
	if sid == "" {
		sid = fmt.Sprintf("%s_sess_%d", m.name, m.seq.Add(1))
	}

	cur := atomic.AddInt32(&m.activeCount, 1)
	for {
		peak := atomic.LoadInt32(&m.peakActive)
		if cur <= peak || atomic.CompareAndSwapInt32(&m.peakActive, peak, cur) {
			break
		}
	}

	var extCopy []ExternalMCPServer
	if len(cfg.ExternalMCPs) > 0 {
		extCopy = make([]ExternalMCPServer, len(cfg.ExternalMCPs))
		for i, ext := range cfg.ExternalMCPs {
			cp := ext
			cp.Args = append([]string(nil), ext.Args...)
			if ext.Env != nil {
				cp.Env = make(map[string]string, len(ext.Env))
				for k, v := range ext.Env {
					cp.Env[k] = v
				}
			}
			if ext.Headers != nil {
				cp.Headers = make(map[string]string, len(ext.Headers))
				for k, v := range ext.Headers {
					cp.Headers[k] = v
				}
			}
			extCopy[i] = cp
		}
	}

	m.mu.Lock()
	m.starts = append(m.starts, SessionStartRecord{
		RunID:                   cfg.RunID,
		AgentID:                 cfg.AgentID,
		Model:                   cfg.Model,
		Effort:                  cfg.Effort,
		Autonomy:                cfg.Autonomy,
		WorkspaceAccess:         cfg.WorkspaceAccess,
		ResumeProviderSessionID: cfg.ResumeProviderSessionID,
		AssignedSessionID:       sid,
		BootstrapBrief:          cfg.BootstrapBrief,
		SystemPromptAppend:      cfg.SystemPromptAppend,
		Cwd:                     cfg.Cwd,
		ExternalMCPs:            extCopy,
	})
	m.mu.Unlock()

	return &mockSession{
		adapter:     m,
		cfg:         cfg,
		sessionID:   sid,
		model:       cfg.Model,
		effort:      cfg.Effort,
		pendingPerm: make(map[string]chan bool),
	}, nil
}

type mockSession struct {
	adapter   *MockAdapter
	cfg       SessionConfig
	sessionID string

	mu         sync.Mutex
	model      string
	effort     string
	turnIdx    int
	closed     bool
	cancelTurn context.CancelFunc

	permMu      sync.Mutex
	pendingPerm map[string]chan bool
	permSeq     atomic.Int64

	closeOnce sync.Once
}

func (s *mockSession) ProviderSessionID() string {
	return s.sessionID
}

func (s *mockSession) SetModel(_ context.Context, model, effort string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrSessionClosed
	}
	s.model = model
	s.effort = effort
	return nil
}

func (s *mockSession) SetAutonomy(_ context.Context, mode AutonomyMode) error {
	norm := NormalizeAutonomyMode(string(mode))
	if norm == "" {
		norm = AutonomyWorkspaceAuto
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	s.cfg.Autonomy = norm
	s.mu.Unlock()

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

func (s *mockSession) PromptTurn(ctx context.Context, prompt string, handler StreamHandler) (TurnResult, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return TurnResult{}, ErrSessionClosed
	}
	s.turnIdx++
	localTurn := s.turnIdx
	curModel := s.model
	curEffort := s.effort
	cfgSnap := s.cfg

	turnCtx, cancel := context.WithCancel(ctx)
	s.cancelTurn = cancel
	s.mu.Unlock()

	defer func() {
		cancel()
		s.mu.Lock()
		s.cancelTurn = nil
		s.mu.Unlock()
	}()

	s.adapter.mu.Lock()
	key := s.cfg.AgentID
	s.adapter.agentTurns[key]++
	globalTurn := s.adapter.agentTurns[key]
	script := s.adapter.agentScripts[key]
	if script == nil {
		script = s.adapter.defaultScript
	}
	s.adapter.mu.Unlock()

	start := time.Now()
	mcpCallCount := 0

	emit := func(ev StreamEvent) {
		if handler != nil {
			handler(ev)
		}
	}

	reqApproval := func(rCtx context.Context, toolName, title string, args any) (bool, error) {
		s.mu.Lock()
		curAutonomy := NormalizeAutonomyMode(string(s.cfg.Autonomy))
		unattended := s.cfg.Unattended
		onReq := s.cfg.OnPermissionRequest
		onRes := s.cfg.OnPermissionResolved
		s.mu.Unlock()

		if curAutonomy == AutonomyFullAuto {
			return true, nil
		}
		if unattended {
			return false, nil
		}
		reqID := fmt.Sprintf("perm_%d", s.permSeq.Add(1))
		rawArgs, _ := json.Marshal(args)
		permReq := PermissionRequest{
			RequestID:  reqID,
			SessionID:  s.sessionID,
			ToolCallID: "tc_" + reqID,
			ToolName:   toolName,
			Title:      title,
			Args:       rawArgs,
		}
		ch := make(chan bool, 1)
		s.permMu.Lock()
		s.pendingPerm[reqID] = ch
		s.permMu.Unlock()
		defer func() {
			s.permMu.Lock()
			delete(s.pendingPerm, reqID)
			s.permMu.Unlock()
		}()

		emit(StreamEvent{Type: StreamPermissionRequested, Permission: &permReq})
		if onReq != nil {
			onReq(rCtx, permReq)
		}

		var allowed bool
		select {
		case allowed = <-ch:
		case <-rCtx.Done():
			return false, rCtx.Err()
		}
		if onRes != nil {
			onRes(reqID, allowed)
		}
		val := allowed
		emit(StreamEvent{Type: StreamPermissionResolved, Permission: &permReq, PermissionAllowed: &val})
		return allowed, nil
	}

	callMCP := func(rCtx context.Context, toolName string, args any) (string, bool, error) {
		if s.cfg.CoordinationMCP == nil || s.cfg.CoordinationMCP.EndpointURL == "" {
			return "", true, fmt.Errorf("coordination MCP is not configured for this session")
		}
		mcpCallCount++
		tcID := fmt.Sprintf("mcp_tc_%d_%d", localTurn, mcpCallCount)
		rawArgs, _ := json.Marshal(map[string]any{
			"ServerName": "harness",
			"ToolName":   toolName,
			"Arguments":  args,
		})
		emit(StreamEvent{
			Type:       StreamToolCall,
			ToolCallID: tcID,
			ToolName:   "call_mcp_tool",
			ToolStatus: "running",
			ToolArgs:   rawArgs,
		})
		txt, isErr, err := CallHTTPMCPTool(rCtx, s.adapter.httpClient, s.cfg.CoordinationMCP.EndpointURL, s.cfg.CoordinationMCP.BearerToken, toolName, args)
		status := "completed"
		if err != nil || isErr {
			status = "failed"
		}
		emit(StreamEvent{
			Type:       StreamToolCallUpdate,
			ToolCallID: tcID,
			ToolName:   "call_mcp_tool",
			ToolStatus: status,
		})
		return txt, isErr, err
	}

	out, err := script(turnCtx, MockTurnInput{
		SessionID:       s.sessionID,
		Config:          cfgSnap,
		TurnIndex:       localTurn,
		AgentTurnIndex:  globalTurn,
		Model:           curModel,
		Effort:          curEffort,
		Prompt:          prompt,
		Emit:            emit,
		RequestApproval: reqApproval,
		CallMCP:         callMCP,
	})
	if err != nil {
		return TurnResult{
			ProviderSessionID: s.sessionID,
			StopReason:        "cancelled",
			ToolCallsCount:    mcpCallCount,
			DurationMs:        time.Since(start).Milliseconds(),
		}, err
	}

	if out.SessionTitle != "" {
		emit(StreamEvent{Type: StreamSessionInfo, Title: out.SessionTitle})
	}
	if out.Thought != "" {
		emit(StreamEvent{Type: StreamThoughtDelta, Text: out.Thought})
	}
	for i, tcName := range out.ToolCalls {
		tcID := fmt.Sprintf("mock_tc_%d_%d", localTurn, i+1)
		emit(StreamEvent{Type: StreamToolCall, ToolCallID: tcID, ToolName: tcName, ToolStatus: "completed"})
	}
	if out.Text != "" {
		emit(StreamEvent{Type: StreamTextDelta, Text: out.Text})
	}

	stopReason := out.StopReason
	if stopReason == "" {
		stopReason = "end_turn"
	}
	usage := out.Usage
	if usage == nil {
		usage = &TokenUsage{InputTokens: 80, OutputTokens: 20, TotalTokens: 100}
	}
	totalToolCalls := mcpCallCount + len(out.ToolCalls)
	emit(StreamEvent{Type: StreamTurnCompleted, Text: out.Text, Usage: usage})

	return TurnResult{
		ProviderSessionID: s.sessionID,
		StopReason:        stopReason,
		ToolCallsCount:    totalToolCalls,
		DurationMs:        time.Since(start).Milliseconds(),
		Text:              out.Text,
		Usage:             usage,
	}, nil
}

func (s *mockSession) ResolvePermission(_ context.Context, requestID string, allow bool) error {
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

func (s *mockSession) CancelTurn(_ context.Context) error {
	s.mu.Lock()
	cancel := s.cancelTurn
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (s *mockSession) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		cancel := s.cancelTurn
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		atomic.AddInt32(&s.adapter.activeCount, -1)
	})
	return nil
}

// CallHTTPMCPTool invokes tools/call on a Streamable HTTP /mcp endpoint using Bearer authentication.
func CallHTTPMCPTool(ctx context.Context, client *http.Client, endpointURL, bearerToken, toolName string, args any) (string, bool, error) {
	if client == nil {
		client = http.DefaultClient
	}
	if args == nil {
		args = map[string]any{}
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": args,
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", true, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return "", true, err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", true, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", true, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", true, fmt.Errorf("mcp HTTP status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var rpcResp struct {
		Result *struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *rpcError `json:"error"`
	}
	if err := json.Unmarshal(respBytes, &rpcResp); err != nil {
		return "", true, fmt.Errorf("decode mcp response: %w", err)
	}
	if rpcResp.Error != nil {
		return rpcResp.Error.Message, true, rpcResp.Error
	}
	if rpcResp.Result == nil {
		return "", false, nil
	}
	var sb strings.Builder
	for _, c := range rpcResp.Result.Content {
		sb.WriteString(c.Text)
	}
	return sb.String(), rpcResp.Result.IsError, nil
}
