package engine

import (
	"time"

	"harness/internal/config"
	"harness/internal/store"
)

func topologyMember(m config.TeamMember) store.RunTopologyMember {
	return store.RunTopologyMember{
		ID: m.ID, PersonaID: m.Persona, Tier: m.Tier, Backend: m.Backend, Model: m.Model, Effort: m.Effort,
		Autonomy: string(m.Autonomy), WorkspaceMode: string(m.WorkspaceMode), WorkspaceAccess: string(m.WorkspaceAccess),
		SessionScope: string(m.SessionScope), ResetTurns: m.ResetTurns, Skills: m.Skills,
		CanComplete: m.CanComplete, CanSpawn: m.CanSpawn, MaxSpawnedChildren: m.MaxSpawnedChildren,
		AllowedSpawnPersonas: m.AllowedSpawnPersonas, AllowRecursiveSpawn: m.AllowRecursiveSpawn,
		Origin: store.MemberOriginStatic, Scope: store.MemberScopePermanent, AddedAt: time.Now().UTC(),
	}
}

func initialTopology(team *config.Team) (*store.RunTopology, error) {
	adj, err := team.Adjacency()
	if err != nil {
		return nil, err
	}
	mode := team.Topology.Mode
	if mode == "" {
		mode = config.TopologyDirected
	}
	top := &store.RunTopology{Entry: team.Entry, Mode: string(mode), Adjacency: adj}
	for _, m := range team.Members {
		top.Members = append(top.Members, topologyMember(m))
	}
	return top, nil
}

// Keep team defaults and external MCP definitions in configuration. Membership,
// including spawn authority, belongs to the run once it has been created.
func runTeam(team *config.Team, top *store.RunTopology) *config.Team {
	if top == nil {
		return team
	}
	t := *team
	t.Entry = top.Entry
	t.Members = nil
	for _, m := range top.Members {
		if m.RetiredAt != nil {
			continue
		}
		member := config.TeamMember{
			ID: m.ID, Persona: m.PersonaID, Tier: m.Tier, Backend: m.Backend, Model: m.Model, Effort: m.Effort,
			Autonomy: config.AutonomyMode(m.Autonomy), WorkspaceMode: config.WorkspaceMode(m.WorkspaceMode),
			WorkspaceAccess: config.WorkspaceAccess(m.WorkspaceAccess), SessionScope: config.SessionScope(m.SessionScope),
			ResetTurns: m.ResetTurns, Skills: m.Skills, CanComplete: m.CanComplete, CanSpawn: m.CanSpawn,
			MaxSpawnedChildren: m.MaxSpawnedChildren, AllowedSpawnPersonas: m.AllowedSpawnPersonas,
			AllowRecursiveSpawn: m.AllowRecursiveSpawn,
		}
		if base, ok := team.MemberByID(m.ID); ok && m.Origin == store.MemberOriginStatic {
			member.MCPServers = base.MCPServers
		}
		t.Members = append(t.Members, member)
	}
	return &t
}

func findMember(top *store.RunTopology, id string) *store.RunTopologyMember {
	if top != nil {
		for i := range top.Members {
			if top.Members[i].ID == id {
				return &top.Members[i]
			}
		}
	}
	return nil
}

// Record explicit settings without pinning tier defaults to one profile set.
// Autonomy remains a runtime override so "inherit" can restore the base mode.
func applyTopologyOverride(top *store.RunTopology, id string, ov store.RunMemberOverride) {
	m := findMember(top, id)
	if m == nil {
		return
	}
	if ov.PersonaID != "" {
		m.PersonaID = ov.PersonaID
	}
	if ov.Backend != "" {
		m.Backend = ov.Backend
	}
	if ov.Model != "" {
		m.Model = ov.Model
	}
	if ov.Effort != "" {
		m.Effort = ov.Effort
	}
	if ov.Skills != nil {
		m.Skills = *ov.Skills
	}
}
