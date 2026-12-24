package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"unicode/utf8"
)

// Server serves the Streamable HTTP MCP protocol (`POST /mcp`, `GET /mcp -> 405`)
// authenticated by per-agent `Authorization: Bearer <HARNESS_AGENT_TOKEN>`.
type Server struct {
	mu          sync.RWMutex
	coordinator Coordinator
	tokens      map[string]AgentContext
}

// NewServer constructs an MCP coordination server backed by coordinator.
func NewServer(coordinator Coordinator) *Server {
	return &Server{
		coordinator: coordinator,
		tokens:      make(map[string]AgentContext),
	}
}

// SetCoordinator binds or updates the underlying Coordinator implementation.
func (s *Server) SetCoordinator(c Coordinator) {
	s.mu.Lock()
	s.coordinator = c
	s.mu.Unlock()
}

// RegisterAgent issues a cryptographic HARNESS_AGENT_TOKEN (if empty) and registers the agent context.
func (s *Server) RegisterAgent(reg AgentContext) (string, error) {
	tok := strings.TrimSpace(reg.Token)
	if tok == "" {
		var raw [24]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return "", fmt.Errorf("generate HARNESS_AGENT_TOKEN: %w", err)
		}
		tok = "hat_" + hex.EncodeToString(raw[:])
	}
	reg.Token = tok

	s.mu.Lock()
	s.tokens[tok] = reg
	s.mu.Unlock()
	return tok, nil
}

// UnregisterToken revokes a single HARNESS_AGENT_TOKEN.
func (s *Server) UnregisterToken(token string) {
	s.mu.Lock()
	delete(s.tokens, strings.TrimSpace(token))
	s.mu.Unlock()
}

// UnregisterRun revokes all tokens belonging to runID.
func (s *Server) UnregisterRun(runID string) {
	s.mu.Lock()
	for tok, reg := range s.tokens {
		if reg.RunID == runID {
			delete(s.tokens, tok)
		}
	}
	s.mu.Unlock()
}

// LookupToken looks up a registered AgentContext by Bearer token.
func (s *Server) LookupToken(token string) (AgentContext, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	reg, ok := s.tokens[strings.TrimSpace(token)]
	return reg, ok
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ServeHTTP handles Streamable HTTP MCP requests per docs/AGY_PROTOCOL_SPIKE.md §5.2.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "SSE stream not used on stateless /mcp; use POST", http.StatusMethodNotAllowed)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(authHeader, "Bearer ") && !strings.HasPrefix(authHeader, "bearer ") {
		http.Error(w, "missing Authorization: Bearer <HARNESS_AGENT_TOKEN>", http.StatusUnauthorized)
		return
	}
	bearer := strings.TrimSpace(authHeader[len("Bearer "):])
	agentCtx, ok := s.LookupToken(bearer)
	if !ok {
		http.Error(w, "invalid or expired HARNESS_AGENT_TOKEN", http.StatusUnauthorized)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 16*1024*1024))
	if err != nil {
		http.Error(w, "failed reading request body", http.StatusBadRequest)
		return
	}
	var req jsonRPCRequest
	if err := json.Unmarshal(bytes.TrimSpace(body), &req); err != nil {
		writeRPCError(w, json.RawMessage("null"), -32700, "Parse error")
		return
	}

	trimmedID := bytes.TrimSpace(req.ID)
	isNotification := len(trimmedID) == 0 || string(trimmedID) == "null"

	// Antigravity client sends non-standard `server/discover` before `initialize`.
	// Must return HTTP 200 OK with JSON-RPC error -32601 so agy continues handshake cleanly!
	if req.Method == "server/discover" {
		idToEcho := req.ID
		if isNotification {
			idToEcho = json.RawMessage("1")
		}
		writeRPCError(w, idToEcho, -32601, "Method not found")
		return
	}

	// JSON-RPC notifications without id (`notifications/initialized`, `notifications/roots/list_changed`, etc.)
	// must receive 202 Accepted with an empty body!
	if isNotification {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		protoVer := "2024-11-05"
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &initParams) == nil && initParams.ProtocolVersion != "" {
			protoVer = initParams.ProtocolVersion
		}
		writeRPCResult(w, req.ID, map[string]any{
			"protocolVersion": protoVer,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    "harness",
				"version": "0.2.0",
			},
		})

	case "ping":
		writeRPCResult(w, req.ID, map[string]any{})

	case "tools/list":
		tools := buildToolsList(agentCtx)
		writeRPCResult(w, req.ID, map[string]any{
			"tools": tools,
		})

	case "tools/call":
		s.handleToolCall(r.Context(), w, req.ID, agentCtx, req.Params)

	default:
		writeRPCError(w, req.ID, -32601, "Method not found")
	}
}

type toolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type toolDefinition struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	InputSchema map[string]any   `json:"inputSchema"`
	Annotations *toolAnnotations `json:"annotations,omitempty"`
}

func buildToolsList(agent AgentContext) []toolDefinition {
	var tools []toolDefinition
	roInternal := &toolAnnotations{ReadOnlyHint: true, DestructiveHint: false, OpenWorldHint: false}
	rwInternal := &toolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: false}

	if agent.IsTeamRun {
		tools = append(tools,
			toolDefinition{
				Name:        "team_list_members",
				Description: "List team members, their current live statuses, your allowed communication peers by team topology, and all artifacts on the shared board with their current revisions.",
				InputSchema: map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				},
				Annotations: roInternal,
			},
			toolDefinition{
				Name:        "team_send",
				Description: "Send a message (max 4000 chars) to an allowed neighbor in the team topology graph. Write large deliverables to the artifact board via board_write_artifact and pass their filenames in artifact_refs. Teammates execute AFTER your current turn ends: once you send your message(s), end your turn immediately and never sleep or poll waiting for a reply.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"to":            map[string]any{"type": "string", "description": "Recipient member ID"},
						"summary":       map[string]any{"type": "string", "description": "Concise message (<= 4000 characters)"},
						"artifact_refs": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional artifact names on the board"},
					},
					"required": []string{"to", "summary"},
				},
				Annotations: rwInternal,
			},
			toolDefinition{
				Name:        "board_write_artifact",
				Description: "Atomically create, overwrite, or append a shared artifact on the team board with optimistic revision concurrency control (expected_revision).",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name":              map[string]any{"type": "string", "description": "Artifact filename, e.g. spec.md or lab-notebook.md"},
						"summary":           map[string]any{"type": "string", "description": "One-line summary of the artifact contents"},
						"content":           map[string]any{"type": "string", "description": "Markdown or text content to write or append"},
						"mode":              map[string]any{"type": "string", "enum": []string{"overwrite", "append"}, "description": "Write mode (default overwrite)"},
						"expected_revision": map[string]any{"type": "integer", "description": "Optional CAS expected revision (0 for new artifact)"},
					},
					"required": []string{"name", "summary", "content"},
				},
				Annotations: rwInternal,
			},
			toolDefinition{
				Name:        "board_read_artifact",
				Description: "Read an artifact's full content and current revision number from the team artifact board.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name": map[string]any{"type": "string", "description": "Artifact filename"},
					},
					"required": []string{"name"},
				},
				Annotations: roInternal,
			},
		)

		if agent.AllowWorktree {
			tools = append(tools, toolDefinition{
				Name:        "team_create_worktree",
				Description: "Ask the Harness daemon to create an isolated git worktree in state/runs/<run_id>/worktrees/<name> and return its path.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name":     map[string]any{"type": "string", "description": "Short slug name for the worktree"},
						"base_ref": map[string]any{"type": "string", "description": "Optional base git branch or commit ref"},
					},
					"required": []string{"name"},
				},
				Annotations: rwInternal,
			})
		}

		tools = append(tools, toolDefinition{
			Name:        "team_ask_user",
			Description: "Ask the human user a blocking clarifying question (in unattended mode immediately returns autonomous decision guidance).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"question": map[string]any{"type": "string", "description": "Clear question for the human user"},
				},
				"required": []string{"question"},
			},
			Annotations: rwInternal,
		})

		if agent.CanSpawn {
			str := map[string]any{"type": "string"}
			list := map[string]any{"type": "array", "items": str}
			tools = append(tools, toolDefinition{
				Name: "team_spawn_member", Description: "Create a helper within this run's budgets. Temporary helpers require initial_task and retire after reporting to you or reaching ttl_turns (default 4).",
				InputSchema: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"role_id", "persona"},
					"properties": map[string]any{
						"role_id": str, "persona": str, "tier": str, "model": str, "effort": str, "initial_task": str,
						"scope":            map[string]any{"type": "string", "enum": []string{"temporary", "permanent"}},
						"ttl_turns":        map[string]any{"type": "integer", "minimum": 1, "maximum": 20},
						"workspace_mode":   map[string]any{"type": "string", "enum": []string{"shared", "worktree"}},
						"workspace_access": map[string]any{"type": "string", "enum": []string{"readonly", "readwrite"}},
						"skills":           list, "peers": list,
					}}, Annotations: rwInternal,
			}, toolDefinition{
				Name: "team_retire_member", Description: "Retire a helper you spawned. A run completer may retire any non-entry teammate.",
				InputSchema: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"role_id"},
					"properties": map[string]any{"role_id": str, "reason": str}}, Annotations: rwInternal,
			})
		}

		// CRITICAL: team_complete_run is exposed ONLY to members with can_complete == true!
		if agent.CanComplete {
			tools = append(tools, toolDefinition{
				Name:        "team_complete_run",
				Description: "Complete the team run and publish the final report and recommended artifacts.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"status":                map[string]any{"type": "string", "description": "Completion status (e.g. success, partial, blocked)"},
						"summary":               map[string]any{"type": "string", "description": "Comprehensive final summary report for the user"},
						"recommended_artifacts": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Key artifacts produced during the run"},
					},
					"required": []string{"status", "summary"},
				},
				Annotations: rwInternal,
			})
		}
	}

	// CRITICAL: meta_* tools are exposed ONLY when the agent has skill `harness-meta` attached!
	if agent.HasHarnessMeta {
		tools = append(tools,
			toolDefinition{
				Name:        "meta_upsert_entity",
				Description: "Safely validate, normalize to LF, and create/update a Harness persona, skill, or team definition.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"kind":    map[string]any{"type": "string", "enum": []string{"persona", "skill", "team"}, "description": "Entity kind"},
						"id":      map[string]any{"type": "string", "description": "Lowercase slug identifier (e.g. security-auditor)"},
						"content": map[string]any{"type": "string", "description": "Full Markdown+Frontmatter (for persona/skill) or YAML (for team)"},
					},
					"required": []string{"kind", "id", "content"},
				},
				Annotations: rwInternal,
			},
			toolDefinition{
				Name:        "meta_validate",
				Description: "Run full Harness configuration validation across all personas, skills, and teams (references, topology connectivity, portability, CRLF, secrets).",
				InputSchema: map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				},
				Annotations: roInternal,
			},
		)
		tools = append(tools, curatorTools(!agent.IsTeamRun)...)
	}
	return tools
}

