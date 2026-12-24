package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"harness/internal/config"
	"harness/internal/mcp"
	"harness/internal/store"
)

// ListMetaEntities deliberately omits prompts, scripts and environment configuration.
func (e *Engine) ListMetaEntities(kind string) (map[string]any, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "" && kind != "all" {
		var err error
		kind, err = config.NormalizeEntityKind(kind)
		if err != nil {
			return nil, err
		}
	} else {
		kind = ""
	}
	out := map[string]any{}
	if kind == "" || kind == config.KindPersona {
		items := []map[string]any{}
		for _, p := range e.ws.ListPersonas() {
			items = append(items, map[string]any{
				"id": p.ID, "name": p.Name, "description": p.Description, "default_tier": p.DefaultTier, "default_effort": p.DefaultEffort,
				"default_autonomy": p.DefaultAutonomy, "workspace_access": p.WorkspaceAccess, "suggested_skills": p.SuggestedSkills,
			})
		}
		out["personas"] = items
	}
	if kind == "" || kind == config.KindSkill {
		items := []map[string]string{}
		for _, s := range e.ws.ListSkills() {
			items = append(items, map[string]string{"id": s.ID, "name": s.Name, "description": s.Description})
		}
		out["skills"] = items
	}
	if kind == "" || kind == config.KindTeam {
		items := []map[string]any{}
		for _, t := range e.ws.ListTeams() {
			members := make([]map[string]any, 0, len(t.Members))
			for _, m := range t.Members {
				members = append(members, map[string]any{"id": m.ID, "persona": m.Persona, "tier": m.Tier, "can_complete": m.CanComplete})
			}
			items = append(items, map[string]any{"id": t.ID, "name": t.Name, "description": t.Description, "entry": t.Entry, "members": members})
		}
		out["teams"] = items
	}
	return out, nil
}

func (e *Engine) GetMetaEntity(kind, id string) (map[string]string, error) {
	content, path, err := e.ws.GetEntityRaw(kind, id)
	if err != nil {
		return nil, err
	}
	return map[string]string{"kind": kind, "id": id, "content": content, "path": path}, nil
}

func (e *Engine) DeleteMetaEntity(_ context.Context, agent mcp.AgentContext, kind, id string) error {
	kind, err := config.NormalizeEntityKind(kind)
	if err != nil {
		return err
	}
	if kind == config.KindTeam {
		// Serialize the check and deletion with creation and reactivation of runs.
		e.teamMu.Lock()
		defer e.teamMu.Unlock()
		e.wakeMu.Lock()
		defer e.wakeMu.Unlock()
		e.runsMu.Lock()
		for _, rt := range e.runs {
			if rt.team.ID == id {
				e.runsMu.Unlock()
				return fmt.Errorf("cannot delete team %q: active run %s", id, rt.runID)
			}
		}
		e.runsMu.Unlock()
		runs, err := e.store.ListRuns()
		if err != nil {
			return err
		}
		for _, r := range runs {
			if r.TeamID == id && !r.Status.IsTerminal() {
				return fmt.Errorf("cannot delete team %q: run %s is %s", id, r.ID, r.Status)
			}
		}
	}
	if err := e.ws.DeleteEntity(kind, id); err != nil {
		return err
	}
	payload := map[string]string{"kind": kind, "id": id}
	if agent.IsTeamRun {
		_, err = e.store.AppendRunEvent(agent.RunID, "meta_entity_deleted", agent.AgentID, payload)
	} else {
		_, err = e.store.AppendChatEvent(agent.ChatID, "meta_entity_deleted", "assistant", payload)
	}
	return err
}

func (e *Engine) StartChatRun(ctx context.Context, chatID string, a mcp.RunStartArgs) (*store.RunRecord, error) {
	chat, err := e.store.GetChat(chatID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Cwd) == "" {
		a.Cwd = chat.Cwd
		if a.ContextPaths == nil {
			a.ContextPaths = chat.ContextPaths
		}
	}
	if a.MaxWallTime != "" {
		if d, err := time.ParseDuration(a.MaxWallTime); err != nil || d <= 0 {
			return nil, fmt.Errorf("invalid max_wall_time %q", a.MaxWallTime)
		}
	}
	if a.MaxTotalTurns < 0 {
		return nil, fmt.Errorf("invalid max_total_turns")
	}
	return e.StartRun(ctx, StartRunParams{
		TeamID: a.TeamID, Goal: a.Goal, Cwd: a.Cwd, ContextPaths: a.ContextPaths, SourceChatID: chatID, OrchestratedByChat: true,
		Autonomy: a.Autonomy, Unattended: a.Unattended, MaxWallTime: a.MaxWallTime, MaxTotalTurns: a.MaxTotalTurns,
	})
}

