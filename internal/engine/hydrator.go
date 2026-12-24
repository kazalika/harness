package engine

import (
	"encoding/json"
	"fmt"
	"strings"

	"harness/internal/config"
	"harness/internal/store"
)

// ContextHydrator handles native provider resume eligibility, cross-provider / post-reset
// portable context assembly, and the compact 3-line anti-amnesia turn header (§5.2 ARCHITECTURE.md).
type ContextHydrator struct {
	WindowEvents int
}

// NewContextHydrator creates a ContextHydrator with default sliding event window K=12.
func NewContextHydrator(windowEvents int) *ContextHydrator {
	if windowEvents <= 0 {
		windowEvents = 12
	}
	return &ContextHydrator{WindowEvents: windowEvents}
}

// ShouldNativeResume returns true iff the provider backend has not changed, a valid
// ProviderSessionID exists, and no session_scope reset was triggered.
func (h *ContextHydrator) ShouldNativeResume(prevBackend, nextBackend, providerSessionID string, forceReset bool) bool {
	if forceReset {
		return false
	}
	if strings.TrimSpace(providerSessionID) == "" {
		return false
	}
	if strings.TrimSpace(prevBackend) == "" {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(prevBackend), strings.TrimSpace(nextBackend))
}

// SystemEnvelopeInput carries role, topology, and staged skill metadata for building the SystemEnvelope.
type SystemEnvelopeInput struct {
	IsTeamRun bool
	TeamName  string
	Goal      string
	RoleID    string
	Persona   *config.Persona

	ContextPaths    []string
	FocusFiles      []string
	Cwd             string
	WorkspaceAccess config.WorkspaceAccess
	AllowedPeers    []string
	CanComplete     bool
	CanSpawn        bool
	AllowWorktree   bool
	HasHarnessMeta  bool
	StagedSkills    []StagedSkill
}

