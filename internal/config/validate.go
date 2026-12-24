package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

var (
	entityIDRegex      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	envVarNameRegex    = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	hardcodedHomeRegex = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(/(?:home|Users)/[A-Za-z0-9][A-Za-z0-9._-]*(?:/[^\s"'\x60)]*)?)`)
	skSecretRegex      = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`)
	tokenSecretRegex   = regexp.MustCompile(`\b(?:ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AIza[0-9A-Za-z_-]{32,})\b`)
	pemPrivateKeyRegex = regexp.MustCompile(`(?m)^\s*-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----\s*$`)
)

// ValidationIssue describes a single configuration, reference, portability, or security violation.
type ValidationIssue struct {
	File       string `json:"file,omitempty"`
	EntityKind string `json:"entity_kind,omitempty"`
	EntityID   string `json:"entity_id,omitempty"`
	Message    string `json:"message"`
}

func (i ValidationIssue) String() string {
	switch {
	case i.EntityKind != "" && i.EntityID != "":
		return fmt.Sprintf("[%s:%s] %s", i.EntityKind, i.EntityID, i.Message)
	case i.File != "":
		return fmt.Sprintf("[%s] %s", i.File, i.Message)
	default:
		return i.Message
	}
}

// ValidationError aggregates one or more validation issues.
type ValidationError struct {
	Issues []ValidationIssue `json:"issues"`
}

func (e *ValidationError) Error() string {
	if e == nil || len(e.Issues) == 0 {
		return ""
	}
	msgs := make([]string, 0, len(e.Issues))
	for _, iss := range e.Issues {
		msgs = append(msgs, iss.String())
	}
	return fmt.Sprintf("validation failed (%d issue(s)): %s", len(e.Issues), strings.Join(msgs, "; "))
}

// ValidateEntityID verifies that an entity ID is safe (no path traversal, lowercase slug).
func ValidateEntityID(id string) error {
	if id == "" {
		return fmt.Errorf("entity id must not be empty")
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, `/\`) || strings.ContainsRune(id, 0) {
		return fmt.Errorf("invalid entity id %q: path traversal characters are forbidden", id)
	}
	if !entityIDRegex.MatchString(id) {
		return fmt.Errorf("invalid entity id %q: must match %s", id, entityIDRegex.String())
	}
	return nil
}

// ValidateAll performs full structural, relational, portability, and secret checks on $HARNESS_HOME.
func (w *Workspace) ValidateAll() error {
	issues := w.ValidateReport()
	if len(issues) > 0 {
		return &ValidationError{Issues: issues}
	}
	return nil
}

// ValidateReport returns all detected validation issues (empty slice if valid).
func (w *Workspace) ValidateReport() []ValidationIssue {
	w.mu.RLock()
	defer w.mu.RUnlock()

	var issues []ValidationIssue

	if _, err := readModelNotes(w.HomeDir); err != nil {
		issues = append(issues, ValidationIssue{File: ModelNotesFile, Message: err.Error()})
	}

	// 1. Validate harness.yaml profile sets.
	activePS := w.effectiveProfileSetLocked("")
	if len(w.Harness.ProfileSets) > 0 && w.Harness.DefaultProfileSet != "" {
		if _, ok := w.Harness.ProfileSets[w.Harness.DefaultProfileSet]; !ok {
			issues = append(issues, ValidationIssue{
				File:    filepath.Join(w.HomeDir, "harness.yaml"),
				Message: fmt.Sprintf("default_profile_set %q does not exist in profile_sets", w.Harness.DefaultProfileSet),
			})
		}
	}
	for psName, tiers := range w.Harness.ProfileSets {
		for tierName, prof := range tiers {
			if strings.TrimSpace(prof.Backend) == "" || strings.TrimSpace(prof.Model) == "" {
				issues = append(issues, ValidationIssue{
					File:    filepath.Join(w.HomeDir, "harness.yaml"),
					Message: fmt.Sprintf("profile_set %q tier %q must define both backend and model", psName, tierName),
				})
			}
		}
	}
	if !IsValidAutonomyMode(string(w.Harness.DefaultAutonomy)) {
		issues = append(issues, ValidationIssue{
			File:    filepath.Join(w.HomeDir, "harness.yaml"),
			Message: fmt.Sprintf("invalid default_autonomy %q", w.Harness.DefaultAutonomy),
		})
	}
	if !IsValidAutonomyMode(string(w.Local.DefaultAutonomy)) {
		issues = append(issues, ValidationIssue{
			File:    filepath.Join(w.HomeDir, "local.yaml"),
			Message: fmt.Sprintf("invalid default_autonomy %q", w.Local.DefaultAutonomy),
		})
	}
	issues = append(issues, validateMCPCatalogMap(filepath.Join(w.HomeDir, "harness.yaml"), w.Harness.MCPServers)...)
	issues = append(issues, validateMCPCatalogMap(filepath.Join(w.HomeDir, "local.yaml"), w.Local.MCPServers)...)

	// 2. Validate personas.
	for fileID, p := range w.Personas {
		issues = append(issues, w.validatePersonaLocked(fileID, p, activePS)...)
	}

	// 3. Validate skills.
	for skillID, s := range w.Skills {
		issues = append(issues, w.validateSkillLocked(skillID, s)...)
	}

	// 4. Validate teams.
	for fileID, t := range w.Teams {
		issues = append(issues, w.validateTeamLocked(fileID, t, activePS)...)
	}

	// 5. Scan portable files on disk for CRLF, hardcoded /home/... or /Users/..., and obvious secrets.
	issues = append(issues, w.scanPortableFilesOnDisk()...)

	return issues
}

func (w *Workspace) validatePersonaLocked(expectedID string, p *Persona, activePS string) []ValidationIssue {
	var issues []ValidationIssue
	add := func(msg string) {
		issues = append(issues, ValidationIssue{
			File:       p.FilePath,
			EntityKind: KindPersona,
			EntityID:   expectedID,
			Message:    msg,
		})
	}

	if err := ValidateEntityID(expectedID); err != nil {
		add(err.Error())
	}
	if p.ID != expectedID {
		add(fmt.Sprintf("frontmatter id %q does not match persona id %q", p.ID, expectedID))
	}
	if strings.TrimSpace(p.Name) == "" {
		add("persona name is required")
	}
	if strings.TrimSpace(p.Description) == "" {
		add("persona description is required")
	}
	switch p.WorkspaceAccess {
	case "", WorkspaceReadOnly, WorkspaceReadWrite:
	default:
		add(fmt.Sprintf("invalid workspace_access %q (expected readonly or readwrite)", p.WorkspaceAccess))
	}
	switch p.PreferredWorkspaceMode {
	case "", WorkspaceShared, WorkspaceWorktree:
	default:
		add(fmt.Sprintf("invalid preferred_workspace_mode %q (expected shared or worktree)", p.PreferredWorkspaceMode))
	}
	if !IsValidAutonomyMode(string(p.DefaultAutonomy)) {
		add(fmt.Sprintf("invalid default_autonomy %q", p.DefaultAutonomy))
	}
	if p.DefaultTier != "" && activePS != "" {
		if tiers, ok := w.Harness.ProfileSets[activePS]; ok {
			if _, exists := tiers[p.DefaultTier]; !exists {
				add(fmt.Sprintf("default_tier %q not found in profile_set %q", p.DefaultTier, activePS))
			}
		}
	}
	for _, sk := range p.SuggestedSkills {
		if _, exists := w.Skills[sk]; !exists {
			add(fmt.Sprintf("suggested_skills references unknown skill %q", sk))
		}
	}
	return issues
}

func validateMCPServerSpec(nameFallback string, spec MCPServerSpec) error {
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = strings.TrimSpace(nameFallback)
	}
	if name == "" {
		return fmt.Errorf("external MCP server name is required")
	}
	if strings.EqualFold(name, "harness") {
		return fmt.Errorf("external MCP server name %q is reserved for Harness coordination", name)
	}

	hasCmd := strings.TrimSpace(spec.Command) != ""
	hasURL := strings.TrimSpace(spec.URL) != ""
	if !hasCmd && !hasURL {
		return fmt.Errorf("external MCP server %q must specify either command (stdio) or url (http)", name)
	}
	if hasCmd && hasURL {
		return fmt.Errorf("external MCP server %q cannot specify both command and url", name)
	}

	typ := strings.ToLower(strings.TrimSpace(spec.Type))
	switch typ {
	case "":
	case "stdio":
		if !hasCmd {
			return fmt.Errorf("external MCP server %q with type=stdio must specify command", name)
		}
	case "http":
		if !hasURL {
			return fmt.Errorf("external MCP server %q with type=http must specify url", name)
		}
	default:
		return fmt.Errorf("external MCP server %q has invalid type %q (expected stdio or http)", name, spec.Type)
	}
	return nil
}

func validateMCPCatalogMap(filePath string, catalog map[string]MCPServerSpec) []ValidationIssue {
	if len(catalog) == 0 {
		return nil
	}
	keys := make([]string, 0, len(catalog))
	for k := range catalog {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var issues []ValidationIssue
	for _, k := range keys {
		spec := catalog[k]
		key := strings.TrimSpace(k)
		if key == "" {
			issues = append(issues, ValidationIssue{
				File:    filePath,
				Message: "mcp_servers contains an empty server key",
			})
			continue
		}
		if strings.EqualFold(key, "harness") {
			issues = append(issues, ValidationIssue{
				File:    filePath,
				Message: fmt.Sprintf("mcp_servers key %q is reserved for Harness coordination", key),
			})
			continue
		}
		if strings.TrimSpace(spec.Name) != "" && strings.TrimSpace(spec.Name) != key {
			issues = append(issues, ValidationIssue{
				File:    filePath,
				Message: fmt.Sprintf("mcp_servers[%q] name %q does not match catalog key %q", key, spec.Name, key),
			})
		}
		if err := validateMCPServerSpec(key, spec); err != nil {
			issues = append(issues, ValidationIssue{
				File:    filePath,
				Message: err.Error(),
			})
		}
	}
	return issues
}

func validateMCPAttachments(attachments []MCPAttachment, catalog map[string]MCPServerSpec) []string {
	var errs []string
	for _, att := range attachments {
		switch {
		case att.Inline != nil:
			if strings.TrimSpace(att.Inline.Name) == "" {
				errs = append(errs, "inline mcp_servers entry must specify name")
				continue
			}
			if err := validateMCPServerSpec("", *att.Inline); err != nil {
				errs = append(errs, err.Error())
			}
		case strings.TrimSpace(att.Ref) != "":
			ref := strings.TrimSpace(att.Ref)
			if strings.EqualFold(ref, "harness") {
				errs = append(errs, fmt.Sprintf("external MCP server name %q is reserved for Harness coordination", ref))
				continue
			}
			if _, ok := catalog[ref]; !ok {
				errs = append(errs, fmt.Sprintf("mcp_servers references unknown server %q (define it in harness.yaml or local.yaml)", ref))
			}
		default:
			errs = append(errs, "empty mcp_servers attachment")
		}
	}
	return errs
}

func (w *Workspace) validateSkillLocked(expectedID string, s *Skill) []ValidationIssue {
	issues := validateSkillStruct(expectedID, s)
	if len(s.MCPServers) > 0 {
		catalog := w.effectiveMCPCatalogLocked()
		for _, msg := range validateMCPAttachments(s.MCPServers, catalog) {
			issues = append(issues, ValidationIssue{
				File:       s.FilePath,
				EntityKind: KindSkill,
				EntityID:   expectedID,
				Message:    msg,
			})
		}
	}
	return issues
}

func validateSkillStruct(expectedID string, s *Skill) []ValidationIssue {
	var issues []ValidationIssue
	add := func(msg string) {
		issues = append(issues, ValidationIssue{
			File:       s.FilePath,
			EntityKind: KindSkill,
			EntityID:   expectedID,
			Message:    msg,
		})
	}

	if err := ValidateEntityID(expectedID); err != nil {
		add(err.Error())
	}
	if strings.TrimSpace(s.Name) == "" {
		add("skill name is required")
	}
	if strings.TrimSpace(s.Description) == "" {
		add("skill description is required")
	}
	for _, envKey := range s.RequiredEnv {
		if !envVarNameRegex.MatchString(envKey) {
			add(fmt.Sprintf("invalid required_env identifier %q", envKey))
		}
	}
	return issues
}

func (w *Workspace) validateTeamLocked(expectedID string, t *Team, activePS string) []ValidationIssue {
	var issues []ValidationIssue
	add := func(msg string) {
		issues = append(issues, ValidationIssue{
			File:       t.FilePath,
			EntityKind: KindTeam,
			EntityID:   expectedID,
			Message:    msg,
		})
	}

	if err := ValidateEntityID(expectedID); err != nil {
		add(err.Error())
	}
	if t.ID != expectedID {
		add(fmt.Sprintf("team id %q does not match expected id %q", t.ID, expectedID))
	}
	if strings.TrimSpace(t.Name) == "" {
		add("team name is required")
	}
	if len(t.Members) > 32 {
		add("team exceeds 32 active members")
	}
	if len(t.Members) == 0 {
		add("team must define at least one member")
		return issues
	}

	memberIDs := make(map[string]bool, len(t.Members))
	hasCompleter := false
	for _, m := range t.Members {
		if err := ValidateEntityID(m.ID); err != nil {
			add(fmt.Sprintf("member id %q invalid: %v", m.ID, err))
		}
		if memberIDs[m.ID] {
			add(fmt.Sprintf("duplicate member id %q", m.ID))
		}
		memberIDs[m.ID] = true
		if m.MaxSpawnedChildren < 0 {
			add(fmt.Sprintf("member %q max_spawned_children cannot be negative", m.ID))
		}
		if m.AllowRecursiveSpawn && !m.CanSpawn {
			add(fmt.Sprintf("member %q allow_recursive_spawn requires can_spawn", m.ID))
		}
		for _, persona := range m.AllowedSpawnPersonas {
			if _, ok := w.Personas[persona]; !ok {
				add(fmt.Sprintf("member %q allowed_spawn_personas references unknown persona %q", m.ID, persona))
			}
		}
		if m.CanComplete {
			hasCompleter = true
		}

		if strings.TrimSpace(m.Persona) == "" {
			add(fmt.Sprintf("member %q must specify persona", m.ID))
		} else if _, exists := w.Personas[m.Persona]; !exists {
			add(fmt.Sprintf("member %q references unknown persona %q", m.ID, m.Persona))
		}

		if m.Tier != "" && activePS != "" {
			if tiers, ok := w.Harness.ProfileSets[activePS]; ok {
				if _, exists := tiers[m.Tier]; !exists {
					add(fmt.Sprintf("member %q references unknown tier %q in profile_set %q", m.ID, m.Tier, activePS))
				}
			}
		}

		switch m.SessionScope {
		case "", SessionScopePersistent, SessionScopePerCycle:
		case SessionScopeResetEveryNTurns:
			if m.ResetTurns <= 0 {
				add(fmt.Sprintf("member %q with session_scope=reset_every_n_turns must set reset_turns > 0", m.ID))
			}
		default:
			add(fmt.Sprintf("member %q has invalid session_scope %q", m.ID, m.SessionScope))
		}

		switch m.WorkspaceAccess {
		case "", WorkspaceReadOnly, WorkspaceReadWrite:
		default:
			add(fmt.Sprintf("member %q has invalid workspace_access %q", m.ID, m.WorkspaceAccess))
		}

		switch m.WorkspaceMode {
		case "", WorkspaceShared, WorkspaceWorktree:
		default:
			add(fmt.Sprintf("member %q has invalid workspace_mode %q", m.ID, m.WorkspaceMode))
		}

		if !IsValidAutonomyMode(string(m.Autonomy)) {
			add(fmt.Sprintf("member %q has invalid autonomy %q", m.ID, m.Autonomy))
		}

		for _, sk := range m.Skills {
			if _, exists := w.Skills[sk]; !exists {
				add(fmt.Sprintf("member %q references unknown skill %q", m.ID, sk))
			}
		}

		if len(m.MCPServers) > 0 {
			catalog := w.effectiveMCPCatalogLocked()
			for _, msg := range validateMCPAttachments(m.MCPServers, catalog) {
				add(fmt.Sprintf("member %q: %s", m.ID, msg))
			}
		}
	}

	if strings.TrimSpace(t.Entry) == "" {
		add("entry member id is required")
	} else if !memberIDs[t.Entry] {
		add(fmt.Sprintf("entry %q does not match any team member", t.Entry))
	}

	if !IsValidAutonomyMode(string(t.Defaults.Autonomy)) {
		add(fmt.Sprintf("invalid defaults.autonomy %q", t.Defaults.Autonomy))
	}

	stopCond := t.Defaults.StopCondition
	if stopCond == "" {
		stopCond = StopOnComplete
	}
	switch stopCond {
	case StopOnComplete:
		if !hasCompleter {
			add("stop_condition is on_complete, so at least one member must have can_complete: true")
		}
	case StopTimer:
	default:
		add(fmt.Sprintf("invalid defaults.stop_condition %q", t.Defaults.StopCondition))
	}

	wallDur, err := t.Defaults.Budgets.MaxWallDuration()
	if err != nil || wallDur < 0 {
		add(fmt.Sprintf("invalid budgets.max_wall_time %q", t.Defaults.Budgets.MaxWallTime))
	}
	wrapDur, err := t.Defaults.Budgets.WrapupReserveDuration()
	if err != nil || wrapDur < 0 {
		add(fmt.Sprintf("invalid budgets.wrapup_reserve_time %q", t.Defaults.Budgets.WrapupReserveTime))
	}
	if wallDur > 0 && wrapDur >= wallDur {
		add("budgets.wrapup_reserve_time must be strictly less than budgets.max_wall_time")
	}
	if t.Defaults.Budgets.MaxTotalTurns > 0 && t.Defaults.Budgets.WrapupReserveTurns >= t.Defaults.Budgets.MaxTotalTurns {
		add("budgets.wrapup_reserve_turns must be strictly less than budgets.max_total_turns")
	}

	adj, err := t.Adjacency()
	if err != nil {
		add(fmt.Sprintf("topology error: %v", err))
	} else if memberIDs[t.Entry] && len(t.Members) > 1 {
		// Verify graph connectivity: every member must be reachable from entry.
		visited := map[string]bool{t.Entry: true}
		queue := []string{t.Entry}
		for len(queue) > 0 {
			curr := queue[0]
			queue = queue[1:]
			for _, next := range adj[curr] {
				if !visited[next] {
					visited[next] = true
					queue = append(queue, next)
				}
			}
		}
		for _, m := range t.Members {
			if !visited[m.ID] {
				add(fmt.Sprintf("member %q is unreachable from entry %q in team topology", m.ID, t.Entry))
			}
		}
	}

	return issues
}

func (w *Workspace) scanPortableFilesOnDisk() []ValidationIssue {
	var issues []ValidationIssue

	targets := []string{
		filepath.Join(w.HomeDir, "harness.yaml"),
		filepath.Join(w.HomeDir, "personas"),
		filepath.Join(w.HomeDir, "skills"),
		filepath.Join(w.HomeDir, "teams"),
	}

	for _, target := range targets {
		info, err := os.Stat(target)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			issues = append(issues, ValidationIssue{File: target, Message: err.Error()})
			continue
		}
		if !info.IsDir() {
			issues = append(issues, scanPortableFile(target, true)...)
			continue
		}
		_ = filepath.WalkDir(target, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") || d.Name() == "__pycache__" {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") || strings.HasSuffix(d.Name(), ".pyc") {
				return nil
			}
			issues = append(issues, scanPortableFile(p, true)...)
			return nil
		})
	}
	return issues
}

func scanPortableFile(filePath string, checkCRLF bool) []ValidationIssue {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return []ValidationIssue{{File: filePath, Message: fmt.Sprintf("read error: %v", err)}}
	}
	// Skip non-UTF8 binary assets if any exist in references, except scripts/* which must always be scanned.
	inScripts := strings.Contains(filepath.ToSlash(filePath), "/scripts/")
	if !inScripts && !utf8.Valid(data) {
		return nil
	}
	return scanPortableContent(filePath, data, checkCRLF)
}

func scanPortableContent(filePath string, data []byte, checkCRLF bool) []ValidationIssue {
	var issues []ValidationIssue

	if checkCRLF && hasCRLF(data) {
		issues = append(issues, ValidationIssue{
			File:    filePath,
			Message: "contains CRLF/CR line endings (must use LF for cross-OS portability)",
		})
	}

	text := string(data)
	if m := hardcodedHomeRegex.FindStringSubmatch(text); len(m) >= 2 {
		issues = append(issues, ValidationIssue{
			File:    filePath,
			Message: fmt.Sprintf("contains non-portable hardcoded user path %q (use ~, relative paths, or local.env)", m[1]),
		})
	}

	if skSecretRegex.MatchString(text) || tokenSecretRegex.MatchString(text) {
		issues = append(issues, ValidationIssue{
			File:    filePath,
			Message: "contains hardcoded API secret/token (move secrets to local.env + required_env)",
		})
	}

	if pemPrivateKeyRegex.MatchString(text) {
		issues = append(issues, ValidationIssue{
			File:    filePath,
			Message: "contains PEM PRIVATE KEY material (move secrets outside portable config)",
		})
	}

	return issues
}
