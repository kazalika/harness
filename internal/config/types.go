package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Entity kinds used by ValidateAll and UpsertEntity.
const (
	KindPersona = "persona"
	KindSkill   = "skill"
	KindTeam    = "team"
)

// WorkspaceAccess defines concurrency/write hint for Cwd locking.
type WorkspaceAccess string

const (
	WorkspaceReadOnly  WorkspaceAccess = "readonly"
	WorkspaceReadWrite WorkspaceAccess = "readwrite"
)

// WorkspaceMode controls whether an agent shares the run Cwd or gets an isolated git worktree.
type WorkspaceMode string

const (
	WorkspaceShared   WorkspaceMode = "shared"
	WorkspaceWorktree WorkspaceMode = "worktree"
)

// SessionScope controls context reset policy for team members.
type SessionScope string

const (
	SessionScopePersistent       SessionScope = "persistent"
	SessionScopePerCycle         SessionScope = "per_cycle"
	SessionScopeResetEveryNTurns SessionScope = "reset_every_n_turns"
)

// AutonomyMode mirrors adapter autonomy levels in config files.
type AutonomyMode string

const (
	AutonomySupervised    AutonomyMode = "supervised"
	AutonomyWorkspaceAuto AutonomyMode = "workspace-auto"
	AutonomyFullAuto      AutonomyMode = "full-auto"
	AutonomyFullAccess    AutonomyMode = "full-access"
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

// StopCondition defines when a team run completes automatically.
type StopCondition string

const (
	StopOnComplete StopCondition = "on_complete"
	StopTimer      StopCondition = "timer"
)

// TopologyMode defines message routing rules between team members.
type TopologyMode string

const (
	TopologyDirected TopologyMode = "directed"
	TopologyMesh     TopologyMode = "mesh"
)

// ServerConfig configures the loopback HTTP/SSE/MCP daemon address.
type ServerConfig struct {
	Host string `yaml:"host" json:"host"`
	Port int    `yaml:"port" json:"port"`
}

// ModelProfile maps an abstract tier (e.g. frontier, reasoning, coder, fast) to a concrete provider and model.
type ModelProfile struct {
	Backend string `yaml:"backend" json:"backend"`
	Model   string `yaml:"model" json:"model"`
	Effort  string `yaml:"effort,omitempty" json:"effort,omitempty"`
}

// MCPServerSpec defines an external stdio or Streamable HTTP MCP server.
type MCPServerSpec struct {
	Name    string            `yaml:"name,omitempty" json:"name,omitempty"`
	Type    string            `yaml:"type,omitempty" json:"type,omitempty"` // "stdio" | "http" (inferred from Command vs URL if omitted)
	Command string            `yaml:"command,omitempty" json:"command,omitempty"`
	Args    []string          `yaml:"args,omitempty" json:"args,omitempty"`
	Env     map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	URL     string            `yaml:"url,omitempty" json:"url,omitempty"`
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
}

// EffectiveType returns the explicit or inferred transport type ("stdio", "http", or "").
func (s MCPServerSpec) EffectiveType() string {
	if t := strings.ToLower(strings.TrimSpace(s.Type)); t != "" {
		return t
	}
	if strings.TrimSpace(s.URL) != "" {
		return "http"
	}
	if strings.TrimSpace(s.Command) != "" {
		return "stdio"
	}
	return ""
}

// Clone returns a deep copy of MCPServerSpec.
func (s MCPServerSpec) Clone() MCPServerSpec {
	cp := s
	if s.Args != nil {
		cp.Args = append([]string(nil), s.Args...)
	}
	if s.Env != nil {
		cp.Env = make(map[string]string, len(s.Env))
		for k, v := range s.Env {
			cp.Env[k] = v
		}
	}
	if s.Headers != nil {
		cp.Headers = make(map[string]string, len(s.Headers))
		for k, v := range s.Headers {
			cp.Headers[k] = v
		}
	}
	return cp
}

// MCPAttachment attaches an external MCP server either by catalog reference name (Ref)
// or via an inline server definition (Inline).
type MCPAttachment struct {
	Ref    string         `yaml:"-" json:"-"`
	Inline *MCPServerSpec `yaml:"-" json:"-"`
}

// Clone returns a deep copy of MCPAttachment.
func (a MCPAttachment) Clone() MCPAttachment {
	if a.Inline != nil {
		cp := a.Inline.Clone()
		return MCPAttachment{Inline: &cp}
	}
	return MCPAttachment{Ref: a.Ref}
}

// UnmarshalYAML decodes either a string catalog reference ("playwright") or an inline MCPServerSpec mapping.
func (a *MCPAttachment) UnmarshalYAML(value *yaml.Node) error {
	if value == nil {
		return fmt.Errorf("mcp_servers attachment must not be null")
	}
	switch value.Kind {
	case yaml.ScalarNode:
		if value.Tag == "!!null" {
			return fmt.Errorf("mcp_servers attachment must not be null")
		}
		var ref string
		if err := value.Decode(&ref); err != nil {
			return err
		}
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return fmt.Errorf("mcp_servers reference name must not be empty")
		}
		a.Ref = ref
		a.Inline = nil
		return nil
	case yaml.MappingNode:
		var spec MCPServerSpec
		if err := value.Decode(&spec); err != nil {
			return err
		}
		a.Ref = ""
		a.Inline = &spec
		return nil
	default:
		return fmt.Errorf("mcp_servers entry must be a string reference or an inline server object")
	}
}