func (s *Server) handleToolCall(ctx context.Context, w http.ResponseWriter, reqID json.RawMessage, agent AgentContext, rawParams json.RawMessage) {
	s.mu.RLock()
	coord := s.coordinator
	s.mu.RUnlock()
	if coord == nil {
		writeToolText(w, reqID, "internal error: coordinator not attached", true)
		return
	}

	var callParams struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &callParams); err != nil {
		writeRPCError(w, reqID, -32602, "Invalid tools/call params")
		return
	}

	switch callParams.Name {
	case "team_list_members":
		if !agent.IsTeamRun {
			writeToolText(w, reqID, "permission denied: team_list_members is only available inside a Team Run", true)
			return
		}
		members, peers, artifacts, err := coord.ListTeamMembers(ctx, agent)
		if err != nil {
			writeToolText(w, reqID, fmt.Sprintf("team_list_members failed: %v", err), true)
			return
		}
		out, _ := json.MarshalIndent(map[string]any{
			"caller":        agent.AgentID,
			"allowed_peers": peers,
			"members":       members,
			"artifacts":     artifacts,
		}, "", "  ")
		writeToolText(w, reqID, string(out), false)

	case "team_spawn_member", "team_retire_member":
		if !agent.IsTeamRun || !agent.CanSpawn {
			writeToolText(w, reqID, "permission denied: can_spawn required", true)
			return
		}
		dec := json.NewDecoder(bytes.NewReader(callParams.Arguments))
		dec.DisallowUnknownFields()
		var err error
		if callParams.Name == "team_spawn_member" {
			var args SpawnMemberArgs
			if err = dec.Decode(&args); err == nil {
				if args.RoleID == "" || args.Persona == "" {
					err = fmt.Errorf("role_id and persona required")
				} else {
					err = coord.SpawnTeamMember(ctx, agent, args)
				}
			}
		} else {
			var args struct {
				RoleID string `json:"role_id"`
				Reason string `json:"reason"`
			}
			if err = dec.Decode(&args); err == nil {
				if args.RoleID == "" {
					err = fmt.Errorf("role_id required")
				} else {
					err = coord.RetireTeamMember(ctx, agent, args.RoleID, args.Reason)
				}
			}
		}
		if err != nil {
			writeToolText(w, reqID, fmt.Sprintf("%s rejected: %v", callParams.Name, err), true)
			return
		}
		writeToolText(w, reqID, "ok", false)
	case "team_send":
		if !agent.IsTeamRun {
			writeToolText(w, reqID, "permission denied: team_send is only available inside a Team Run", true)
			return
		}
		var args struct {
			To           string   `json:"to"`
			Summary      string   `json:"summary"`
			ArtifactRefs []string `json:"artifact_refs"`
		}
		if err := decodeToolArgs(callParams.Arguments, &args); err != nil {
			writeToolText(w, reqID, fmt.Sprintf("invalid arguments: %v", err), true)
			return
		}
		if strings.TrimSpace(args.To) == "" || strings.TrimSpace(args.Summary) == "" {
			writeToolText(w, reqID, "both 'to' and 'summary' are required", true)
			return
		}
		if runeCount := utf8.RuneCountInString(args.Summary); runeCount > MaxTeamSendRunes {
			writeToolText(w, reqID, fmt.Sprintf("team_send summary exceeds %d characters (got %d); write detailed content via board_write_artifact and reference it in artifact_refs", MaxTeamSendRunes, runeCount), true)
			return
		}
		if err := coord.SendTeamMessage(ctx, agent, strings.TrimSpace(args.To), args.Summary, args.ArtifactRefs); err != nil {
			writeToolText(w, reqID, fmt.Sprintf("team_send rejected: %v", err), true)
			return
		}
		writeToolText(w, reqID, fmt.Sprintf("Message queued for %q. IMPORTANT: Teammates run asynchronously AFTER your current turn finishes (and wait for your workspace lock). Once you have finished sending any needed messages, END YOUR TURN IMMEDIATELY — never sleep or poll team_list_members; Harness will automatically wake you in a new turn when they reply.", strings.TrimSpace(args.To)), false)

	case "board_write_artifact":
		if !agent.IsTeamRun {
			writeToolText(w, reqID, "permission denied: board_write_artifact is only available inside a Team Run", true)
			return
		}
		var args struct {
			Name             string `json:"name"`
			Summary          string `json:"summary"`
			Content          string `json:"content"`
			Mode             string `json:"mode"`
			ExpectedRevision *int   `json:"expected_revision"`
		}
		if err := decodeToolArgs(callParams.Arguments, &args); err != nil {
			writeToolText(w, reqID, fmt.Sprintf("invalid arguments: %v", err), true)
			return
		}
		meta, err := coord.WriteBoardArtifact(ctx, agent, args.Name, args.Summary, args.Content, args.Mode, args.ExpectedRevision)
		if err != nil {
			writeToolText(w, reqID, fmt.Sprintf("board_write_artifact failed: %v", err), true)
			return
		}
		out, _ := json.Marshal(meta)
		writeToolText(w, reqID, string(out), false)

	case "board_read_artifact":
		if !agent.IsTeamRun {
			writeToolText(w, reqID, "permission denied: board_read_artifact is only available inside a Team Run", true)
			return
		}
		var args struct {
			Name string `json:"name"`
		}
		if err := decodeToolArgs(callParams.Arguments, &args); err != nil {
			writeToolText(w, reqID, fmt.Sprintf("invalid arguments: %v", err), true)
			return
		}
		art, err := coord.ReadBoardArtifact(ctx, agent, args.Name)
		if err != nil {
			writeToolText(w, reqID, fmt.Sprintf("board_read_artifact failed: %v", err), true)
			return
		}
		out, _ := json.Marshal(art)
		writeToolText(w, reqID, string(out), false)

	case "team_create_worktree":
		if !agent.IsTeamRun || !agent.AllowWorktree {
			writeToolText(w, reqID, "permission denied: team_create_worktree is disabled (workspace is not a git repository or policy forbids worktrees)", true)
			return
		}
		var args struct {
			Name    string `json:"name"`
			BaseRef string `json:"base_ref"`
		}
		if err := decodeToolArgs(callParams.Arguments, &args); err != nil {
			writeToolText(w, reqID, fmt.Sprintf("invalid arguments: %v", err), true)
			return
		}
		wtPath, branch, err := coord.CreateTeamWorktree(ctx, agent, args.Name, args.BaseRef)
		if err != nil {
			writeToolText(w, reqID, fmt.Sprintf("team_create_worktree failed: %v", err), true)
			return
		}
		out, _ := json.Marshal(map[string]string{"worktree_path": wtPath, "branch": branch})
		writeToolText(w, reqID, string(out), false)

	case "team_ask_user":
		if !agent.IsTeamRun {
			writeToolText(w, reqID, "permission denied: team_ask_user is only available inside a Team Run", true)
			return
		}
		var args struct {
			Question string `json:"question"`
		}
		if err := decodeToolArgs(callParams.Arguments, &args); err != nil {
			writeToolText(w, reqID, fmt.Sprintf("invalid arguments: %v", err), true)
			return
		}
		if strings.TrimSpace(args.Question) == "" {
			writeToolText(w, reqID, "question must not be empty", true)
			return
		}
		ans, err := coord.AskUserQuestion(ctx, agent, args.Question)
		if err != nil {
			writeToolText(w, reqID, fmt.Sprintf("team_ask_user failed: %v", err), true)
			return
		}
		writeToolText(w, reqID, ans, false)

	case "team_complete_run":
		if !agent.IsTeamRun || !agent.CanComplete {
			writeToolText(w, reqID, "permission denied: role does not have can_complete=true", true)
			return
		}
		var args struct {
			Status               string   `json:"status"`
			Summary              string   `json:"summary"`
			RecommendedArtifacts []string `json:"recommended_artifacts"`
		}
		if err := decodeToolArgs(callParams.Arguments, &args); err != nil {
			writeToolText(w, reqID, fmt.Sprintf("invalid arguments: %v", err), true)
			return
		}
		if strings.TrimSpace(args.Summary) == "" {
			writeToolText(w, reqID, "summary is required for team_complete_run", true)
			return
		}
		if strings.TrimSpace(args.Status) == "" {
			args.Status = "success"
		}
		if err := coord.CompleteTeamRun(ctx, agent, args.Status, args.Summary, args.RecommendedArtifacts); err != nil {
			writeToolText(w, reqID, fmt.Sprintf("team_complete_run failed: %v", err), true)
			return
		}
		writeToolText(w, reqID, "Run marked as completed. Finish your response immediately without calling any more tools.", false)

	case "meta_model_insights", "meta_upsert_model_note", "meta_list_entities", "meta_get_entity", "meta_delete_entity", "run_start", "run_list", "run_inspect", "run_read_artifact", "run_send", "run_control", "run_wait":
		if !agent.HasHarnessMeta || (strings.HasPrefix(callParams.Name, "run_") && (agent.IsTeamRun || agent.ChatID == "")) {
			writeToolText(w, reqID, "permission denied: "+callParams.Name, true)
			return
		}
		result, err := callCuratorTool(ctx, coord, agent, callParams.Name, callParams.Arguments)
		if err != nil {
			writeToolText(w, reqID, callParams.Name+": "+err.Error(), true)
			return
		}
		out, err := json.Marshal(result)
		if err != nil {
			writeToolText(w, reqID, err.Error(), true)
			return
		}
		writeToolText(w, reqID, string(out), false)

	case "meta_upsert_entity":
		if !agent.HasHarnessMeta {
			writeToolText(w, reqID, "permission denied: skill 'harness-meta' is required for meta_upsert_entity", true)
			return
		}
		var args struct {
			Kind    string `json:"kind"`
			ID      string `json:"id"`
			Content string `json:"content"`
		}
		if err := decodeToolArgs(callParams.Arguments, &args); err != nil {
			writeToolText(w, reqID, fmt.Sprintf("invalid arguments: %v", err), true)
			return
		}
		savedPath, err := coord.UpsertMetaEntity(ctx, agent, args.Kind, args.ID, args.Content)
		if err != nil {
			writeToolText(w, reqID, fmt.Sprintf("meta_upsert_entity validation/save error: %v", err), true)
			return
		}
		out, _ := json.Marshal(map[string]string{"status": "saved", "kind": args.Kind, "id": args.ID, "path": savedPath})
		writeToolText(w, reqID, string(out), false)

	case "meta_validate":
		if !agent.HasHarnessMeta {
			writeToolText(w, reqID, "permission denied: skill 'harness-meta' is required for meta_validate", true)
			return
		}
		issues, err := coord.ValidateMetaConfigs(ctx, agent)
		if err != nil && len(issues) == 0 {
			writeToolText(w, reqID, fmt.Sprintf("meta_validate failed: %v", err), true)
			return
		}
		out, _ := json.MarshalIndent(map[string]any{
			"valid":  len(issues) == 0,
			"issues": issues,
		}, "", "  ")
		writeToolText(w, reqID, string(out), len(issues) > 0)

	default:
		writeToolText(w, reqID, fmt.Sprintf("unknown tool %q", callParams.Name), true)
	}
}

func decodeToolArgs(raw json.RawMessage, out any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	return json.Unmarshal(trimmed, out)
}

func writeToolText(w http.ResponseWriter, reqID json.RawMessage, text string, isError bool) {
	writeRPCResult(w, reqID, map[string]any{
		"content": []map[string]string{
			{"type": "text", "text": text},
		},
		"isError": isError,
	})
}

func writeRPCResult(w http.ResponseWriter, reqID json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"result":  result,
	})
}

func writeRPCError(w http.ResponseWriter, reqID json.RawMessage, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"error": jsonRPCError{
			Code:    code,
			Message: msg,
		},
	})
}
