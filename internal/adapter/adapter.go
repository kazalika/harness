package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"
)

var (
	ErrBackendUnavailable = errors.New("backend CLI unavailable")
	ErrSessionClosed      = errors.New("agent session is closed")
	ErrPermissionNotFound = errors.New("pending permission request not found")
)

// AutonomyMode controls tool permission approval policy.
type AutonomyMode string

const (
	AutonomySupervised    AutonomyMode = "supervised"
	AutonomyWorkspaceAuto AutonomyMode = "workspace-auto"
	AutonomyFullAuto      AutonomyMode = "full-auto"
)

// NormalizeAutonomyMode canonicalizes user-facing autonomy aliases ("full-access", "full-auto", etc.).
// Empty string returns "" so callers can distinguish unset/inherited modes.
func NormalizeAutonomyMode(raw string) AutonomyMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "full-access", "full-auto", "full", "yolo":
		return AutonomyFullAuto
	case "workspace-auto", "auto":
		return AutonomyWorkspaceAuto
	case "supervised", "interactive", "default":
		return AutonomySupervised
	default:
		return AutonomyMode(strings.ToLower(strings.TrimSpace(raw)))
	}
}

// IsValidAutonomyMode reports whether raw is empty (inherit) or a recognized autonomy level/alias.
func IsValidAutonomyMode(raw string) bool {
	switch NormalizeAutonomyMode(raw) {
	case "", AutonomySupervised, AutonomyWorkspaceAuto, AutonomyFullAuto:
		return true
	default:
		return false
	}
}

// BackendAdapter is the unified contract implemented by AgyAdapter, CodexAdapter, and MockAdapter (§5.1).
type BackendAdapter interface {
	Name() string // "agy", "codex", "claude", "mock"
	Doctor(ctx context.Context) (BackendHealth, error)
	ListModels(ctx context.Context) ([]ModelInfo, error)
	QueryQuota(ctx context.Context) (*QuotaSnapshot, error)
	StartSession(ctx context.Context, cfg SessionConfig) (AgentSession, error)
}

// AgentSession represents a running (or resumable) CLI session for a single agent or chat.
type AgentSession interface {
	ProviderSessionID() string
	PromptTurn(ctx context.Context, prompt string, handler StreamHandler) (TurnResult, error)
	SetModel(ctx context.Context, model, effort string) error
	SetAutonomy(ctx context.Context, mode AutonomyMode) error
	ResolvePermission(ctx context.Context, requestID string, allow bool) error
	CancelTurn(ctx context.Context) error
	Close() error
}

// MCPClientConfig configures the coordination MCP endpoint passed into a worker session.
type MCPClientConfig struct {
	ServerName  string `json:"server_name"`
	EndpointURL string `json:"endpoint_url"`
	BearerToken string `json:"bearer_token"`
}

