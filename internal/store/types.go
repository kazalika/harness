package store

import (
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrNotFound         = errors.New("record not found")
	ErrRevisionConflict = errors.New("artifact revision conflict")
	ErrInvalidID        = errors.New("invalid identifier")
	ErrInvalidArtifact  = errors.New("invalid artifact name")
)

// RunStatus enumerates the lifecycle states of a Team Run.
type RunStatus string

const (
	RunStatusRunning           RunStatus = "running"
	RunStatusPaused            RunStatus = "paused"
	RunStatusPausedQuota       RunStatus = "paused_quota"
	RunStatusPausedInterrupted RunStatus = "paused_interrupted"
	RunStatusWaitingUser       RunStatus = "waiting_user"
	RunStatusWrappingUp        RunStatus = "wrapping_up"
	RunStatusCompleted         RunStatus = "completed"
	RunStatusFailed            RunStatus = "failed"
	RunStatusStopped           RunStatus = "stopped"
)

// IsTerminal reports whether the run has permanently finished.
func (s RunStatus) IsTerminal() bool {
	return s == RunStatusCompleted || s == RunStatusFailed || s == RunStatusStopped
}

// AgentLiveStatus enumerates the live status of a member inside a Team Run.
const (
	AgentStatusIdle            = "idle"
	AgentStatusHibernated      = "hibernated"
	AgentStatusThinking        = "thinking"
	AgentStatusTool            = "tool"
	AgentStatusWaitingApproval = "waiting_approval"
	AgentStatusWaitingUser     = "waiting_user"
)

// Event is a single immutable entry in events.jsonl with monotonic 1-based Seq.
type Event struct {
	Seq       int64           `json:"seq"`
	Timestamp time.Time       `json:"timestamp"`
	Scope     string          `json:"scope,omitempty"`     // "chat" | "run"
	TargetID  string          `json:"target_id,omitempty"` // chat_id or run_id
	Type      string          `json:"type"`
	AgentID   string          `json:"agent_id,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// ChatRecord stores metadata for a Single Chat in state/chats/<chat_id>/chat.json.
type ChatRecord struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Pinned    bool      `json:"pinned"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	ContextPaths        []string `json:"context_paths,omitempty"`
	FocusFiles          []string `json:"focus_files,omitempty"`
	Cwd                 string   `json:"cwd"`
	Backend             string   `json:"backend"`
	Model               string   `json:"model"`
	Effort              string   `json:"effort,omitempty"`
	Tier                string   `json:"tier,omitempty"`
	PersonaID           string   `json:"persona_id,omitempty"`
	Skills              []string `json:"skills,omitempty"`
	Autonomy            string   `json:"autonomy,omitempty"`
	ProviderSessionID   string   `json:"provider_session_id,omitempty"`
	LastProviderBackend string   `json:"last_provider_backend,omitempty"`
	TurnCount           int      `json:"turn_count"`
	TotalToolCalls      int      `json:"total_tool_calls"`
	PromotedRunIDs      []string `json:"promoted_run_ids,omitempty"`

	// Track 1: Chat Queue
	QueuedMessages   []QueuedChatMessage `json:"queued_messages,omitempty"`
	RecentMessageIDs []string            `json:"recent_message_ids,omitempty"`

	// Track 3: Chat Usage
	Usage AgentUsage `json:"usage,omitempty"`
}

const (
	AgentStatusRetired = "retired"

	MemberOriginStatic  = "static"
	MemberOriginUser    = "user"
	MemberOriginSpawned = "spawned"

	MemberScopePermanent = "permanent"
	MemberScopeTemporary = "temporary"
)