// MarshalYAML encodes MCPAttachment back as either a scalar string reference or an inline mapping.
func (a MCPAttachment) MarshalYAML() (any, error) {
	if a.Inline != nil {
		return *a.Inline, nil
	}
	return a.Ref, nil
}

// UnmarshalJSON decodes either a JSON string catalog reference or a JSON MCPServerSpec object.
func (a *MCPAttachment) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return fmt.Errorf("mcp_servers attachment must not be null")
	}
	switch trimmed[0] {
	case '"':
		var ref string
		if err := json.Unmarshal(trimmed, &ref); err != nil {
			return err
		}
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return fmt.Errorf("mcp_servers reference name must not be empty")
		}
		a.Ref = ref
		a.Inline = nil
		return nil
	case '{':
		var spec MCPServerSpec
		if err := json.Unmarshal(trimmed, &spec); err != nil {
			return err
		}
		a.Ref = ""
		a.Inline = &spec
		return nil
	default:
		return fmt.Errorf("mcp_servers entry must be a JSON string or object")
	}
}

// MarshalJSON encodes MCPAttachment as either a JSON string reference or a JSON object.
func (a MCPAttachment) MarshalJSON() ([]byte, error) {
	if a.Inline != nil {
		return json.Marshal(a.Inline)
	}
	return json.Marshal(a.Ref)
}

// HarnessConfig represents ~/.harness/harness.yaml (portable across machines).
type HarnessConfig struct {
	Server            ServerConfig                       `yaml:"server" json:"server"`
	DefaultProfileSet string                             `yaml:"default_profile_set" json:"default_profile_set"`
	DefaultAutonomy   AutonomyMode                       `yaml:"default_autonomy,omitempty" json:"default_autonomy,omitempty"`
	DefaultScratchDir string                             `yaml:"default_scratch_dir" json:"default_scratch_dir"`
	ProfileSets       map[string]map[string]ModelProfile `yaml:"profile_sets" json:"profile_sets"`
	MCPServers        map[string]MCPServerSpec           `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
}

// Clone returns a deep copy of HarnessConfig so callers can safely read or mutate it concurrently.
func (c HarnessConfig) Clone() HarnessConfig {
	cp := c
	if c.ProfileSets != nil {
		cp.ProfileSets = make(map[string]map[string]ModelProfile, len(c.ProfileSets))
		for ps, tiers := range c.ProfileSets {
			tm := make(map[string]ModelProfile, len(tiers))
			for t, prof := range tiers {
				tm[t] = prof
			}
			cp.ProfileSets[ps] = tm
		}
	}
	if c.MCPServers != nil {
		cp.MCPServers = make(map[string]MCPServerSpec, len(c.MCPServers))
		for name, spec := range c.MCPServers {
			cp.MCPServers[name] = spec.Clone()
		}
	}
	return cp
}

// BinaryPaths overrides CLI binary locations on a specific machine in local.yaml.
type BinaryPaths struct {
	Agy    string `yaml:"agy,omitempty" json:"agy,omitempty"`
	Codex  string `yaml:"codex,omitempty" json:"codex,omitempty"`
	Claude string `yaml:"claude,omitempty" json:"claude,omitempty"`
}

// LocalConfig represents optional ~/.harness/local.yaml (gitignored, machine-local overrides).
type LocalConfig struct {
	Server            *ServerConfig            `yaml:"server,omitempty" json:"server,omitempty"`
	Host              string                   `yaml:"host,omitempty" json:"host,omitempty"`
	Port              int                      `yaml:"port,omitempty" json:"port,omitempty"`
	DefaultProfileSet string                   `yaml:"default_profile_set,omitempty" json:"default_profile_set,omitempty"`
	DefaultAutonomy   AutonomyMode             `yaml:"default_autonomy,omitempty" json:"default_autonomy,omitempty"`
	DefaultScratchDir string                   `yaml:"default_scratch_dir,omitempty" json:"default_scratch_dir,omitempty"`
	Binaries          BinaryPaths              `yaml:"binaries,omitempty" json:"binaries,omitempty"`
	AgyPath           string                   `yaml:"agy_path,omitempty" json:"agy_path,omitempty"`
	CodexPath         string                   `yaml:"codex_path,omitempty" json:"codex_path,omitempty"`
	ClaudePath        string                   `yaml:"claude_path,omitempty" json:"claude_path,omitempty"`
	MCPServers        map[string]MCPServerSpec `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
}

