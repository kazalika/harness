package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"harness/internal/config"
)

func curatorTools(chat bool) []toolDefinition {
	var tools []toolDefinition
	ro := &toolAnnotations{ReadOnlyHint: true}
	rw := &toolAnnotations{}
	destructive := &toolAnnotations{DestructiveHint: true}
	str := map[string]string{"type": "string"}
	boolean := map[string]string{"type": "boolean"}
	number := func(def, max int) any {
		return map[string]any{"type": "integer", "minimum": 1, "default": def, "maximum": max}
	}
	add := func(name, desc string, hints *toolAnnotations, props map[string]any, required ...string) {
		schema := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			schema["required"] = required
		}
		tools = append(tools, toolDefinition{Name: name, Description: desc, InputSchema: schema, Annotations: hints})
	}
	entity := map[string]any{"kind": map[string]any{"type": "string", "enum": []string{"persona", "skill", "team"}}, "id": str}
	add("meta_list_entities", "List Harness definitions by kind or all.", ro, map[string]any{"kind": map[string]any{"type": "string", "enum": []string{"", "all", "persona", "skill", "team"}}})
	add("meta_get_entity", "Read a definition including its source path and raw content.", ro, entity, "kind", "id")
	add("meta_delete_entity", "Delete an unused definition, including bundled files for a skill.", destructive, entity, "kind", "id")
	add("meta_model_insights", "Read live model capabilities, quota, observed turn metrics and notes. Defaults to 30d.", ro, map[string]any{"range": map[string]any{"type": "string", "enum": []string{"7d", "30d", "90d", "365d", "all"}}, "backend": str, "role_tag": str})
	add("meta_upsert_model_note", "Replace a model's portable note. Never include credentials or user paths.", rw, map[string]any{"backend": str, "model_id": str, "role_tags": map[string]any{"type": "array", "items": str}, "strengths": str, "caveats": str, "quota_tips": str}, "backend", "model_id")
	if !chat {
		return tools
	}
	add("run_start", "Start a team asynchronously in the chat workspace unless cwd is supplied. End your turn immediately after launching teams.", rw, map[string]any{
		"team_id": str, "goal": str, "context_paths": map[string]any{"type": "array", "items": str}, "cwd": str, "autonomy": str, "unattended": boolean, "max_wall_time": str, "max_total_turns": map[string]any{"type": "integer", "minimum": 1},
	}, "team_id", "goal")
	add("run_list", "List recent runs, optionally filtered by source chat and status.", ro, map[string]any{"only_mine": boolean, "status": str, "limit": number(20, 100)})
	add("run_inspect", "Inspect run state, artifacts, open questions, approvals and recent events.", ro, map[string]any{"run_id": str, "tail_events": number(12, 30)}, "run_id")
	add("run_read_artifact", "Read an artifact from a run's board.", ro, map[string]any{"run_id": str, "name": str}, "run_id", "name")
	add("run_send", "Answer a question or send a follow-up task. Target the asking agent with to_agent.", rw, map[string]any{"run_id": str, "message": str, "to_agent": str, "interrupt": boolean}, "run_id", "message")
	add("run_control", "Control a run. resolve_permission requires agent_id, request_id and allow.", destructive, map[string]any{
		"run_id": str, "action": map[string]any{"type": "string", "enum": []string{"pause", "resume", "wrapup", "stop", "set_autonomy", "resolve_permission"}},
		"agent_id": str, "autonomy": str, "request_id": str, "allow": boolean,
	}, "run_id", "action")
	add("run_wait", "Wait once for completion, pause or input. Prefer automatic wakeups. Never poll.", ro, map[string]any{
		"run_ids": map[string]any{"type": "array", "items": str, "minItems": 1}, "timeout_seconds": number(30, 120),
	}, "run_ids")
	return tools
}