type RunTopologyMember struct {
	ID                   string   `json:"id"`
	PersonaID            string   `json:"persona_id"`
	Tier                 string   `json:"tier,omitempty"`
	Backend              string   `json:"backend,omitempty"`
	Model                string   `json:"model,omitempty"`
	Effort               string   `json:"effort,omitempty"`
	Autonomy             string   `json:"autonomy,omitempty"`
	WorkspaceMode        string   `json:"workspace_mode,omitempty"`
	WorkspaceAccess      string   `json:"workspace_access,omitempty"`
	SessionScope         string   `json:"session_scope,omitempty"`
	ResetTurns           int      `json:"reset_turns,omitempty"`
	CanComplete          bool     `json:"can_complete,omitempty"`
	CanSpawn             bool     `json:"can_spawn,omitempty"`
	MaxSpawnedChildren   int      `json:"max_spawned_children,omitempty"`
	AllowedSpawnPersonas []string `json:"allowed_spawn_personas,omitempty"`
	AllowRecursiveSpawn  bool     `json:"allow_recursive_spawn,omitempty"`
	Skills               []string `json:"skills,omitempty"`

	Origin       string     `json:"origin"` // "static" | "user" | "spawned"
	Scope        string     `json:"scope"`  // "permanent" | "temporary"
	ParentRole   string     `json:"parent_role,omitempty"`
	TTLTurns     int        `json:"ttl_turns,omitempty"`
	AddedAt      time.Time  `json:"added_at,omitempty"`
	RetiredAt    *time.Time `json:"retired_at,omitempty"`
	RetireReason string     `json:"retire_reason,omitempty"`
	LastPeers    []string   `json:"last_peers,omitempty"` // Preserved on retirement for graph layout
}

type RunTopology struct {
	Mode      string              `json:"mode"` // "directed" | "mesh"
	Entry     string              `json:"entry"`
	Members   []RunTopologyMember `json:"members"`
	Adjacency map[string][]string `json:"adjacency"` // Active routing edges only (excludes retired)
}