// Clone returns a deep copy of LocalConfig so callers can safely read or mutate it concurrently.
func (c LocalConfig) Clone() LocalConfig {
	cp := c
	if c.Server != nil {
		srv := *c.Server
		cp.Server = &srv
	}
	if c.MCPServers != nil {
		cp.MCPServers = make(map[string]MCPServerSpec, len(c.MCPServers))
		for name, spec := range c.MCPServers {
			cp.MCPServers[name] = spec.Clone()
		}
	}
	return cp
}

// Persona represents ~/.harness/personas/<id>.md (YAML frontmatter + Markdown body).
type Persona struct {
	ID                     string          `yaml:"id" json:"id"`
	Name                   string          `yaml:"name" json:"name"`
	Description            string          `yaml:"description" json:"description"`
	DefaultTier            string          `yaml:"default_tier,omitempty" json:"default_tier,omitempty"`
	DefaultEffort          string          `yaml:"default_effort,omitempty" json:"default_effort,omitempty"`
	DefaultAutonomy        AutonomyMode    `yaml:"default_autonomy,omitempty" json:"default_autonomy,omitempty"`
	WorkspaceAccess        WorkspaceAccess `yaml:"workspace_access,omitempty" json:"workspace_access,omitempty"`
	PreferredWorkspaceMode WorkspaceMode   `yaml:"preferred_workspace_mode,omitempty" json:"preferred_workspace_mode,omitempty"`
	SuggestedSkills        []string        `yaml:"suggested_skills,omitempty" json:"suggested_skills,omitempty"`
	Body                   string          `yaml:"-" json:"body"`
	FilePath               string          `yaml:"-" json:"file_path,omitempty"`
}