func (e *Engine) linkChatRun(r *store.RunRecord) error {
	if _, err := e.store.MutateChat(r.SourceChatID, func(c *store.ChatRecord) error {
		c.PromotedRunIDs = append(c.PromotedRunIDs, r.ID)
		return nil
	}); err != nil {
		return err
	}
	_, err := e.store.AppendChatEvent(r.SourceChatID, "chat_spawned_run", "assistant", map[string]any{
		"run_id": r.ID, "team_id": r.TeamID, "team_name": r.TeamName, "goal": r.Goal, "cwd": r.Cwd, "status": r.Status,
	})
	return err
}

func runSummary(r *store.RunRecord, chatID string) map[string]any {
	return map[string]any{
		"run_id": r.ID, "team_id": r.TeamID, "team_name": r.TeamName, "goal": r.Goal, "cwd": r.Cwd, "status": r.Status,
		"source_chat_id": r.SourceChatID, "orchestrated_by_chat": r.OrchestratedByChat, "spawned_by_this_chat": r.SourceChatID == chatID,
		"completion_status": r.CompletionStatus, "final_summary": r.FinalSummary, "metrics": r.Metrics, "created_at": r.CreatedAt, "updated_at": r.UpdatedAt,
	}
}

func (e *Engine) ListChatRuns(chatID string, onlyMine bool, status string, limit int) ([]map[string]any, error) {
	runs, err := e.store.ListRuns()
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	out := []map[string]any{}
	for i := range runs {
		r := &runs[i]
		if (onlyMine && r.SourceChatID != chatID) || (status != "" && string(r.Status) != status) {
			continue
		}
		out = append(out, runSummary(r, chatID))
		if len(out) >= min(limit, 100) {
			break
		}
	}
	return out, nil
}