// AgentStateSnapshot persists per-agent runtime state in run.json for hibernation and crash recovery.
type AgentStateSnapshot struct {
	Origin       string     `json:"origin,omitempty"`
	Scope        string     `json:"scope,omitempty"`
	ParentRole   string     `json:"parent_role,omitempty"`
	TTLTurns     int        `json:"ttl_turns,omitempty"`
	RetiredAt    *time.Time `json:"retired_at,omitempty"`
	RetireReason string     `json:"retire_reason,omitempty"`

	AgentUsage
	AgentID             string    `json:"agent_id"`
	PersonaID           string    `json:"persona_id,omitempty"`
	Backend             string    `json:"backend"`
	Model               string    `json:"model"`
	Effort              string    `json:"effort,omitempty"`
	Autonomy            string    `json:"autonomy,omitempty"`
	Status              string    `json:"status"`
	CurrentTool         string    `json:"current_tool,omitempty"`
	ProviderSessionID   string    `json:"provider_session_id,omitempty"`
	LastProviderBackend string    `json:"last_provider_backend,omitempty"`
	TurnsCompleted      int       `json:"turns_completed"`
	TurnsInCurrentScope int       `json:"turns_in_current_scope"`
	ToolCalls           int       `json:"tool_calls"`
	WorktreePath        string    `json:"worktree_path,omitempty"`
	WorktreeBranch      string    `json:"worktree_branch,omitempty"`
	CanComplete         bool      `json:"can_complete,omitempty"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// AgentUsage holds cumulative measurements across sessions and resumptions.
type AgentUsage struct {
	InputTokens       int64 `json:"input_tokens,omitempty"`
	CachedWriteTokens int64 `json:"cached_write_tokens,omitempty"`
	CachedReadTokens  int64 `json:"cached_read_tokens,omitempty"`
	OutputTokens      int64 `json:"output_tokens,omitempty"`
	ThoughtTokens     int64 `json:"thought_tokens,omitempty"`
	TotalTokens       int64 `json:"total_tokens,omitempty"`
	DurationMs        int64 `json:"duration_ms,omitempty"`
}

// RunMemberOverride persists per-role overrides for persona, provider, model, effort, autonomy, and skills on a Team Run.
type RunMemberOverride struct {
	PersonaID string    `json:"persona_id,omitempty"`
	Backend   string    `json:"backend,omitempty"`
	Model     string    `json:"model,omitempty"`
	Effort    string    `json:"effort,omitempty"`
	Autonomy  string    `json:"autonomy,omitempty"`
	Skills    *[]string `json:"skills,omitempty"`
}

// RunMetrics aggregates consumption and execution metrics for a Team Run.
type RunMetrics struct {
	CachedWriteTokens int64    `json:"cached_write_tokens,omitempty"`
	CachedReadTokens  int64    `json:"cached_read_tokens,omitempty"`
	TotalTurns        int      `json:"total_turns"`
	TotalToolCalls    int      `json:"total_tool_calls"`
	InputTokens       int64    `json:"input_tokens"`
	OutputTokens      int64    `json:"output_tokens"`
	ThoughtTokens     int64    `json:"thought_tokens"`
	TotalTokens       int64    `json:"total_tokens"`
	WallTimeMs        int64    `json:"wall_time_ms"`
	StartQuotaPct     *float64 `json:"start_quota_pct,omitempty"`
	LastQuotaPct      *float64 `json:"last_quota_pct,omitempty"`
}

// RunRecord stores metadata and state for a Team Run in state/runs/<run_id>/run.json.
type RunRecord struct {
	TopologyRev int          `json:"topology_rev,omitempty"`
	Topology    *RunTopology `json:"topology,omitempty"`

	AutoResumeOnBoot   bool   `json:"auto_resume_on_boot,omitempty"`
	ID                 string `json:"id"`
	TeamID             string `json:"team_id"`
	TeamName           string `json:"team_name,omitempty"`
	EntryAgentID       string `json:"entry_agent_id"`
	Goal               string `json:"goal"`
	OrchestratedByChat bool   `json:"orchestrated_by_chat,omitempty"`
	SourceChatID       string `json:"source_chat_id,omitempty"`
	ProfileSet         string `json:"profile_set,omitempty"`

	ContextPaths         []string                      `json:"context_paths,omitempty"`
	FocusFiles           []string                      `json:"focus_files,omitempty"`
	Cwd                  string                        `json:"cwd"`
	Unattended           bool                          `json:"unattended"`
	Autonomy             string                        `json:"autonomy"`
	MemberOverrides      map[string]RunMemberOverride  `json:"member_overrides,omitempty"`
	StopCondition        string                        `json:"stop_condition"`
	MaxWallTime          string                        `json:"max_wall_time,omitempty"`
	MaxTotalTurns        int                           `json:"max_total_turns,omitempty"`
	Status               RunStatus                     `json:"status"`
	PauseReason          string                        `json:"pause_reason,omitempty"`
	CompletionStatus     string                        `json:"completion_status,omitempty"`
	FinalSummary         string                        `json:"final_summary,omitempty"`
	RecommendedArtifacts []string                      `json:"recommended_artifacts,omitempty"`
	CreatedAt            time.Time                     `json:"created_at"`
	StartedAt            time.Time                     `json:"started_at"`
	UpdatedAt            time.Time                     `json:"updated_at"`
	CompletedAt          *time.Time                    `json:"completed_at,omitempty"`
	Agents               map[string]AgentStateSnapshot `json:"agents"`
	Metrics              RunMetrics                    `json:"metrics"`
}

// ArtifactMeta stores revision and summary metadata for an artifact on a Run's board.
type ArtifactMeta struct {
	Name      string    `json:"name"`
	Summary   string    `json:"summary"`
	Revision  int       `json:"revision"`
	Author    string    `json:"author,omitempty"`
	SizeBytes int       `json:"size_bytes"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Artifact bundles metadata and markdown/text content.
type Artifact struct {
	ArtifactMeta
	Content string `json:"content"`
}

// QueuedChatMessage is a pending human prompt, never a team notification.
type QueuedChatMessage struct {
	MessageID string    `json:"message_id"`
	Text      string    `json:"text"`
	QueuedAt  time.Time `json:"queued_at"`
}

func (m QueuedChatMessage) ValidateID() error { return validateRecordID(m.MessageID) }