// Skill represents ~/.harness/skills/<id>/SKILL.md (YAML frontmatter + Markdown body + directory path).
type Skill struct {
	ID          string          `yaml:"id,omitempty" json:"id"`
	Name        string          `yaml:"name" json:"name"`
	Description string          `yaml:"description" json:"description"`
	RequiredEnv []string        `yaml:"required_env,omitempty" json:"required_env,omitempty"`
	MCPServers  []MCPAttachment `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
	Body        string          `yaml:"-" json:"body"`
	DirPath     string          `yaml:"-" json:"dir_path"`
	FilePath    string          `yaml:"-" json:"file_path"`
}

// TeamTopology defines allowed communication links in a team.
type TeamTopology struct {
	Mode  TopologyMode `yaml:"mode" json:"mode"`
	Edges []string     `yaml:"edges,omitempty" json:"edges,omitempty"`
}

// TeamBudgets configures runtime quotas, process caps, and protected wrap-up reserves.
type TeamBudgets struct {
	MaxWallTime          string `yaml:"max_wall_time,omitempty" json:"max_wall_time,omitempty"`
	MaxTotalTurns        int    `yaml:"max_total_turns,omitempty" json:"max_total_turns,omitempty"`
	MaxToolCalls         int    `yaml:"max_tool_calls,omitempty" json:"max_tool_calls,omitempty"`
	MinQuotaRemainingPct int    `yaml:"min_quota_remaining_pct,omitempty" json:"min_quota_remaining_pct,omitempty"`
	WrapupReserveTime    string `yaml:"wrapup_reserve_time,omitempty" json:"wrapup_reserve_time,omitempty"`
	WrapupReserveTurns   int    `yaml:"wrapup_reserve_turns,omitempty" json:"wrapup_reserve_turns,omitempty"`
	MaxConcurrency       int    `yaml:"max_concurrency,omitempty" json:"max_concurrency,omitempty"`
	MaxActiveProcesses   int    `yaml:"max_active_processes,omitempty" json:"max_active_processes,omitempty"`
	MaxUnproductivePairs int    `yaml:"max_unproductive_pairs,omitempty" json:"max_unproductive_pairs,omitempty"`
}

// MaxWallDuration parses MaxWallTime as a Go time.Duration (0 if empty).
func (b TeamBudgets) MaxWallDuration() (time.Duration, error) {
	if strings.TrimSpace(b.MaxWallTime) == "" {
		return 0, nil
	}
	return time.ParseDuration(strings.TrimSpace(b.MaxWallTime))
}

// WrapupReserveDuration parses WrapupReserveTime as a Go time.Duration (0 if empty).
func (b TeamBudgets) WrapupReserveDuration() (time.Duration, error) {
	if strings.TrimSpace(b.WrapupReserveTime) == "" {
		return 0, nil
	}
	return time.ParseDuration(strings.TrimSpace(b.WrapupReserveTime))
}

// TeamDefaults configures team-level execution policies and budgets.
type TeamDefaults struct {
	Autonomy      AutonomyMode  `yaml:"autonomy,omitempty" json:"autonomy,omitempty"`
	Unattended    bool          `yaml:"unattended,omitempty" json:"unattended,omitempty"`
	StopCondition StopCondition `yaml:"stop_condition,omitempty" json:"stop_condition,omitempty"`
	Budgets       TeamBudgets   `yaml:"budgets,omitempty" json:"budgets,omitempty"`
}

// TeamMember describes a single role instance in a team.
type TeamMember struct {
	CanSpawn             bool     `yaml:"can_spawn,omitempty" json:"can_spawn,omitempty"`
	MaxSpawnedChildren   int      `yaml:"max_spawned_children,omitempty" json:"max_spawned_children,omitempty"`
	AllowedSpawnPersonas []string `yaml:"allowed_spawn_personas,omitempty" json:"allowed_spawn_personas,omitempty"`
	AllowRecursiveSpawn  bool     `yaml:"allow_recursive_spawn,omitempty" json:"allow_recursive_spawn,omitempty"`

	ID              string          `yaml:"id" json:"id"`
	Persona         string          `yaml:"persona" json:"persona"`
	Tier            string          `yaml:"tier,omitempty" json:"tier,omitempty"`
	Backend         string          `yaml:"backend,omitempty" json:"backend,omitempty"`
	Model           string          `yaml:"model,omitempty" json:"model,omitempty"`
	Effort          string          `yaml:"effort,omitempty" json:"effort,omitempty"`
	Autonomy        AutonomyMode    `yaml:"autonomy,omitempty" json:"autonomy,omitempty"`
	SessionScope    SessionScope    `yaml:"session_scope,omitempty" json:"session_scope,omitempty"`
	ResetTurns      int             `yaml:"reset_turns,omitempty" json:"reset_turns,omitempty"`
	WorkspaceMode   WorkspaceMode   `yaml:"workspace_mode,omitempty" json:"workspace_mode,omitempty"`
	WorkspaceAccess WorkspaceAccess `yaml:"workspace_access,omitempty" json:"workspace_access,omitempty"`
	CanComplete     bool            `yaml:"can_complete,omitempty" json:"can_complete,omitempty"`
	Skills          []string        `yaml:"skills,omitempty" json:"skills,omitempty"`
	MCPServers      []MCPAttachment `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
}

// Team represents ~/.harness/teams/<id>.yaml.
type Team struct {
	ID          string       `yaml:"id" json:"id"`
	Name        string       `yaml:"name" json:"name"`
	Description string       `yaml:"description" json:"description"`
	Entry       string       `yaml:"entry" json:"entry"`
	Topology    TeamTopology `yaml:"topology" json:"topology"`
	Defaults    TeamDefaults `yaml:"defaults" json:"defaults"`
	Members     []TeamMember `yaml:"members" json:"members"`
	FilePath    string       `yaml:"-" json:"file_path,omitempty"`
}