func callCuratorTool(ctx context.Context, coord CuratorCoordinator, agent AgentContext, name string, raw json.RawMessage) (any, error) {
	switch name {
	case "meta_model_insights":
		var a struct {
			Range, Backend string
			RoleTag        string `json:"role_tag"`
		}
		if err := decodeToolArgs(raw, &a); err != nil {
			return nil, err
		}
		return coord.ModelInsights(ctx, a.Range, a.Backend, a.RoleTag)
	case "meta_upsert_model_note":
		var note config.ModelNote
		if err := decodeToolArgs(raw, &note); err != nil {
			return nil, err
		}
		return coord.UpsertModelNote(note)
	case "meta_list_entities", "meta_get_entity", "meta_delete_entity":
		var a struct{ Kind, ID string }
		if err := decodeToolArgs(raw, &a); err != nil {
			return nil, err
		}
		if name == "meta_list_entities" {
			return coord.ListMetaEntities(a.Kind)
		}
		kind, err := config.NormalizeEntityKind(a.Kind)
		if err != nil {
			return nil, err
		}
		if name == "meta_get_entity" {
			return coord.GetMetaEntity(kind, a.ID)
		}
		if err := coord.DeleteMetaEntity(ctx, agent, kind, a.ID); err != nil {
			return nil, err
		}
		return map[string]string{"status": "deleted", "kind": kind, "id": a.ID}, nil
	case "run_start":
		var a RunStartArgs
		if err := decodeToolArgs(raw, &a); err != nil {
			return nil, err
		}
		r, err := coord.StartChatRun(ctx, agent.ChatID, a)
		if err != nil {
			return nil, err
		}
		return map[string]any{"run_id": r.ID, "team_id": r.TeamID, "team_name": r.TeamName, "status": r.Status, "cwd": r.Cwd,
			"instruction": "Run started asynchronously. Unless you need to start another parallel run right now, END YOUR TURN IMMEDIATELY without polling — Harness will automatically wake you when this run completes, fails, stops, or needs input."}, nil
	case "run_list":
		var a struct {
			OnlyMine bool `json:"only_mine"`
			Status   string
			Limit    int
		}
		if err := decodeToolArgs(raw, &a); err != nil {
			return nil, err
		}
		return coord.ListChatRuns(agent.ChatID, a.OnlyMine, a.Status, a.Limit)
	case "run_inspect":
		var a struct {
			RunID string `json:"run_id"`
			Tail  int    `json:"tail_events"`
		}
		if err := decodeToolArgs(raw, &a); err != nil {
			return nil, err
		}
		return coord.InspectRun(a.RunID, a.Tail)
	case "run_read_artifact":
		var a struct {
			RunID string `json:"run_id"`
			Name  string
		}
		if err := decodeToolArgs(raw, &a); err != nil {
			return nil, err
		}
		return coord.ReadRunArtifact(a.RunID, a.Name)
	case "run_send":
		var a struct {
			RunID     string `json:"run_id"`
			ToAgent   string `json:"to_agent"`
			Message   string
			Interrupt bool
		}
		if err := decodeToolArgs(raw, &a); err != nil {
			return nil, err
		}
		if err := coord.SendRunMessage(ctx, a.RunID, a.Message, a.ToAgent, a.Interrupt); err != nil {
			return nil, err
		}
		return map[string]string{"run_id": a.RunID, "status": "sent", "instruction": "End your turn without polling."}, nil
	case "run_control":
		var a RunControlArgs
		if err := decodeToolArgs(raw, &a); err != nil {
			return nil, err
		}
		if err := coord.ControlRun(ctx, a); err != nil {
			return nil, err
		}
		return map[string]string{"run_id": a.RunID, "action": a.Action, "status": "ok"}, nil
	case "run_wait":
		var a struct {
			RunIDs  []string `json:"run_ids"`
			Timeout int      `json:"timeout_seconds"`
		}
		if err := decodeToolArgs(raw, &a); err != nil {
			return nil, err
		}
		return coord.WaitChatRuns(ctx, agent.ChatID, a.RunIDs, a.Timeout)
	}
	return nil, fmt.Errorf("unknown tool %q", name)
}