func (e *Engine) InspectRun(runID string, tail int) (map[string]any, error) {
	r, err := e.store.GetRun(runID)
	if err != nil {
		return nil, err
	}
	artifacts, err := e.store.ListArtifacts(runID)
	if err != nil {
		return nil, err
	}
	events, err := e.store.ReadRunEvents(runID, 0)
	if err != nil {
		return nil, err
	}
	if tail <= 0 {
		tail = 12
	}
	tail = min(tail, 30)
	important := events[:0]
	var question map[string]any
	type permission struct {
		AgentID   string          `json:"agent_id"`
		RequestID string          `json:"request_id"`
		ToolName  string          `json:"tool_name"`
		Title     string          `json:"title"`
		Args      json.RawMessage `json:"args"`
	}
	pending := []permission{}
	for _, ev := range events {
		switch ev.Type {
		case "thought_delta", "text_delta", "tool_call_update", "usage_update":
			continue
		case "agent_asked_user":
			var p struct {
				Question   string
				Unattended bool
			}
			if !r.Status.IsTerminal() && json.Unmarshal(ev.Payload, &p) == nil && !p.Unattended && r.Agents[ev.AgentID].Status == store.AgentStatusWaitingUser {
				question = map[string]any{"agent_id": ev.AgentID, "question": p.Question, "timestamp": ev.Timestamp}
			}
		case "run_waiting_user":
			if r.Status == store.RunStatusWaitingUser {
				question = map[string]any{"agent_id": ev.AgentID, "question": lastTurnText(important, ev.AgentID), "timestamp": ev.Timestamp}
			}
		case "user_message":
			if question["agent_id"] == ev.AgentID {
				question = nil
			}
		case "permission_requested":
			var p permission
			if !r.Status.IsTerminal() && json.Unmarshal(ev.Payload, &p) == nil && p.RequestID != "" {
				p.AgentID = ev.AgentID
				pending = append(pending, p)
			}
		case "permission_resolved":
			var p struct {
				RequestID  string     `json:"request_id"`
				Permission permission `json:"permission"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil {
				if p.RequestID == "" {
					p.RequestID = p.Permission.RequestID
				}
				for i, v := range pending {
					if v.AgentID == ev.AgentID && v.RequestID == p.RequestID {
						pending = append(pending[:i], pending[i+1:]...)
						break
					}
				}
			}
		}
		important = append(important, ev)
	}
	return map[string]any{"run": r, "artifacts": artifacts, "pending_question": question, "pending_permissions": pending, "tail_events": important[max(0, len(important)-tail):]}, nil
}

func lastTurnText(events []store.Event, agentID string) string {
	for i := len(events) - 1; i >= 0; i-- {
		if ev := events[i]; ev.AgentID == agentID && ev.Type == "turn_completed" {
			var p struct{ Text string }
			if json.Unmarshal(ev.Payload, &p) == nil {
				return truncateRunes(p.Text, 600)
			}
		}
	}
	return ""
}

func (e *Engine) ReadRunArtifact(runID, name string) (store.Artifact, error) {
	return e.store.ReadArtifact(runID, name)
}

func (e *Engine) SendRunMessage(ctx context.Context, runID, message, toAgent string, interrupt bool) error {
	return e.SendUserMessage(ctx, runID, toAgent, message, interrupt)
}

func (e *Engine) WrapUpRun(ctx context.Context, runID string) error {
	return e.WrapUpNow(ctx, runID)
}

func (e *Engine) ControlRun(ctx context.Context, a mcp.RunControlArgs) error {
	var err error
	switch a.Action {
	case "pause":
		_, err = e.PauseRun(ctx, a.RunID)
	case "resume":
		_, err = e.ResumeRun(ctx, a.RunID, "")
	case "wrapup":
		err = e.WrapUpRun(ctx, a.RunID)
	case "stop":
		err = e.StopRun(ctx, a.RunID)
	case "set_autonomy":
		_, err = e.SetRunAutonomy(ctx, a.RunID, a.AgentID, a.Autonomy)
	case "resolve_permission":
		if a.AgentID == "" || a.RequestID == "" || a.Allow == nil {
			return fmt.Errorf("agent_id, request_id and allow are required")
		}
		err = e.ResolveRunPermission(ctx, a.RunID, a.AgentID, a.RequestID, *a.Allow)
	default:
		return fmt.Errorf("unsupported run action %q", a.Action)
	}
	return err
}

// WaitChatRuns yields the current workspace only during a synchronous wait.
// Reacquisition belongs to the turn, which may outlive the MCP request.
func (e *Engine) WaitChatRuns(ctx context.Context, chatID string, runIDs []string, timeoutSeconds int) (result map[string]any, err error) {
	if len(runIDs) == 0 {
		return nil, fmt.Errorf("run_ids must not be empty")
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = 30
	}
	rt := e.getOrCreateChatRuntime(chatID)
	rt.mu.Lock()
	unlock, cwd, ro, turnCtx := rt.wsUnlock, rt.wsRoots, rt.wsLockReadOnly, rt.wsTurnCtx
	if turnCtx != nil && unlock == nil {
		rt.mu.Unlock()
		return nil, fmt.Errorf("another run_wait is already in progress")
	}
	rt.wsUnlock = nil
	rt.mu.Unlock()
	var turnDone <-chan struct{}
	if unlock != nil {
		unlock()
		turnDone = turnCtx.Done()
		defer func() {
			// A cancelled turn is unwinding and no longer needs the workspace.
			if turnCtx.Err() != nil {
				result, err = nil, turnCtx.Err()
				return
			}
			release, lockErr := e.wsLocks.acquireRoots(turnCtx, cwd, ro)
			if lockErr != nil {
				if err == nil {
					err = lockErr
				}
				return
			}
			rt.mu.Lock()
			if rt.wsTurnCtx == turnCtx {
				rt.wsUnlock = release
			} else {
				release()
			}
			rt.mu.Unlock()
		}()
	}

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(time.Duration(min(timeoutSeconds, 120)) * time.Second)
	defer timer.Stop()
	timedOut := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		runs := make([]map[string]any, 0, len(runIDs))
		triggered := []string{}
		for _, id := range runIDs {
			r, err := e.store.GetRun(id)
			if err != nil {
				return nil, err
			}
			view := runSummary(r, chatID)
			runs = append(runs, view)
			if r.Status.IsTerminal() || r.Status == store.RunStatusWaitingUser || strings.HasPrefix(string(r.Status), "paused") {
				triggered = append(triggered, id)
				continue
			}
			for agentID, ag := range r.Agents {
				if ag.Status == store.AgentStatusWaitingUser || ag.Status == store.AgentStatusWaitingApproval {
					view["agent_id"], view["agent_status"] = agentID, ag.Status
					triggered = append(triggered, id)
					break
				}
			}
		}
		if len(triggered) > 0 && turnCtx != nil {
			// Consume only the events observed by this wait. Keep concurrent updates
			// for other agents or later states of the same run.
			rt.mu.Lock()
			if rt.wsTurnCtx == turnCtx {
				rt.pendingNotifications = slices.DeleteFunc(rt.pendingNotifications, func(n CuratorNotification) bool {
					for _, v := range runs {
						if v["run_id"] != n.RunID {
							continue
						}
						if v["agent_id"] != nil {
							return v["agent_id"] == n.AgentID && v["agent_status"] == n.Status
						}
						return v["status"] == store.RunStatus(n.Status)
					}
					return false
				})
			}
			rt.mu.Unlock()
		}
		if timedOut || len(triggered) > 0 {
			return map[string]any{"timed_out": len(triggered) == 0, "triggered_run_ids": triggered, "runs": runs}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-turnDone:
			return nil, turnCtx.Err()
		case <-e.lifetime.Done():
			return nil, e.lifetime.Err()
		case <-ticker.C:
		case <-timer.C:
			timedOut = true
		}
	}
}

func (e *Engine) UpsertModelNote(note config.ModelNote) (config.ModelNote, error) {
	saved, err := e.ws.UpsertModelNote(note)
	if err == nil {
		e.store.NotifyModelNotes()
	}
	return saved, err
}