// ParseEdge parses a topology edge specification ("a <-> b" or "a -> b") into directed pairs.
func ParseEdge(raw string) (pairs [][2]string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty topology edge")
	}
	if strings.Contains(s, "<->") {
		parts := strings.Split(s, "<->")
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid bidirectional edge %q", raw)
		}
		a := strings.TrimSpace(parts[0])
		b := strings.TrimSpace(parts[1])
		if a == "" || b == "" {
			return nil, fmt.Errorf("invalid bidirectional edge %q: missing endpoint", raw)
		}
		if a == b {
			return nil, fmt.Errorf("self-loop edge %q is not allowed", raw)
		}
		return [][2]string{{a, b}, {b, a}}, nil
	}
	if strings.Contains(s, "->") {
		parts := strings.Split(s, "->")
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid directed edge %q", raw)
		}
		a := strings.TrimSpace(parts[0])
		b := strings.TrimSpace(parts[1])
		if a == "" || b == "" {
			return nil, fmt.Errorf("invalid directed edge %q: missing endpoint", raw)
		}
		if a == b {
			return nil, fmt.Errorf("self-loop edge %q is not allowed", raw)
		}
		return [][2]string{{a, b}}, nil
	}
	return nil, fmt.Errorf("unsupported edge syntax %q (expected 'a <-> b' or 'a -> b')", raw)
}

// Adjacency builds the directed adjacency map (from -> sorted slice of allowed recipients).
func (t *Team) Adjacency() (map[string][]string, error) {
	memberSet := make(map[string]bool, len(t.Members))
	for _, m := range t.Members {
		memberSet[m.ID] = true
	}

	mode := t.Topology.Mode
	if mode == "" {
		mode = TopologyDirected
	}

	adjSet := make(map[string]map[string]bool, len(t.Members))
	for _, m := range t.Members {
		adjSet[m.ID] = make(map[string]bool)
	}

	switch mode {
	case TopologyMesh:
		for _, a := range t.Members {
			for _, b := range t.Members {
				if a.ID != b.ID {
					adjSet[a.ID][b.ID] = true
				}
			}
		}
	case TopologyDirected:
		for _, edge := range t.Topology.Edges {
			pairs, err := ParseEdge(edge)
			if err != nil {
				return nil, err
			}
			for _, p := range pairs {
				if !memberSet[p[0]] {
					return nil, fmt.Errorf("edge %q references unknown member %q", edge, p[0])
				}
				if !memberSet[p[1]] {
					return nil, fmt.Errorf("edge %q references unknown member %q", edge, p[1])
				}
				adjSet[p[0]][p[1]] = true
			}
		}
	default:
		return nil, fmt.Errorf("unsupported topology mode %q", mode)
	}

	res := make(map[string][]string, len(t.Members))
	for id, targets := range adjSet {
		peers := make([]string, 0, len(targets))
		for to := range targets {
			peers = append(peers, to)
		}
		sort.Strings(peers)
		res[id] = peers
	}
	return res, nil
}

// AllowedPeers returns sorted list of member IDs that agentID is permitted to message.
func (t *Team) AllowedPeers(agentID string) []string {
	adj, err := t.Adjacency()
	if err != nil {
		return nil
	}
	return adj[agentID]
}

// CanSend checks whether fromID is allowed by team topology to send a message to toID.
func (t *Team) CanSend(fromID, toID string) bool {
	if fromID == "" || toID == "" || fromID == toID {
		return false
	}
	for _, peer := range t.AllowedPeers(fromID) {
		if peer == toID {
			return true
		}
	}
	return false
}

// MemberByID looks up a member by ID.
func (t *Team) MemberByID(id string) (*TeamMember, bool) {
	for i := range t.Members {
		if t.Members[i].ID == id {
			return &t.Members[i], true
		}
	}
	return nil, false
}

// ResolvedMember contains the effective runtime parameters for a team member after cascading resolution.
type ResolvedMember struct {
	ID              string
	PersonaID       string
	Persona         *Persona
	Tier            string
	Backend         string
	Model           string
	Effort          string
	Autonomy        AutonomyMode
	SessionScope    SessionScope
	ResetTurns      int
	WorkspaceMode   WorkspaceMode
	WorkspaceAccess WorkspaceAccess
	CanComplete     bool
	Skills          []string
	ExternalMCPs    []MCPServerSpec
	Env             map[string]string
	MissingEnv      []string
}

// Workspace holds the loaded state of $HARNESS_HOME with thread-safe lookup, validation, and upsert.
type Workspace struct {
	mu      sync.RWMutex
	notes   []ModelNote
	HomeDir string
	Harness HarnessConfig
	Local   LocalConfig
	Env     map[string]string

	Personas map[string]*Persona
	Skills   map[string]*Skill
	Teams    map[string]*Team
}