// ExternalMCPServer configures an external stdio or Streamable HTTP MCP server attached to a session.
type ExternalMCPServer struct {
	Name    string            `json:"name"`
	Type    string            `json:"type,omitempty"` // "stdio" | "http" (inferred from Command vs URL if omitted)
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// PermissionRequest describes an interactive tool permission check requested by the CLI runtime.
type PermissionRequest struct {
	RequestID  string          `json:"request_id"`
	SessionID  string          `json:"session_id"`
	ToolCallID string          `json:"tool_call_id"`
	ToolName   string          `json:"tool_name"`
	Kind       string          `json:"kind,omitempty"`
	Title      string          `json:"title,omitempty"`
	Args       json.RawMessage `json:"args,omitempty"`
}

// SessionConfig configures StartSession on any BackendAdapter (§5.1).
type SessionConfig struct {
	RunID                   string
	AgentID                 string
	Cwd                     string
	ReadOnlySkillDirs       []string // Staged read-only (0555/0444) skill dirs for this agent
	AdditionalDirs          []string
	ExtraWriteDirs          []string          // Empty by default
	Env                     map[string]string // Includes required_env from local.env
	Model                   string
	Effort                  string
	Autonomy                AutonomyMode
	Unattended              bool
	WorkspaceAccess         string // "readonly" | "readwrite"
	DisableBuiltinSubagents bool   // True for Team Runs to forbid invoke_subagent / swarm
	IsolateGlobalMCP        bool   // Default true for Team Runs
	ResumeProviderSessionID string // When set, natively resumes existing provider session
	BootstrapBrief          string // Portable Context Hydration brief or initial context
	SystemPromptAppend      string // Persona + Team Topology Envelope + Allowed Skills Index
	CoordinationMCP         *MCPClientConfig
	ExternalMCPs            []ExternalMCPServer
	OnPermissionRequest     func(ctx context.Context, req PermissionRequest)
	OnPermissionResolved    func(requestID string, allowed bool)
}

// TokenUsage captures per-turn token metrics reported by the CLI backend.
type TokenUsage struct {
	// InputTokens includes both cached reads and writes.
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	CachedReadTokens  int64 `json:"cached_read_tokens,omitempty"`
	CachedWriteTokens int64 `json:"cached_write_tokens,omitempty"`
	ThoughtTokens     int64 `json:"thought_tokens,omitempty"`
	TotalTokens       int64 `json:"total_tokens"`
}

// TurnResult summarizes a completed PromptTurn (§5.1).
type TurnResult struct {
	ProviderSessionID string      `json:"provider_session_id"`
	StopReason        string      `json:"stop_reason"`
	ToolCallsCount    int         `json:"tool_calls_count"`
	DurationMs        int64       `json:"duration_ms"`
	Text              string      `json:"text,omitempty"`
	Usage             *TokenUsage `json:"usage,omitempty"`
}

// StreamEventType enumerates live streaming updates emitted during PromptTurn.
type StreamEventType string

const (
	StreamSessionInfo         StreamEventType = "session_info"
	StreamThoughtDelta        StreamEventType = "thought_delta"
	StreamTextDelta           StreamEventType = "text_delta"
	StreamToolCall            StreamEventType = "tool_call"
	StreamToolCallUpdate      StreamEventType = "tool_call_update"
	StreamPermissionRequested StreamEventType = "permission_requested"
	StreamPermissionResolved  StreamEventType = "permission_resolved"
	StreamUsageUpdate         StreamEventType = "usage_update"
	StreamTurnCompleted       StreamEventType = "turn_completed"
)

// ToolOutputChunk is an additive, bounded architectural seam for streaming or
// completed tool command stdout/stderr and exit codes (Future Feature #7).
// Leaving StreamEvent.ToolResult nil preserves 100% wire compatibility.
//
// Snapshot contract: when Output is non-empty, it represents a complete bounded
// output snapshot for the tool call (replacing any previous Output snapshot), so
// Stream and Truncated describe that snapshot (including omitted false/empty
// values under JSON omitempty). When Output is empty, the chunk is a
// metadata/exit-code-only update that preserves prior Output, Stream, and
// Truncated state.
type ToolOutputChunk struct {
	Output    string `json:"output,omitempty"`
	Stream    string `json:"stream,omitempty"` // "stdout" | "stderr" | "combined"
	ExitCode  *int   `json:"exit_code,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// StreamEvent carries incremental output, tool status, or permission prompts from a turn.
type StreamEvent struct {
	Type              StreamEventType    `json:"type"`
	Text              string             `json:"text,omitempty"`
	Title             string             `json:"title,omitempty"`
	MessageID         string             `json:"message_id,omitempty"`
	ToolCallID        string             `json:"tool_call_id,omitempty"`
	ToolName          string             `json:"tool_name,omitempty"`
	ToolStatus        string             `json:"tool_status,omitempty"`
	ToolKind          string             `json:"tool_kind,omitempty"`
	ToolArgs          json.RawMessage    `json:"tool_args,omitempty"`
	ToolResult        *ToolOutputChunk   `json:"tool_result,omitempty"`
	Permission        *PermissionRequest `json:"permission,omitempty"`
	PermissionAllowed *bool              `json:"permission_allowed,omitempty"`
	ContextUsed       int64              `json:"context_used,omitempty"`
	ContextSize       int64              `json:"context_size,omitempty"`
	Usage             *TokenUsage        `json:"usage,omitempty"`
}

// StreamHandler receives live StreamEvents during PromptTurn.
type StreamHandler func(ev StreamEvent)

// BackendHealth reports CLI readiness for `harness doctor` and UI indicators.
type BackendHealth struct {
	Backend       string            `json:"backend"`
	Ready         bool              `json:"ready"`
	BinaryPath    string            `json:"binary_path,omitempty"`
	Version       string            `json:"version,omitempty"`
	Authenticated bool              `json:"authenticated"`
	TierName      string            `json:"tier_name,omitempty"`
	Message       string            `json:"message,omitempty"`
	Details       map[string]string `json:"details,omitempty"`
}

// ModelInfo describes an available model on a BackendAdapter.
type ModelInfo struct {
	ID             string   `json:"id"`
	BaseID         string   `json:"base_id,omitempty"`
	DisplayName    string   `json:"display_name"`
	Backend        string   `json:"backend"`
	AllowedEfforts []string `json:"allowed_efforts,omitempty"`
	QuotaGroup     string   `json:"quota_group,omitempty"`
}

// QuotaBucket represents a single subscription quota window (e.g. "gemini-5h", "gemini-weekly").
type QuotaBucket struct {
	ID                string     `json:"id"`
	Name              string     `json:"name"`
	Description       string     `json:"description,omitempty"`
	Window            string     `json:"window"`
	RemainingFraction float64    `json:"remaining_fraction"` // [0.0 .. 1.0]
	RemainingPct      float64    `json:"remaining_pct"`      // [0.0 .. 100.0]
	ResetTime         *time.Time `json:"reset_time,omitempty"`
}

// QuotaGroup groups weekly and 5-hour buckets for a model family.
type QuotaGroup struct {
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Buckets     []QuotaBucket `json:"buckets"`
}

// QuotaSnapshot captures current subscription quota remaining across model groups.
type QuotaSnapshot struct {
	Backend   string       `json:"backend"`
	FetchedAt time.Time    `json:"fetched_at"`
	Groups    []QuotaGroup `json:"groups"`
}

// MinRemainingPct returns the lowest remaining percentage across all buckets (100 if empty).
func (q *QuotaSnapshot) MinRemainingPct() float64 {
	if q == nil {
		return 100.0
	}
	minPct := 100.0
	found := false
	for _, g := range q.Groups {
		for _, b := range g.Buckets {
			if !found || b.RemainingPct < minPct {
				minPct = b.RemainingPct
				found = true
			}
		}
	}
	if !found {
		return 100.0
	}
	return minPct
}

// MinRemainingPctForPrefix returns min(5h, weekly) remaining percentage for buckets matching prefix ("gemini-" or "3p-").
func (q *QuotaSnapshot) MinRemainingPctForPrefix(bucketPrefix string) (float64, bool) {
	if q == nil {
		return 100.0, false
	}
	minPct := 100.0
	found := false
	for _, g := range q.Groups {
		for _, b := range g.Buckets {
			if strings.HasPrefix(b.ID, bucketPrefix) {
				if !found || b.RemainingPct < minPct {
					minPct = b.RemainingPct
					found = true
				}
			}
		}
	}
	return minPct, found
}

// MinRemainingPctForModel returns min(5h, weekly) remaining percentage for the quota group of the given model.
func (q *QuotaSnapshot) MinRemainingPctForModel(model string) float64 {
	if q == nil {
		return 100.0
	}
	prefix := QuotaGroupForModel(model) + "-"
	if pct, ok := q.MinRemainingPctForPrefix(prefix); ok {
		return pct
	}
	return q.MinRemainingPct()
}

func (c SessionConfig) writeDirs() []string {
	dirs := append([]string(nil), c.ExtraWriteDirs...)
	return append(dirs, c.AdditionalDirs...)
}

// resolveDefaultFallbackBinary checks OS-appropriate user-local CLI locations
// when the bare default binary name is not in the daemon's PATH.
func resolveDefaultFallbackBinary(bin, defaultName string) (string, bool) {
	if !strings.EqualFold(bin, defaultName) && !strings.EqualFold(bin, defaultName+".exe") {
		return "", false
	}
	home, _ := os.UserHomeDir()
	for _, cand := range fallbackBinaryCandidates(home, defaultName) {
		if fi, err := os.Stat(cand); err == nil && isExecutableFile(fi) {
			return cand, true
		}
	}
	return "", false
}

// CLIInstallOrigin describes how a backend CLI binary was installed so future
// CLI update workflows (Future Feature #2) can choose a safe upgrade mechanism
// or surface package-manager instructions without mutating system-managed binaries.
type CLIInstallOrigin string

const (
	CLIOriginUnknown    CLIInstallOrigin = "unknown"
	CLIOriginNpm        CLIInstallOrigin = "npm"
	CLIOriginHomebrew   CLIInstallOrigin = "homebrew"
	CLIOriginWinget     CLIInstallOrigin = "winget"
	CLIOriginStandalone CLIInstallOrigin = "standalone"
	CLIOriginDirect     CLIInstallOrigin = CLIOriginStandalone
)

// CLIInstallInfo describes a detected backend CLI installation.
type CLIInstallInfo struct {
	Backend        string           `json:"backend"`
	Installed      bool             `json:"installed"`
	BinaryPath     string           `json:"binary_path,omitempty"`
	ResolvedPath   string           `json:"resolved_path,omitempty"`
	CurrentVersion string           `json:"current_version,omitempty"`
	Origin         CLIInstallOrigin `json:"origin"`
	ManagedBy      string           `json:"managed_by,omitempty"`
	CanAutoUpdate  bool             `json:"can_auto_update"`
	UpgradeHint    string           `json:"upgrade_hint,omitempty"`
}

// CLIUpdater is an optional interface that a BackendAdapter may implement to
// inspect CLI installation provenance and support managed CLI upgrades.
type CLIUpdater interface {
	InspectCLI(ctx context.Context) (CLIInstallInfo, error)
	UpdateCLI(ctx context.Context, onLine func(line string)) error
}

// ModelCacheInvalidator is an optional interface implemented by adapters that
// cache discovered model catalogs in memory.
type ModelCacheInvalidator interface {
	InvalidateModelCache()
}