// BuildSystemEnvelope constructs the deterministic role & coordination envelope injected into the agent session.
func (h *ContextHydrator) BuildSystemEnvelope(in SystemEnvelopeInput) string {
	var sb strings.Builder

	if in.Persona != nil {
		fmt.Fprintf(&sb, "## Persona: %s (%s)\n", in.Persona.Name, in.Persona.ID)
		if strings.TrimSpace(in.Persona.Description) != "" {
			fmt.Fprintf(&sb, "%s\n\n", strings.TrimSpace(in.Persona.Description))
		}
		if strings.TrimSpace(in.Persona.Body) != "" {
			sb.WriteString(strings.TrimSpace(in.Persona.Body))
			sb.WriteString("\n\n")
		}
	}

	fmt.Fprintf(&sb, "## Workspace Rules\n")
	fmt.Fprintf(&sb, "- Working directory: `%s` (access: `%s`)\n", in.Cwd, nonEmptyAccess(in.WorkspaceAccess))
	for _, dir := range contextDirs(in.Cwd, in.ContextPaths, in.FocusFiles) {
		fmt.Fprintf(&sb, "- Additional directory: %q\n", dir)
	}
	for _, file := range in.FocusFiles {
		fmt.Fprintf(&sb, "- Focus file: %q\n", file)
	}
	if in.WorkspaceAccess == config.WorkspaceReadOnly {
		sb.WriteString("- Your role is `readonly`: inspect files and share findings via artifacts/messages; do not modify repository files directly.\n")
	}
	sb.WriteString("- Zero Repo Pollution: never create `.agents/`, `AGENTS.md`, `.claude/`, or `.worktrees/` inside the target repository.\n")

	if len(in.StagedSkills) > 0 {
		sb.WriteString("\n## Assigned Skills (Progressive Disclosure — read SKILL.md on demand)\n")
		for _, sk := range in.StagedSkills {
			fmt.Fprintf(&sb, "- **%s** (`%s`): %s -> `%s`\n", sk.Name, sk.ID, sk.Description, sk.SkillMDPath)
		}
	}

	if in.IsTeamRun {
		sb.WriteString("\n## Harness Team Protocol (Mandatory)\n")
		if in.TeamName != "" {
			fmt.Fprintf(&sb, "- Team: **%s**\n", in.TeamName)
		}
		if in.Goal != "" {
			fmt.Fprintf(&sb, "- Team Goal: %s\n", in.Goal)
		}
		peers := "none"
		if len(in.AllowedPeers) > 0 {
			peers = strings.Join(in.AllowedPeers, ", ")
		}
		fmt.Fprintf(&sb, "- Your Role ID: `%s` | Allowed topology peers: `%s`\n", in.RoleID, peers)
		sb.WriteString("- **CRITICAL**: NEVER invoke built-in CLI subagents (`invoke_subagent`, `swarm`, `run_workflow`, `Task`) or built-in `send_message`. All delegation MUST go through Harness MCP tools (`team_send`, `team_list_members`).\n")
		sb.WriteString("- **Reactive Turn Handoff (No Polling)**: Teammates only execute AFTER your current turn finishes. After calling `team_send`, END YOUR TURN IMMEDIATELY (do NOT call `sleep` or poll `team_list_members` in a loop); Harness automatically resumes you in a new turn when a reply arrives.\n")
		sb.WriteString("- Share specs, findings, and code reviews via `board_write_artifact` / `board_read_artifact`; keep `team_send` summaries concise (<= 4000 chars).\n")
		if in.CanSpawn {
			sb.WriteString("- You may delegate through `team_spawn_member` within this run's budgets and retire helpers with `team_retire_member`. End your turn after delegating.\n")
		}
		if in.CanComplete {
			sb.WriteString("- You have `can_complete: true`: when the team goal is satisfied (or wrap-up is requested), call `team_complete_run` with a thorough final report.\n")
		}
	}

	if in.HasHarnessMeta {
		sb.WriteString("\n## Harness Meta-Configuration Tools\n")
		sb.WriteString("- Use `meta_list_entities`, `meta_get_entity`, `meta_upsert_entity`, `meta_delete_entity` and `meta_validate` to manage Harness personas, skills and teams safely.\n")
		if !in.IsTeamRun {
			sb.WriteString("- Launch teams with `run_start`. End your turn immediately after launching, without polling. Harness wakes you on completion or when input is needed. Use `run_list`, `run_inspect`, `run_read_artifact`, `run_send` and `run_control` as needed. Reserve `run_wait` for explicit synchronous waits.\n")
		}
	}

	return strings.TrimSpace(sb.String())
}

// BuildHydratedBrief builds the portable recovery/handoff context brief from the Artifact Board index
// and the sliding window of the last K relevant events when native session resume is not used.
func (h *ContextHydrator) BuildHydratedBrief(reason string, artifacts []store.ArtifactMeta, events []store.Event, filterAgentID string) string {
	var sb strings.Builder

	fmt.Fprintf(&sb, "## Portable Context Hydration (%s)\n", reason)

	if len(artifacts) > 0 {
		sb.WriteString("\n### Shared Artifact Board Index (call `board_read_artifact` for full text)\n")
		for _, a := range artifacts {
			sum := a.Summary
			if sum == "" {
				sum = "(no summary)"
			}
			fmt.Fprintf(&sb, "- `%s` (rev %d, %d bytes): %s\n", a.Name, a.Revision, a.SizeBytes, sum)
		}
	}

	// Collect last K meaningful conversational / turn events relevant to this agent or chat.
	var summaries []string
	for _, ev := range events {
		if filterAgentID != "" && ev.AgentID != "" && ev.AgentID != filterAgentID && ev.Type != "run_completed" {
			// Also include messages explicitly queued/delivered to filterAgentID.
			if !eventTargetsAgent(ev, filterAgentID) {
				continue
			}
		}
		if line := summarizeEventForHydration(ev); line != "" {
			summaries = append(summaries, line)
		}
	}

	if len(summaries) > h.WindowEvents {
		omitted := len(summaries) - h.WindowEvents
		summaries = append([]string{fmt.Sprintf("... (%d earlier events omitted; consult artifacts on board for persistent state)", omitted)}, summaries[len(summaries)-h.WindowEvents:]...)
	}

	if len(summaries) > 0 {
		sb.WriteString("\n### Recent Session History\n")
		for _, s := range summaries {
			sb.WriteString("- ")
			sb.WriteString(s)
			sb.WriteByte('\n')
		}
	}

	return strings.TrimSpace(sb.String())
}

