package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/mcp"
	"harness/internal/store"
)

const dynamicYAML = `
id: dynamic
name: Dynamic
entry: lead
topology:
  mode: directed
defaults:
  stop_condition: timer
  autonomy: supervised
  budgets:
    max_wall_time: 5m
    max_concurrency: 2
    max_total_turns: 10
    max_active_processes: 2
members:
  - id: lead
    persona: lead-persona
    can_complete: true
    can_spawn: true
    max_spawned_children: 1
    allowed_spawn_personas: [reviewer-persona]
`

func startDynamic(t *testing.T, ctx context.Context, mock *adapter.MockAdapter, yaml string) (*Engine, *config.Workspace, *store.Store, string) {
	t.Helper()
	eng, ws, st, _ := setupTestEngine(t, mock)
	if _, err := ws.UpsertEntity("team", "dynamic", yaml); err != nil {
		t.Fatal(err)
	}
	rec, err := eng.StartRun(ctx, StartRunParams{TeamID: "dynamic", Goal: "check"})
	if err != nil {
		t.Fatal(err)
	}
	if rec.TopologyRev < 1 || rec.Topology.Entry != "lead" || rec.Agents["lead"].Origin != "static" {
		t.Fatalf("bad initial topology %+v", rec)
	}
	return eng, ws, st, rec.ID
}

func TestDynamicLiveDrainResumeAndRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	mock := adapter.NewMockAdapter(nil)
	started := make(chan string, 1)
	stopped := make(chan struct{})
	mock.SetAgentScript("worker", func(turn context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		started <- in.Config.CoordinationMCP.BearerToken
		<-turn.Done()
		close(stopped)
		return adapter.MockTurnOutput{}, turn.Err()
	})
	eng, ws, st, id := startDynamic(t, ctx, mock, dynamicYAML)
	args := AddRunMemberParams{SpawnMemberArgs: mcp.SpawnMemberArgs{RoleID: "worker", Persona: "reviewer-persona", InitialTask: "start", Skills: []string{"bench-skill"}}}
	added, err := eng.AddRunMember(ctx, id, args)
	if err != nil {
		t.Fatal(err)
	}
	if added.TopologyRev != 2 || !slices.Equal(added.Topology.Adjacency["lead"], []string{"worker"}) {
		t.Fatal(added.Topology)
	}
	var token string
	select {
	case token = <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := eng.SendUserMessage(ctx, id, "worker", "pending", false); err != nil {
		t.Fatal(err)
	}
	removed, err := eng.RemoveRunMember(ctx, id, "worker", "done")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("returned before worker stopped")
	}
	if _, ok := eng.mcpSrv.LookupToken(token); ok {
		t.Fatal("token still valid")
	}
	w := findMember(removed.Topology, "worker")
	if removed.TopologyRev != 3 || w.RetiredAt == nil || w.RetireReason != "done" || !slices.Equal(w.LastPeers, []string{"lead"}) || len(removed.Topology.Adjacency) != 1 || len(removed.Topology.Adjacency["lead"]) != 0 {
		t.Fatal(removed.Topology)
	}
	if _, err := eng.AddRunMember(ctx, id, args); err == nil {
		t.Fatal("retired ID reused")
	}
	if err := eng.SendUserMessage(ctx, id, "worker", "again", false); err == nil {
		t.Fatal("retired DM")
	}
	if _, err := eng.PauseRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	args.RoleID = "parked"
	if _, err := eng.AddRunMember(ctx, id, args); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RemoveRunMember(ctx, id, "parked", ""); err != nil {
		t.Fatal(err)
	}
	boxes, err := ReconstructUndeliveredMessages(st, id)
	if err != nil || len(boxes["parked"]) != 0 || len(boxes["lead"]) == 0 {
		t.Fatalf("inboxes %+v %v", boxes, err)
	}
	args.RoleID = "new"
	if _, err := eng.AddRunMember(ctx, id, args); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.UpdateRunMember(ctx, id, "new", store.RunMemberOverride{Model: "new-model"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.UpsertEntity("team", "dynamic", strings.ReplaceAll(dynamicYAML, "lead\n", "replacement\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MutateRun(id, func(r *store.RunRecord) error { r.Status = store.RunStatusRunning; return nil }); err != nil {
		t.Fatal(err)
	}
	recovered, err := eng.ReconcileInterruptedRuns(ctx)
	if err != nil || len(recovered) != 1 || recovered[0].Agents["worker"].Status != "retired" {
		t.Fatalf("recovery %+v %v", recovered, err)
	}
	rec, err := eng.ResumeRun(ctx, id, "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.TopologyRev != 6 || rec.Agents["new"].Model != "new-model" || rec.Agents["worker"].Status != "retired" {
		t.Fatal(rec)
	}
	rt, err := eng.getActiveRun(id)
	if err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	valid := rt.entryID == "lead" && rt.agents["worker"] == nil && rt.agents["replacement"] == nil && rt.agents["new"] != nil && rt.topology.canSend("new", "lead")
	rt.mu.Unlock()
	if !valid {
		t.Fatal("resume used stale YAML")
	}
	if _, err := eng.PauseRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := eng.SendUserMessage(ctx, id, "worker", "again", false); err == nil {
		t.Fatal("retired recipient woke run")
	}
	if err := eng.SendUserMessage(ctx, id, "new", "continue", false); err != nil {
		t.Fatal(err)
	}
	events, err := st.ReadRunEvents(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	var changes []string
	returned := false
	for _, ev := range events {
		switch ev.Type {
		case "member_added", "member_removed", "topology_updated":
			changes = append(changes, ev.Type)
		case "message_queued":
			if strings.Contains(string(ev.Payload), "Undelivered to retired worker") && strings.Contains(string(ev.Payload), "pending") {
				returned = true
			}
		}
	}
	if !returned || !slices.Equal(changes, []string{"member_added", "topology_updated", "member_removed", "topology_updated", "member_added", "topology_updated", "member_removed", "topology_updated", "member_added", "topology_updated"}) {
		t.Fatalf("returned %t events %v", returned, changes)
	}
}

func TestDynamicTemporaryMCP(t *testing.T) {
	for _, reason := range []string{"reported_to_parent", "ttl_exhausted"} {
		t.Run(reason, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			mock := adapter.NewMockAdapter(nil)
			mock.SetAgentScript("lead", func(turn context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
				if in.AgentTurnIndex == 1 {
					args := map[string]any{"role_id": "helper", "persona": "reviewer-persona", "initial_task": "inspect"}
					if reason == "ttl_exhausted" {
						args["ttl_turns"] = 1
					}
					if msg, bad, err := in.CallMCP(turn, "team_spawn_member", args); bad || err != nil {
						t.Errorf("spawn: %s %v", msg, err)
					}
				} else {
					if !strings.Contains(in.Prompt, "review result") {
						t.Errorf("missing report: %s", in.Prompt)
					}
					if msg, bad, err := in.CallMCP(turn, "team_complete_run", map[string]string{"summary": "done", "status": "success"}); bad || err != nil {
						t.Errorf("complete: %s %v", msg, err)
					}
				}
				return adapter.MockTurnOutput{Text: "ok"}, nil
			})
			mock.SetAgentScript("helper", func(turn context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
				if in.Config.Autonomy != adapter.AutonomySupervised || !strings.Contains(in.Prompt, "inspect") {
					t.Errorf("bad helper prompt or autonomy %s", in.Prompt)
				}
				if reason == "reported_to_parent" {
					if msg, bad, err := in.CallMCP(turn, "team_send", map[string]string{"to": "lead", "summary": "review result"}); bad || err != nil {
						t.Errorf("report: %s %v", msg, err)
					}
				}
				return adapter.MockTurnOutput{Text: "review result"}, nil
			})
			eng, _, _, id := startDynamic(t, ctx, mock, strings.Replace(dynamicYAML, "max_concurrency: 2", "max_concurrency: 1", 1))
			rec, err := eng.WaitForRun(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			h := rec.Agents["helper"]
			if rec.Metrics.TotalTurns != 3 || h.Status != "retired" || h.TurnsCompleted != 1 || h.RetireReason != reason || h.ParentRole != "lead" || h.CanComplete || h.Origin != "spawned" || rec.TopologyRev != 3 {
				t.Fatalf("metrics %+v helper %+v", rec.Metrics, h)
			}
		})
	}
}

func TestDynamicSpawnPolicyAndCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	eng, _, st, id := startDynamic(t, ctx, adapter.NewMockAdapter(nil), dynamicYAML+"    allow_recursive_spawn: true\n")
	rt, err := eng.getActiveRun(id)
	if err != nil {
		t.Fatal(err)
	}
	caller := func(role string) mcp.AgentContext {
		rt.mu.Lock()
		token := rt.agents[role].mcpToken
		rt.mu.Unlock()
		a, ok := eng.mcpSrv.LookupToken(token)
		if !ok {
			t.Fatal("missing credential")
		}
		return a
	}
	lead := caller("lead")
	for _, args := range []mcp.SpawnMemberArgs{
		{RoleID: "x", Persona: "coder-persona", Scope: "permanent"},
		{RoleID: "x", Persona: "reviewer-persona"},
		{RoleID: "x", Persona: "reviewer-persona", TTLTurns: 21, InitialTask: "task"},
		{RoleID: "x", Persona: "reviewer-persona", Scope: "permanent", Skills: []string{"harness-meta"}},
		{RoleID: "x", Persona: "reviewer-persona", Scope: "permanent", WorkspaceAccess: "readwrite"},
	} {
		if err := eng.SpawnTeamMember(ctx, lead, args); err == nil {
			t.Fatalf("unexpectedly accepted %+v", args)
		}
	}
	args := mcp.SpawnMemberArgs{RoleID: "child", Persona: "reviewer-persona", Scope: "permanent"}
	if err := eng.SpawnTeamMember(ctx, lead, args); err != nil {
		t.Fatal(err)
	}
	args.RoleID = "grandchild"
	if err := eng.SpawnTeamMember(ctx, lead, args); err == nil {
		t.Fatal("child limit bypassed")
	}
	child := caller("child")
	if err := eng.SpawnTeamMember(ctx, child, args); err != nil {
		t.Fatal(err)
	}
	grandchild := caller("grandchild")
	if grandchild.CanSpawn || grandchild.CanComplete || child.CanComplete {
		t.Fatal("authority leaked to child")
	}
	if err := eng.RetireTeamMember(ctx, child, "lead", ""); err == nil {
		t.Fatal("entry retired")
	}
	if err := eng.RetireTeamMember(ctx, child, "grandchild", "done"); err != nil {
		t.Fatal(err)
	}
	if err := eng.RetireTeamMember(ctx, lead, "child", "done"); err != nil {
		t.Fatal(err)
	}
	if err := eng.SpawnTeamMember(ctx, child, mcp.SpawnMemberArgs{RoleID: "new", Persona: "reviewer-persona", Scope: "permanent"}); err == nil {
		t.Fatal("retired caller accepted")
	}
	if _, err := eng.PauseRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 31; i++ {
		if _, err := eng.AddRunMember(ctx, id, AddRunMemberParams{ID: fmt.Sprintf("a%d", i), PersonaID: "reviewer-persona"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := eng.AddRunMember(ctx, id, AddRunMemberParams{ID: "overflow", PersonaID: "reviewer-persona"}); err == nil {
		t.Fatal("cap bypassed")
	}
	if _, err := eng.RemoveRunMember(ctx, id, "child", ""); !errors.Is(err, ErrMembershipConflict) {
		t.Fatal(err)
	}
	r, err := st.GetRun(id)
	if err != nil || len(r.Topology.Adjacency) != 32 {
		t.Fatalf("bad cap %v %v", r, err)
	}
}

func TestDynamicMeshRetirementBeforeSlot(t *testing.T) {
	rt, _ := testRuntime(t, 2, config.TeamBudgets{MaxConcurrency: 1})
	e := rt.engine
	e.runs[rt.runID] = rt
	defer delete(e.runs, rt.runID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	added, err := e.AddRunMember(ctx, rt.runID, AddRunMemberParams{ID: "extra", PersonaID: "reviewer-persona"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(added.Topology.Adjacency["extra"], []string{"lead", "worker1"}) {
		t.Fatal(added.Topology)
	}
	old := rt.topology
	rt.sem <- struct{}{}
	defer func() { <-rt.sem }()
	if err := rt.handlePeerSend("worker1", "extra", "claimed", nil); err != nil {
		t.Fatal(err)
	}
	rt.stepDispatch(ctx)
	removed, err := e.RemoveRunMember(ctx, rt.runID, "extra", "cancel before slot")
	if err != nil {
		t.Fatal(err)
	}
	removed.Topology.Adjacency["worker1"][0] = "corrupt"
	if !rt.topology.canSend("worker1", "lead") || !old.canSend("worker1", "extra") || rt.topology.canSend("worker1", "extra") {
		t.Fatal("topology alias")
	}
	boxes, err := ReconstructUndeliveredMessages(e.store, rt.runID)
	if err != nil || len(boxes["extra"]) != 0 || len(boxes["worker1"]) != 1 || !strings.Contains(boxes["worker1"][0].Summary, "claimed") {
		t.Fatalf("lost claimed batch %v %v", boxes, err)
	}
}

func TestDynamicConcurrentSpawnLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	eng, _, st, id := startDynamic(t, ctx, adapter.NewMockAdapter(nil), dynamicYAML)
	rt, err := eng.getActiveRun(id)
	if err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	token := rt.agents["lead"].mcpToken
	rt.mu.Unlock()
	lead, ok := eng.mcpSrv.LookupToken(token)
	if !ok {
		t.Fatal("missing token")
	}
	results := make(chan error, 8)
	for i := 0; i < cap(results); i++ {
		go func(i int) {
			results <- eng.SpawnTeamMember(ctx, lead, mcp.SpawnMemberArgs{RoleID: fmt.Sprintf("helper%d", i), Persona: "reviewer-persona", Scope: "permanent"})
		}(i)
	}
	accepted := 0
	for i := 0; i < cap(results); i++ {
		if err := <-results; err == nil {
			accepted++
		} else if !strings.Contains(err.Error(), "max_spawned_children") {
			t.Error(err)
		}
	}
	rec, err := st.GetRun(id)
	if err != nil || accepted != 1 || rec.TopologyRev != 2 || len(rec.Topology.Members) != 2 || rec.Topology.Members[1].CanSpawn {
		t.Fatalf("spawn cap %d %v %v", accepted, rec, err)
	}
}
