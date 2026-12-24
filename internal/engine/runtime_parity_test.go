package engine

import (
	"context"
	"reflect"
	"testing"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/mcp"
	"harness/internal/store"
)

func TestRuntimeListMembersParity(t *testing.T) {
	rt, _ := testRuntime(t, 25, config.TeamBudgets{})
	meta, err := rt.engine.store.WriteArtifact(rt.runID, "test.md", "summary", "content", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rt.agents["worker1"].status = store.AgentStatusTool
	rt.agents["worker1"].currentTool = "review"
	for _, topology := range []config.TeamTopology{
		{Mode: config.TopologyMesh},
		{Mode: config.TopologyDirected, Edges: []string{"lead <-> worker1", "worker1 -> worker2"}},
	} {
		team := *rt.team
		team.Topology = topology
		adj, err := team.Adjacency()
		if err != nil {
			t.Fatal(err)
		}
		rt.topology = adj
		var want []mcp.MemberStatusView
		for _, id := range rt.memberOrder {
			ag := rt.agents[id]
			want = append(want, mcp.MemberStatusView{
				ID: id, Persona: ag.member.Persona, Status: ag.status, CurrentTool: ag.currentTool,
				CanComplete: ag.member.CanComplete, AllowedPeers: team.AllowedPeers(id),
			})
		}
		for _, caller := range []string{"lead", "worker1", "worker2"} {
			views, peers, artifacts, err := rt.listMembersView(caller)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(artifacts, []store.ArtifactMeta{meta}) {
				t.Fatalf("unexpected artifacts: %+v", artifacts)
			}
			if expected := team.AllowedPeers(caller); !reflect.DeepEqual(peers, expected) {
				t.Fatalf("%s %s: allowed_peers = %#v, want %#v", topology.Mode, caller, peers, expected)
			}
			if len(peers) > 0 {
				peers[0] = "modified" // caller's slice must not alias a member's peers
			}
			if !reflect.DeepEqual(views, want) {
				t.Fatalf("%s %s: member views differ from per-member lookup", topology.Mode, caller)
			}
			views[0].AllowedPeers[0] = "modified"
			if !rt.topology.canSend("lead", "worker1") || rt.topology.canSend("lead", "modified") {
				t.Fatal("mutable member view changed routing")
			}
		}
	}
}

func TestRuntimeSyncAllAgentsParity(t *testing.T) {
	rt, _ := testRuntime(t, 25, config.TeamBudgets{})
	st := rt.engine.store
	want, err := st.GetRun(rt.runID)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range rt.memberOrder {
		ag := rt.agents[id]
		ag.turnsCompleted = i + 1
		ag.usage.TotalTokens = int64(10 + i)
		ag.providerSessionID = "session-" + id
		ag.status = store.AgentStatusHibernated
		mergeAgentSnapshots(want, map[string]store.AgentStateSnapshot{id: rt.snapshotAgentLocked(ag)})
	}
	if err := rt.syncAllAgentsToStore(); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetRun(rt.runID)
	if err != nil {
		t.Fatal(err)
	}
	// Only the times of snapshot capture and disk writes differ.
	want.UpdatedAt = got.UpdatedAt
	for id, snap := range want.Agents {
		snap.UpdatedAt = got.Agents[id].UpdatedAt
		want.Agents[id] = snap
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("stored run differs from merging one snapshot per member")
	}
}

func TestRuntimeLiveChatAndNativeResumeParity(t *testing.T) {
	var prompts []string
	mock := adapter.NewMockAdapter(func(_ context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		prompts = append(prompts, in.Prompt)
		return adapter.MockTurnOutput{Text: "ok"}, nil
	})
	e, _, st, _ := setupTestEngine(t, mock)
	ctx := context.Background()
	chat, err := e.CreateChat(ctx, CreateChatParams{Backend: "mock", Model: "mock-fast"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"start", "live", "resume"}
	for i, text := range want {
		if i == 2 {
			e.getOrCreateChatRuntime(chat.ID).closeSession()
		}
		if _, err := e.SendChatMessage(ctx, chat.ID, text); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := st.GetChat(chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	starts := mock.StartRecords()
	if len(starts) != 2 || rec.ProviderSessionID == "" || starts[0].AssignedSessionID != rec.ProviderSessionID ||
		starts[1].ResumeProviderSessionID != rec.ProviderSessionID || starts[1].BootstrapBrief != "" {
		t.Fatalf("unexpected session history: %+v", starts)
	}
	if rec.TurnCount != len(want) || !reflect.DeepEqual(prompts, want) {
		t.Fatalf("got %d turns with prompts %q", rec.TurnCount, prompts)
	}
}

func TestRuntimeTopologyAndMemberLifetime(t *testing.T) {
	rt, mock := testRuntime(t, 3, config.TeamBudgets{MaxActiveProcesses: 1})
	ctx := context.Background()
	// The live run must keep its original mesh even if the source changes.
	rt.team.Topology = config.TeamTopology{Mode: config.TopologyDirected}
	if err := rt.handlePeerSend("worker1", "worker2", "message", nil); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"lead", "lead"}, {"unknown", "lead"}, {"lead", "unknown"}} {
		if err := rt.handlePeerSend(pair[0], pair[1], "invalid", nil); err == nil {
			t.Fatalf("accepted invalid route %q", pair)
		}
	}
	for _, id := range rt.memberOrder {
		ag := rt.agents[id]
		reg, ok := rt.engine.mcpSrv.LookupToken(ag.mcpToken)
		if !ok || reg.AgentID != id || reg.RunID != rt.runID || reg.CanComplete != (id == rt.entryID) {
			t.Fatalf("wrong registration for %s", id)
		}
		if _, _, err := rt.prepareAgentSession(ctx, ag); err != nil {
			t.Fatal(err)
		}
	}
	if mock.PeakActiveSessions() != 1 {
		t.Fatalf("peak sessions %d", mock.PeakActiveSessions())
	}
	rt.finalizeRun(store.RunStatusStopped, "test", "", nil)
	if mock.ActiveSessions() != 0 {
		t.Fatal("session survived finalization")
	}
	for _, ag := range rt.agents {
		if ag.session != nil || ag.providerSessionID == "" {
			t.Fatalf("invalid detached session for %s", ag.id)
		}
		if _, ok := rt.engine.mcpSrv.LookupToken(ag.mcpToken); ok {
			t.Fatalf("registration survived finalization for %s", ag.id)
		}
	}
}
