package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestLoadOverridesAndMemberResolution(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HARNESS_HOME", home)

	resolvedHome, err := ResolveHome()
	if err != nil {
		t.Fatalf("ResolveHome: %v", err)
	}
	if resolvedHome != home {
		t.Fatalf("expected %s, got %s", home, resolvedHome)
	}

	if _, err := EnsureHome(""); err != nil {
		t.Fatalf("EnsureHome: %v", err)
	}

	ws, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Write local.env and local.yaml overrides.
	if err := os.WriteFile(filepath.Join(home, "local.env"), []byte("# secrets\nDEPLOY_HOST=\"10.0.0.5\"\nexport SSH_USER=ubuntu # comment\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	localYAML := `
server:
  port: 4999
default_profile_set: "hybrid-agy-codex"
binaries:
  agy: "/opt/bin/agy"
  codex: "/opt/bin/codex"
`
	if err := os.WriteFile(filepath.Join(home, "local.yaml"), []byte(localYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := ws.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	if got := ws.EffectiveServer().Port; got != 4999 {
		t.Fatalf("expected overridden port 4999, got %d", got)
	}
	if got := ws.EffectiveProfileSet(""); got != "hybrid-agy-codex" {
		t.Fatalf("expected overridden profile set hybrid-agy-codex, got %s", got)
	}
	if got := ws.BinaryPath("agy"); got != filepath.FromSlash("/opt/bin/agy") {
		t.Fatalf("expected /opt/bin/agy, got %s", got)
	}
	if got := ws.BinaryPath("codex"); got != filepath.FromSlash("/opt/bin/codex") {
		t.Fatalf("expected /opt/bin/codex, got %s", got)
	}

	// Upsert skill, personas, and team (with CRLF input to verify LF normalization).
	skillMD := "---\r\nname: Deploy Skill\r\ndescription: Deploys service via SSH\r\nrequired_env:\r\n  - DEPLOY_HOST\r\n  - SSH_USER\r\n  - MISSING_KEY\r\n---\r\n\r\nRun deploy.sh.\r\n"
	skillPath, err := ws.UpsertEntity("skill", "deploy-ssh", skillMD)
	if err != nil {
		t.Fatalf("UpsertEntity skill: %v", err)
	}
	rawSkillBytes, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(rawSkillBytes, []byte("\r")) {
		t.Fatalf("expected UpsertEntity to normalize CRLF to LF")
	}

	leadPersona := `---
id: tech-lead
name: Tech Lead
description: Coordinates engineering work
default_tier: frontier
default_effort: high
workspace_access: readonly
preferred_workspace_mode: shared
suggested_skills: []
---
Lead instructions.
`
	if _, err := ws.UpsertEntity("persona", "tech-lead", leadPersona); err != nil {
		t.Fatalf("UpsertEntity tech-lead: %v", err)
	}

	coderPersona := `---
id: impl-coder
name: Implementation Coder
description: Writes production Go code
default_tier: reasoning
default_effort: low
workspace_access: readwrite
preferred_workspace_mode: worktree
---
Coder instructions.
`
	if _, err := ws.UpsertEntity("persona", "impl-coder", coderPersona); err != nil {
		t.Fatalf("UpsertEntity impl-coder: %v", err)
	}

	teamYAML := `
id: feature-team
name: Feature Team
description: Builds and reviews features
entry: lead
topology:
  mode: directed
  edges:
    - lead <-> coder
    - coder -> reviewer
    - reviewer -> lead
defaults:
  autonomy: workspace-auto
  unattended: false
  stop_condition: on_complete
  budgets:
    max_wall_time: 2h
    max_total_turns: 40
    max_tool_calls: 400
    min_quota_remaining_pct: 10
    wrapup_reserve_time: 10m
    wrapup_reserve_turns: 3
    max_concurrency: 2
    max_active_processes: 2
    max_unproductive_pairs: 4
members:
  - id: lead
    persona: tech-lead
    can_complete: true
  - id: coder
    persona: impl-coder
    tier: coder
    session_scope: per_cycle
    skills: [deploy-ssh]
  - id: reviewer
    persona: tech-lead
    backend: agy
    model: "Gemini 4 Hydrogen"
    effort: low
    session_scope: reset_every_n_turns
    reset_turns: 5
`
	if _, err := ws.UpsertEntity("team", "feature-team", teamYAML); err != nil {
		t.Fatalf("UpsertEntity feature-team: %v", err)
	}

	if err := ws.ValidateAll(); err != nil {
		t.Fatalf("ValidateAll expected nil, got: %v", err)
	}

	team, ok := ws.GetTeam("feature-team")
	if !ok {
		t.Fatalf("GetTeam failed")
	}

	// Check topology edges ("lead <-> coder", "coder -> reviewer", "reviewer -> lead")
	if !team.CanSend("lead", "coder") || !team.CanSend("coder", "lead") {
		t.Fatalf("expected bidirectional edge lead <-> coder")
	}
	if !team.CanSend("coder", "reviewer") || team.CanSend("reviewer", "coder") {
		t.Fatalf("expected unidirectional edge coder -> reviewer")
	}

	// 1. Lead has no explicit tier/model -> inherits persona.default_tier = frontier -> agy / Gemini 4 Carbon / high
	resLead, err := ws.ResolveMember(team, "lead", "")
	if err != nil {
		t.Fatal(err)
	}
	if resLead.Backend != "agy" || resLead.Model != "Gemini 4 Carbon" || resLead.Effort != "high" {
		t.Fatalf("unexpected lead resolution: %+v", resLead)
	}
	if resLead.WorkspaceAccess != WorkspaceReadOnly || resLead.WorkspaceMode != WorkspaceShared {
		t.Fatalf("unexpected lead workspace attrs: %+v", resLead)
	}

	// 2. Coder specifies tier: coder in hybrid-agy-codex -> codex / gpt-6.3-astra / medium (overrides persona.default_tier=reasoning)
	resCoder, err := ws.ResolveMember(team, "coder", "")
	if err != nil {
		t.Fatal(err)
	}
	if resCoder.Backend != "codex" || resCoder.Model != "gpt-6.3-astra" || resCoder.Effort != "medium" {
		t.Fatalf("unexpected coder resolution: %+v", resCoder)
	}
	if resCoder.WorkspaceMode != WorkspaceWorktree || resCoder.SessionScope != SessionScopePerCycle {
		t.Fatalf("unexpected coder scope/mode: %+v", resCoder)
	}
	if resCoder.Env["DEPLOY_HOST"] != "10.0.0.5" || resCoder.Env["SSH_USER"] != "ubuntu" {
		t.Fatalf("expected required_env values from local.env, got %+v", resCoder.Env)
	}
	if len(resCoder.MissingEnv) != 1 || resCoder.MissingEnv[0] != "MISSING_KEY" {
		t.Fatalf("expected MISSING_KEY in MissingEnv, got %+v", resCoder.MissingEnv)
	}

	// 3. Reviewer explicitly sets backend/model/effort -> overrides everything
	resRev, err := ws.ResolveMember(team, "reviewer", "")
	if err != nil {
		t.Fatal(err)
	}
	if resRev.Backend != "agy" || resRev.Model != "Gemini 4 Hydrogen" || resRev.Effort != "low" {
		t.Fatalf("unexpected reviewer resolution: %+v", resRev)
	}
	if resRev.ResetTurns != 5 {
		t.Fatalf("expected reset_turns=5, got %d", resRev.ResetTurns)
	}
}

func TestValidationCatchesGraphSecretsCRLFAndTraversal(t *testing.T) {
	home := t.TempDir()
	if _, err := EnsureHome(home); err != nil {
		t.Fatal(err)
	}
	ws, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}

	// Path traversal in UpsertEntity must be blocked.
	if _, err := ws.UpsertEntity("persona", "../escape", "---\nid: escape\nname: X\ndescription: Y\n---\nhi"); err == nil {
		t.Fatalf("expected path traversal id to fail")
	}

	// Doc placeholders like `/home/...` and `sk-...` must NOT cause false positives!
	metaSkill := "---\nname: Meta Docs\ndescription: Explains portability rules\n---\nNever hardcode `/home/...` or `/Users/<user>` or `sk-...` in configs.\n"
	if _, err := ws.UpsertEntity("skill", "harness-meta", metaSkill); err != nil {
		t.Fatalf("doc placeholders should be allowed, got: %v", err)
	}

	// Valid persona
	pMD := "---\nid: base-role\nname: Base\ndescription: Base persona\ndefault_tier: coder\n---\nBody.\n"
	if _, err := ws.UpsertEntity("persona", "base-role", pMD); err != nil {
		t.Fatalf("valid persona failed: %v", err)
	}

	// Disconnected topology and missing can_complete must be rejected by UpsertEntity BEFORE writing to disk.
	badTeam := `
id: broken-team
name: Broken Team
description: Disconnected graph and no completer
entry: a
topology:
  mode: directed
  edges:
    - a -> b
defaults:
  stop_condition: on_complete
members:
  - id: a
    persona: base-role
  - id: b
    persona: base-role
  - id: island
    persona: base-role
`
	if _, err := ws.UpsertEntity("team", "broken-team", badTeam); err == nil {
		t.Fatalf("expected disconnected team without can_complete to fail")
	} else {
		msg := err.Error()
		if !strings.Contains(msg, "can_complete") || !strings.Contains(msg, "unreachable") {
			t.Fatalf("expected both can_complete and unreachable errors, got: %s", msg)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "teams", "broken-team.yaml")); !os.IsNotExist(err) {
		t.Fatalf("invalid team should not have been written to disk")
	}

	// Write a script with CRLF, hardcoded /home/alice, sk- secret, and PRIVATE KEY directly to disk and verify ValidateAll flags all of them.
	scriptDir := filepath.Join(home, "skills", "harness-meta", "scripts")
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badScript := "#!/usr/bin/env bash\r\ncd /home/alice/secret-repo\r\nAPI_KEY=sk-" + "proj-1234567890abcdefghijklmnop\r\n-----BEGIN " + "RSA PRIVATE KEY-----\r\nabc\r\n"
	if err := os.WriteFile(filepath.Join(scriptDir, "bad.sh"), []byte(badScript), 0o755); err != nil {
		t.Fatal(err)
	}

	err = ws.ValidateAll()
	if err == nil {
		t.Fatalf("expected ValidateAll to detect CRLF, /home/alice, sk-proj, and PRIVATE KEY")
	}
	errStr := err.Error()
	for _, needle := range []string{"CRLF", "/home/alice/secret-repo", "API secret", "PRIVATE KEY"} {
		if !strings.Contains(errStr, needle) {
			t.Fatalf("expected ValidateAll error to contain %q, got: %s", needle, errStr)
		}
	}
}

func TestLoadAndValidateStarterTemplates(t *testing.T) {
	tplDir := filepath.Clean("../../templates")
	if _, err := os.Stat(filepath.Join(tplDir, "harness.yaml")); err != nil {
		t.Skip("templates directory not populated yet")
	}
	ws, err := Load(tplDir)
	if err != nil {
		t.Fatalf("Load starter templates: %v", err)
	}
	if err := ws.ValidateAll(); err != nil {
		t.Fatalf("ValidateAll on starter templates failed: %v", err)
	}
	if len(ws.ListPersonas()) == 0 || len(ws.ListSkills()) == 0 || len(ws.ListTeams()) == 0 {
		t.Fatalf("expected non-empty starter entities: personas=%d skills=%d teams=%d", len(ws.ListPersonas()), len(ws.ListSkills()), len(ws.ListTeams()))
	}
}

func TestGranularAutonomyCascadeAndFullAccessAliasValidation(t *testing.T) {
	home := t.TempDir()
	if _, err := EnsureHome(home); err != nil {
		t.Fatal(err)
	}
	ws, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default global autonomy is workspace-auto; harness.yaml -> overridden by local.yaml
	if got := ws.EffectiveDefaultAutonomy(); got != AutonomyWorkspaceAuto {
		t.Fatalf("expected initial EffectiveDefaultAutonomy=workspace-auto, got %q", got)
	}
	hCfg := ws.Harness
	hCfg.DefaultAutonomy = "supervised"
	if err := ws.SaveHarnessConfig(hCfg); err != nil {
		t.Fatal(err)
	}
	if got := ws.EffectiveDefaultAutonomy(); got != AutonomySupervised {
		t.Fatalf("expected harness.yaml default_autonomy=supervised, got %q", got)
	}
	if err := ws.SaveLocalConfig(LocalConfig{DefaultAutonomy: "full-access"}); err != nil {
		t.Fatal(err)
	}
	if got := ws.EffectiveDefaultAutonomy(); got != AutonomyFullAuto {
		t.Fatalf("expected local.yaml default_autonomy=full-access -> full-auto, got %q", got)
	}

	// 2. Personas with default_autonomy (both full-access and supervised)
	execPersona := `---
id: auto-coder
name: Autonomous Coder
description: Executes tasks without prompts
default_tier: coder
default_autonomy: full-access
workspace_access: readwrite
---
Follow safety rules in prompt.
`
	if _, err := ws.UpsertEntity("persona", "auto-coder", execPersona); err != nil {
		t.Fatalf("UpsertEntity auto-coder with default_autonomy=full-access failed: %v", err)
	}

	plainPersona := `---
id: plain-role
name: Plain Role
description: Inherits autonomy from team or global config
default_tier: fast
workspace_access: readonly
---
Audit code.
`
	if _, err := ws.UpsertEntity("persona", "plain-role", plainPersona); err != nil {
		t.Fatalf("UpsertEntity plain-role failed: %v", err)
	}

	// 3. Team testing all cascade levels:
	// - member "coder" inherits persona.default_autonomy = full-access -> full-auto (overrides team.defaults.autonomy = workspace-auto)
	// - member "gatekeeper" explicitly sets member.autonomy = supervised (overrides persona.default_autonomy = full-access)
	// - member "observer" has empty member & persona autonomy -> inherits team.defaults.autonomy = workspace-auto (overrides global local.yaml = full-access)
	teamYAML := `
id: mixed-access-team
name: Mixed Access Team
description: Granular per-role autonomy test
entry: gatekeeper
topology:
  mode: directed
  edges:
    - gatekeeper <-> coder
    - gatekeeper <-> observer
defaults:
  autonomy: workspace-auto
  stop_condition: on_complete
members:
  - id: gatekeeper
    persona: auto-coder
    autonomy: supervised
    can_complete: true
  - id: coder
    persona: auto-coder
  - id: observer
    persona: plain-role
`
	if _, err := ws.UpsertEntity("team", "mixed-access-team", teamYAML); err != nil {
		t.Fatalf("UpsertEntity mixed-access-team failed: %v", err)
	}
	if err := ws.ValidateAll(); err != nil {
		t.Fatalf("ValidateAll expected nil for full-access/supervised configs, got: %v", err)
	}

	team, _ := ws.GetTeam("mixed-access-team")
	resGate, err := ws.ResolveMember(team, "gatekeeper", "")
	if err != nil || resGate.Autonomy != AutonomySupervised {
		t.Fatalf("gatekeeper expected supervised (member override), got %+v err=%v", resGate, err)
	}
	resCoder, err := ws.ResolveMember(team, "coder", "")
	if err != nil || resCoder.Autonomy != AutonomyFullAuto {
		t.Fatalf("coder expected full-auto (from persona default_autonomy: full-access), got %+v err=%v", resCoder, err)
	}
	resObs, err := ws.ResolveMember(team, "observer", "")
	if err != nil || resObs.Autonomy != AutonomyWorkspaceAuto {
		t.Fatalf("observer expected workspace-auto (from team defaults.autonomy), got %+v err=%v", resObs, err)
	}

	// Team with empty defaults.autonomy inherits ws.EffectiveDefaultAutonomy() (full-auto from local.yaml)!
	inheritTeamYAML := `
id: global-inherit-team
name: Global Inherit Team
description: Inherits global default_autonomy
entry: observer
topology:
  mode: directed
members:
  - id: observer
    persona: plain-role
    can_complete: true
`
	if _, err := ws.UpsertEntity("team", "global-inherit-team", inheritTeamYAML); err != nil {
		t.Fatalf("UpsertEntity global-inherit-team: %v", err)
	}
	inheritTeam, _ := ws.GetTeam("global-inherit-team")
	resGlobal, err := ws.ResolveMember(inheritTeam, "observer", "")
	if err != nil || resGlobal.Autonomy != AutonomyFullAuto {
		t.Fatalf("observer in global-inherit-team expected full-auto from local.yaml, got %+v err=%v", resGlobal, err)
	}

	// 4. Invalid autonomy mode in member must be rejected by validation!
	badAutonomyTeam := strings.Replace(inheritTeamYAML, "can_complete: true", "can_complete: true\n    autonomy: bogus-mode", 1)
	if _, err := ws.UpsertEntity("team", "bad-autonomy", badAutonomyTeam); err == nil {
		t.Fatalf("expected invalid member autonomy 'bogus-mode' to fail validation")
	}
}

func TestExternalMCPCatalogAttachmentsOverridesEnvAndValidation(t *testing.T) {
	home := t.TempDir()
	if _, err := EnsureHome(home); err != nil {
		t.Fatal(err)
	}
	ws, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Test MCPAttachment YAML & JSON round-tripping (string reference + inline spec).
	rawJSON := `["playwright", {"name":"inline-http","url":"http://127.0.0.1:9000/mcp","headers":{"X-Env":"test"}}]`
	var jsonAttachments []MCPAttachment
	if err := json.Unmarshal([]byte(rawJSON), &jsonAttachments); err != nil {
		t.Fatalf("UnmarshalJSON MCPAttachment: %v", err)
	}
	if len(jsonAttachments) != 2 || jsonAttachments[0].Ref != "playwright" || jsonAttachments[1].Inline == nil || jsonAttachments[1].Inline.Name != "inline-http" {
		t.Fatalf("unexpected JSON decoded attachments: %+v", jsonAttachments)
	}
	reJSON, err := json.Marshal(jsonAttachments)
	if err != nil {
		t.Fatalf("MarshalJSON MCPAttachment: %v", err)
	}
	var roundtripJSON []MCPAttachment
	if err := json.Unmarshal(reJSON, &roundtripJSON); err != nil || roundtripJSON[0].Ref != "playwright" || roundtripJSON[1].Inline == nil {
		t.Fatalf("JSON roundtrip failed: %s err=%v", string(reJSON), err)
	}
	reYAML, err := yaml.Marshal(jsonAttachments)
	if err != nil {
		t.Fatalf("MarshalYAML MCPAttachment: %v", err)
	}
	var roundtripYAML []MCPAttachment
	if err := yaml.Unmarshal(reYAML, &roundtripYAML); err != nil || roundtripYAML[0].Ref != "playwright" || roundtripYAML[1].Inline == nil {
		t.Fatalf("YAML roundtrip failed: %s err=%v", string(reYAML), err)
	}

	// 2. Define global catalog in harness.yaml, override/supplement in local.yaml, and secrets in local.env.
	if err := ws.SaveLocalEnv(map[string]string{
		"PW_BROWSER":    "chromium",
		"DEVTOOLS_AUTH": "secret-dt-777",
		"DOCS_API_KEY":  "docs-key-999",
	}); err != nil {
		t.Fatal(err)
	}

	hCfg := ws.Harness
	hCfg.MCPServers = map[string]MCPServerSpec{
		"playwright": {
			Command: "npx",
			Args:    []string{"-y", "@playwright/mcp@latest"},
		},
		"remote-docs": {
			URL: "https://docs.example.internal/mcp",
			Headers: map[string]string{
				"Authorization": "Bearer ${DOCS_API_KEY}",
			},
		},
	}
	if err := ws.SaveHarnessConfig(hCfg); err != nil {
		t.Fatal(err)
	}

	// local.yaml overrides playwright args and adds local-devtools!
	if err := ws.SaveLocalConfig(LocalConfig{
		MCPServers: map[string]MCPServerSpec{
			"playwright": {
				Command: "npx",
				Args:    []string{"-y", "@playwright/mcp@latest", "--browser=${PW_BROWSER}"},
				Env: map[string]string{
					"PW_TOKEN": "${DEVTOOLS_AUTH}",
				},
			},
			"local-devtools": {
				URL: "http://127.0.0.1:9222/mcp",
				Headers: map[string]string{
					"X-Devtools-Token": "${DEVTOOLS_AUTH}",
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Create persona, UI skill with catalog refs + inline MCP, and team with member override.
	personaMD := "---\nid: ui-role\nname: UI Role\ndescription: Inspects UI\ndefault_tier: coder\nworkspace_access: readonly\n---\nInspect UI.\n"
	if _, err := ws.UpsertEntity("persona", "ui-role", personaMD); err != nil {
		t.Fatalf("UpsertEntity ui-role: %v", err)
	}

	uiSkillMD := `---
name: ui-inspect
description: Browser UI inspection skill
mcp_servers:
  - playwright
  - remote-docs
  - name: inline-axe
    command: npx
    args: ["-y", "axe-mcp", "--key=${DOCS_API_KEY}"]
---
Use browser tools.
`
	if _, err := ws.UpsertEntity("skill", "ui-inspect", uiSkillMD); err != nil {
		t.Fatalf("UpsertEntity ui-inspect: %v", err)
	}

	teamYAML := `
id: ui-audit-team
name: UI Audit Team
description: Tests targeted external MCP resolution
entry: lead
topology:
  mode: directed
  edges:
    - lead <-> inspector
defaults:
  autonomy: workspace-auto
  stop_condition: on_complete
members:
  - id: lead
    persona: ui-role
    can_complete: true
  - id: inspector
    persona: ui-role
    skills: [ui-inspect]
    mcp_servers:
      - local-devtools
      - name: playwright
        command: custom-pw
        args: ["--headless", "--browser=${PW_BROWSER}"]
        env:
          CUSTOM_ENV: "${DEVTOOLS_AUTH}"
`
	if _, err := ws.UpsertEntity("team", "ui-audit-team", teamYAML); err != nil {
		t.Fatalf("UpsertEntity ui-audit-team: %v", err)
	}
	if err := ws.ValidateAll(); err != nil {
		t.Fatalf("ValidateAll expected nil, got: %v", err)
	}

	team, _ := ws.GetTeam("ui-audit-team")

	// Lead has NO UI skill or mcp_servers -> must resolve 0 external MCPs!
	resLead, err := ws.ResolveMember(team, "lead", "")
	if err != nil {
		t.Fatalf("ResolveMember lead: %v", err)
	}
	if len(resLead.ExternalMCPs) != 0 {
		t.Fatalf("expected 0 external MCPs on lead, got %+v", resLead.ExternalMCPs)
	}

	// Inspector has ui-inspect skill (playwright, remote-docs, inline-axe) + member attachments (local-devtools, override playwright).
	resInsp, err := ws.ResolveMember(team, "inspector", "")
	if err != nil {
		t.Fatalf("ResolveMember inspector: %v", err)
	}
	if len(resInsp.ExternalMCPs) != 4 {
		t.Fatalf("expected 4 deduplicated external MCPs on inspector, got %d: %+v", len(resInsp.ExternalMCPs), resInsp.ExternalMCPs)
	}

	// Verify order, member override on "playwright", inferred types, and ${VAR} expansion!
	pw := resInsp.ExternalMCPs[0]
	if pw.Name != "playwright" || pw.Type != "stdio" || pw.Command != "custom-pw" ||
		len(pw.Args) != 2 || pw.Args[1] != "--browser=chromium" || pw.Env["CUSTOM_ENV"] != "secret-dt-777" {
		t.Fatalf("expected member override + env expansion on playwright, got %+v", pw)
	}
	docs := resInsp.ExternalMCPs[1]
	if docs.Name != "remote-docs" || docs.Type != "http" || docs.Headers["Authorization"] != "Bearer docs-key-999" {
		t.Fatalf("expected remote-docs http spec with expanded header, got %+v", docs)
	}
	axe := resInsp.ExternalMCPs[2]
	if axe.Name != "inline-axe" || axe.Type != "stdio" || len(axe.Args) != 3 || axe.Args[2] != "--key=docs-key-999" {
		t.Fatalf("expected inline-axe stdio spec with expanded arg, got %+v", axe)
	}
	dt := resInsp.ExternalMCPs[3]
	if dt.Name != "local-devtools" || dt.Type != "http" || dt.Headers["X-Devtools-Token"] != "secret-dt-777" {
		t.Fatalf("expected local-devtools from local.yaml catalog, got %+v", dt)
	}

	// Single Chat resolution via ResolveExternalMCPs(skillIDs, nil) uses local.yaml override for playwright.
	chatMCPs, err := ws.ResolveExternalMCPs([]string{"ui-inspect"}, nil)
	if err != nil {
		t.Fatalf("ResolveExternalMCPs chat: %v", err)
	}
	if len(chatMCPs) != 3 || chatMCPs[0].Command != "npx" || chatMCPs[0].Args[2] != "--browser=chromium" || chatMCPs[0].Env["PW_TOKEN"] != "secret-dt-777" {
		t.Fatalf("expected local.yaml playwright in chat resolution, got %+v", chatMCPs)
	}

	// 4. Validation rejections: reserved name "harness", unknown catalog ref, missing command/url, both command & url.
	if _, err := ws.UpsertEntity("skill", "bad-reserved", "---\nname: Bad\ndescription: Bad\nmcp_servers:\n  - name: harness\n    command: npx\n---\nBody.\n"); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("expected reserved name 'harness' to be rejected, got: %v", err)
	}
	if _, err := ws.UpsertEntity("skill", "bad-ref", "---\nname: Bad\ndescription: Bad\nmcp_servers:\n  - nonexistent-mcp\n---\nBody.\n"); err == nil || !strings.Contains(err.Error(), "unknown server") {
		t.Fatalf("expected unknown mcp_servers ref to be rejected, got: %v", err)
	}
	if _, err := ws.UpsertEntity("skill", "bad-empty-spec", "---\nname: Bad\ndescription: Bad\nmcp_servers:\n  - name: broken\n---\nBody.\n"); err == nil || !strings.Contains(err.Error(), "either command") {
		t.Fatalf("expected spec without command or url to be rejected, got: %v", err)
	}
	if _, err := ws.UpsertEntity("skill", "bad-both-spec", "---\nname: Bad\ndescription: Bad\nmcp_servers:\n  - name: both\n    command: npx\n    url: http://127.0.0.1:8080/mcp\n---\nBody.\n"); err == nil || !strings.Contains(err.Error(), "both command and url") {
		t.Fatalf("expected spec with both command and url to be rejected, got: %v", err)
	}
	if _, err := ws.ResolveExternalMCPs(nil, []MCPAttachment{{Ref: "harness"}}); err == nil {
		t.Fatalf("expected ResolveExternalMCPs to reject reserved 'harness' ref")
	}
}

func TestGetEntityRawAndDeleteReferences(t *testing.T) {
	home := t.TempDir()
	if _, err := EnsureHome(home); err != nil {
		t.Fatal(err)
	}
	ws, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ kind, id, content string }{
		{"skill", "demo", "---\nname: Demo\ndescription: A skill\n---\nInstructions\n"},
		{"persona", "helper", "---\nid: helper\nname: Helper\ndescription: A helper\ndefault_tier: coder\nsuggested_skills: [demo]\n---\nHelp.\n"},
		{"team", "bravo", "name: Bravo\ndescription: Test team\nentry: lead\ntopology: {mode: directed}\nmembers: [{id: lead, persona: helper, skills: [demo], can_complete: true}]\n"},
		{"team", "alpha", "name: Alpha\ndescription: Test team\nentry: lead\ntopology: {mode: directed}\nmembers: [{id: lead, persona: helper, skills: [demo], can_complete: true}]\n"},
	} {
		path, err := ws.UpsertEntity(tc.kind, tc.id, tc.content)
		if err != nil {
			t.Fatal(err)
		}
		raw, got, err := ws.GetEntityRaw(tc.kind+"s", tc.id)
		if err != nil || got != path || raw != tc.content {
			t.Fatalf("get %s: %q %q %v", tc.id, raw, got, err)
		}
	}
	for kind, id := range map[string]string{"persona": "helper", "skill": "demo"} {
		if err := ws.DeleteEntity(kind, id); err == nil || !strings.Contains(err.Error(), "alpha, bravo") {
			t.Fatalf("team references: %v", err)
		}
	}
	for _, id := range []string{"alpha", "bravo"} {
		if err := ws.DeleteEntity("team", id); err != nil {
			t.Fatal(err)
		}
	}
	if err := ws.DeleteEntity("skill", "demo"); err == nil || !strings.Contains(err.Error(), "helper") {
		t.Fatalf("persona reference: %v", err)
	}
	for kind, id := range map[string]string{"unknown": "demo", "persona": "../helper", "team": "alpha"} {
		if _, _, err := ws.GetEntityRaw(kind, id); err == nil {
			t.Errorf("read %s %s", kind, id)
		}
		if err := ws.DeleteEntity(kind, id); err == nil {
			t.Errorf("deleted %s %s", kind, id)
		}
	}
	if err := ws.DeleteEntity("personas", "helper"); err != nil {
		t.Fatal(err)
	}
	if err := ws.DeleteEntity("skill", "demo"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"teams/alpha.yaml", "teams/bravo.yaml", "personas/helper.md", "skills/demo"} {
		if _, err := os.Stat(filepath.Join(home, path)); !os.IsNotExist(err) {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestSpawnPolicyValidation(t *testing.T) {
	ws := Workspace{Personas: map[string]*Persona{"p": {ID: "p"}}}
	team := Team{ID: "team", Name: "team", Entry: "lead", Members: []TeamMember{{ID: "lead", Persona: "p", CanComplete: true, CanSpawn: true, AllowedSpawnPersonas: []string{"p"}}}}
	if issues := ws.validateTeamLocked(team.ID, &team, ""); len(issues) != 0 {
		t.Fatal(issues)
	}
	m := &team.Members[0]
	m.CanSpawn = false
	m.MaxSpawnedChildren = -1
	m.AllowedSpawnPersonas = []string{"missing"}
	m.AllowRecursiveSpawn = true
	issues := ws.validateTeamLocked(team.ID, &team, "")
	for _, field := range []string{"max_spawned_children", "allowed_spawn_personas", "allow_recursive_spawn"} {
		found := false
		for _, issue := range issues {
			if strings.Contains(issue.Message, field) {
				found = true
			}
		}
		if !found {
			t.Errorf("missing %s in %v", field, issues)
		}
	}
}
