package mcp

import (
	"context"

	"harness/internal/config"
	"harness/internal/store"
)

const MaxTeamSendRunes = 4000

// AgentContext binds an unforgeable HARNESS_AGENT_TOKEN to a specific agent identity and capability set.
type AgentContext struct {
	Token          string
	RunID          string
	ChatID         string
	AgentID        string
	IsTeamRun      bool
	CanSpawn       bool
	CanComplete    bool
	AllowWorktree  bool
	HasHarnessMeta bool
}

// MemberStatusView is returned by team_list_members to show team roster and live statuses.
type MemberStatusView struct {
	ID           string   `json:"id"`
	Persona      string   `json:"persona"`
	Status       string   `json:"status"`
	CurrentTool  string   `json:"current_tool,omitempty"`
	CanComplete  bool     `json:"can_complete"`
	AllowedPeers []string `json:"allowed_peers"`
}

// Coordinator is implemented by the orchestration engine to service MCP tool calls.
type Coordinator interface {
	CuratorCoordinator
	SpawnTeamMember(ctx context.Context, agent AgentContext, args SpawnMemberArgs) error
	RetireTeamMember(ctx context.Context, agent AgentContext, id, reason string) error
	ListTeamMembers(ctx context.Context, agent AgentContext) (members []MemberStatusView, allowedPeers []string, artifacts []store.ArtifactMeta, err error)
	SendTeamMessage(ctx context.Context, agent AgentContext, to, summary string, artifactRefs []string) error
	WriteBoardArtifact(ctx context.Context, agent AgentContext, name, summary, content, mode string, expectedRevision *int) (store.ArtifactMeta, error)
	ReadBoardArtifact(ctx context.Context, agent AgentContext, name string) (store.Artifact, error)
	CreateTeamWorktree(ctx context.Context, agent AgentContext, name, baseRef string) (worktreePath string, branch string, err error)
	AskUserQuestion(ctx context.Context, agent AgentContext, question string) (answer string, err error)
	CompleteTeamRun(ctx context.Context, agent AgentContext, status, summary string, recommendedArtifacts []string) error
	UpsertMetaEntity(ctx context.Context, agent AgentContext, kind, id, content string) (filePath string, err error)
	ValidateMetaConfigs(ctx context.Context, agent AgentContext) ([]config.ValidationIssue, error)
}

type SpawnMemberArgs struct {
	RoleID          string   `json:"role_id"`
	Persona         string   `json:"persona"`
	Scope           string   `json:"scope"`
	TTLTurns        int      `json:"ttl_turns"`
	Tier            string   `json:"tier"`
	Model           string   `json:"model"`
	Effort          string   `json:"effort"`
	WorkspaceMode   string   `json:"workspace_mode"`
	WorkspaceAccess string   `json:"workspace_access"`
	Skills          []string `json:"skills"`
	Peers           []string `json:"peers"`
	InitialTask     string   `json:"initial_task"`
}

// RunStartArgs only exposes options a chat may supply. The token determines the source chat.
type RunStartArgs struct {
	TeamID string `json:"team_id"`
	Goal   string `json:"goal"`

	ContextPaths  []string `json:"context_paths,omitempty"`
	Cwd           string   `json:"cwd"`
	Autonomy      string   `json:"autonomy"`
	Unattended    *bool    `json:"unattended"`
	MaxWallTime   string   `json:"max_wall_time"`
	MaxTotalTurns int      `json:"max_total_turns"`
}

type RunControlArgs struct {
	RunID     string `json:"run_id"`
	Action    string `json:"action"`
	AgentID   string `json:"agent_id"`
	Autonomy  string `json:"autonomy"`
	RequestID string `json:"request_id"`
	Allow     *bool  `json:"allow"`
}

type CuratorCoordinator interface {
	ModelInsights(ctx context.Context, period, backend, roleTag string) (map[string]any, error)
	UpsertModelNote(note config.ModelNote) (config.ModelNote, error)
	ListMetaEntities(kind string) (map[string]any, error)
	GetMetaEntity(kind, id string) (map[string]string, error)
	DeleteMetaEntity(ctx context.Context, agent AgentContext, kind, id string) error
	StartChatRun(ctx context.Context, chatID string, args RunStartArgs) (*store.RunRecord, error)
	ListChatRuns(chatID string, onlyMine bool, status string, limit int) ([]map[string]any, error)
	InspectRun(runID string, tail int) (map[string]any, error)
	ReadRunArtifact(runID, name string) (store.Artifact, error)
	SendRunMessage(ctx context.Context, runID, message, toAgent string, interrupt bool) error
	ControlRun(ctx context.Context, args RunControlArgs) error
	WaitChatRuns(ctx context.Context, chatID string, runIDs []string, timeoutSeconds int) (map[string]any, error)
}