// FormatTurnHeader builds the compact 3-line anti-amnesia header prepended to every delivered team prompt (§5.2).
func (h *ContextHydrator) FormatTurnHeader(roleID string, allowedPeers []string, turnsLeft int, cwd string, access config.WorkspaceAccess, artifactCount int, wrappingUp, canSpawn bool) string {
	peers := "none"
	if len(allowedPeers) > 0 {
		peers = strings.Join(allowedPeers, ", ")
	}
	budgetStr := "unlimited"
	if turnsLeft >= 0 {
		budgetStr = fmt.Sprintf("%d turns", turnsLeft)
	}
	ruleLine := "[Rule: Delegate only via team_send; share deliverables via board_write_artifact; never spawn CLI subagents]"
	if canSpawn {
		ruleLine = "[Delegate via team_send or team_spawn_member. Share results via board_write_artifact. Never spawn CLI subagents.]"
	}
	if wrappingUp {
		ruleLine = "[WRAP-UP RESERVE ACTIVE: Consolidate artifacts immediately and finish via team_complete_run]"
	}
	return fmt.Sprintf(
		"[Role: %s | Allowed peers: %s | Turn budget left: %s]\n[Workspace: %s (%s) | Artifacts on board: %d]\n%s",
		roleID, peers, budgetStr, cwd, nonEmptyAccess(access), artifactCount, ruleLine,
	)
}

func nonEmptyAccess(a config.WorkspaceAccess) string {
	if a == "" {
		return string(config.WorkspaceReadWrite)
	}
	return string(a)
}

func eventTargetsAgent(ev store.Event, agentID string) bool {
	if ev.Type != "message_queued" {
		return false
	}
	var p struct {
		To string `json:"to"`
	}
	if json.Unmarshal(ev.Payload, &p) == nil && p.To == agentID {
		return true
	}
	return false
}

func summarizeEventForHydration(ev store.Event) string {
	switch ev.Type {
	case "chat_spawned_run", "curator_run_update":
		var p struct {
			CuratorNotification
			Goal string `json:"goal"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.RunID != "" {
			return fmt.Sprintf("Run %s (%s) %s %s: %s", p.RunID, p.TeamID, p.Status, p.Event, truncateRunes(strings.TrimSpace(p.Goal+" "+p.Question+" "+p.Summary), 300))
		}
	case "user_message":
		var p struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Text != "" {
			return fmt.Sprintf("User: %s", truncateRunes(p.Text, 300))
		}
	case "assistant_message", "turn_completed":
		var p struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && strings.TrimSpace(p.Text) != "" {
			actor := ev.AgentID
			if actor == "" {
				actor = "Assistant"
			}
			return fmt.Sprintf("%s: %s", actor, truncateRunes(strings.TrimSpace(p.Text), 350))
		}
	case "message_queued":
		var p struct {
			From    string `json:"from"`
			To      string `json:"to"`
			Summary string `json:"summary"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Summary != "" {
			return fmt.Sprintf("Message %s -> %s: %s", p.From, p.To, truncateRunes(p.Summary, 250))
		}
	case "artifact_updated":
		var p struct {
			Name     string `json:"name"`
			Revision int    `json:"revision"`
			Summary  string `json:"summary"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Name != "" {
			return fmt.Sprintf("Artifact %s updated to rev %d (%s)", p.Name, p.Revision, truncateRunes(p.Summary, 160))
		}
	}
	return ""
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}
