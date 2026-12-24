package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

var envPlaceholderRegex = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

const (
	DefaultHost       = "127.0.0.1"
	DefaultPort       = 7470
	DefaultBackend    = "agy"
	DefaultModel      = "Gemini 4 Neon"
	DefaultEffort     = "medium"
	DefaultTier       = "coder"
	DefaultScratchDir = "~/HarnessWorkspaces"
)

// ResolveHome determines $HARNESS_HOME (defaults to ~/.harness if HARNESS_HOME is unset).
func ResolveHome() (string, error) {
	if env := strings.TrimSpace(os.Getenv("HARNESS_HOME")); env != "" {
		return ExpandHome(env), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home dir: %w", err)
	}
	return filepath.Join(home, ".harness"), nil
}

// ExpandHome expands a leading "~" or "~/" using the current user's home directory.
func ExpandHome(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return filepath.Clean(p)
}

// DefaultHarnessConfig returns a sensible default harness.yaml configuration.
func DefaultHarnessConfig() HarnessConfig {
	return HarnessConfig{
		Server: ServerConfig{
			Host: DefaultHost,
			Port: DefaultPort,
		},
		DefaultProfileSet: "agy-default",
		DefaultScratchDir: DefaultScratchDir,
		ProfileSets: map[string]map[string]ModelProfile{
			"agy-default": {
				"frontier":  {Backend: "agy", Model: "Gemini 4 Carbon", Effort: "high"},
				"reasoning": {Backend: "agy", Model: "Gemini 4 Neon", Effort: "high"},
				"coder":     {Backend: "agy", Model: "Gemini 4 Neon", Effort: "medium"},
				"fast":      {Backend: "agy", Model: "Gemini 4 Hydrogen", Effort: "low"},
			},
			"agy-economy": {
				"frontier":  {Backend: "agy", Model: "Gemini 4 Neon", Effort: "medium"},
				"reasoning": {Backend: "agy", Model: "Gemini 4 Hydrogen", Effort: "high"},
				"coder":     {Backend: "agy", Model: "Gemini 4 Hydrogen", Effort: "medium"},
				"fast":      {Backend: "agy", Model: "Gemini 4 Hydrogen", Effort: "low"},
			},
			"hybrid-agy-codex": {
				"frontier":  {Backend: "agy", Model: "Gemini 4 Carbon", Effort: "high"},
				"reasoning": {Backend: "agy", Model: "Gemini 4 Neon", Effort: "high"},
				"coder":     {Backend: "codex", Model: "gpt-6.3-astra", Effort: "medium"},
				"fast":      {Backend: "agy", Model: "Gemini 4 Hydrogen", Effort: "low"},
			},
			"codex-default": {
				"frontier":  {Backend: "codex", Model: "gpt-6.3-astra", Effort: "high"},
				"reasoning": {Backend: "codex", Model: "gpt-6.3-astra", Effort: "high"},
				"coder":     {Backend: "codex", Model: "gpt-6.3-astra", Effort: "medium"},
				"fast":      {Backend: "codex", Model: "gpt-6.2-sol", Effort: "low"},
			},
		},
	}
}

// EnsureHome creates the $HARNESS_HOME directory hierarchy and bootstrap files if missing.
func EnsureHome(homeDir string) (string, error) {
	if strings.TrimSpace(homeDir) == "" {
		var err error
		homeDir, err = ResolveHome()
		if err != nil {
			return "", err
		}
	} else {
		homeDir = ExpandHome(homeDir)
	}

	dirs := []string{
		homeDir,
		filepath.Join(homeDir, "personas"),
		filepath.Join(homeDir, "skills"),
		filepath.Join(homeDir, "teams"),
		filepath.Join(homeDir, "state"),
		filepath.Join(homeDir, "state", "chats"),
		filepath.Join(homeDir, "state", "runs"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", fmt.Errorf("create directory %s: %w", d, err)
		}
	}

	gitattributesPath := filepath.Join(homeDir, ".gitattributes")
	if _, err := os.Stat(gitattributesPath); errors.Is(err, os.ErrNotExist) {
		if err := writeAtomicLF(gitattributesPath, "* text=auto eol=lf\n", 0o644); err != nil {
			return "", err
		}
	}

	gitignorePath := filepath.Join(homeDir, ".gitignore")
	if _, err := os.Stat(gitignorePath); errors.Is(err, os.ErrNotExist) {
		if err := writeAtomicLF(gitignorePath, "local.yaml\nlocal.env\nstate/\n", 0o644); err != nil {
			return "", err
		}
	}

	harnessYAMLPath := filepath.Join(homeDir, "harness.yaml")
	if _, err := os.Stat(harnessYAMLPath); errors.Is(err, os.ErrNotExist) {
		raw, err := yaml.Marshal(DefaultHarnessConfig())
		if err != nil {
			return "", fmt.Errorf("marshal default harness.yaml: %w", err)
		}
		if err := writeAtomicLF(harnessYAMLPath, string(raw), 0o644); err != nil {
			return "", err
		}
	}

	return homeDir, nil
}

// Load reads the entire $HARNESS_HOME workspace (harness.yaml, optional local.yaml, local.env, personas, skills, teams).
func Load(homeDir string) (*Workspace, error) {
	if strings.TrimSpace(homeDir) == "" {
		var err error
		homeDir, err = ResolveHome()
		if err != nil {
			return nil, err
		}
	} else {
		homeDir = ExpandHome(homeDir)
	}

	ws := &Workspace{
		HomeDir:  homeDir,
		Env:      make(map[string]string),
		Personas: make(map[string]*Persona),
		Skills:   make(map[string]*Skill),
		Teams:    make(map[string]*Team),
	}
	if err := ws.Reload(); err != nil {
		return nil, err
	}
	return ws, nil
}

// Reload refreshes all configuration files from disk under write lock.
func (w *Workspace) Reload() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	harnessCfg := DefaultHarnessConfig()
	harnessPath := filepath.Join(w.HomeDir, "harness.yaml")
	if data, err := os.ReadFile(harnessPath); err == nil {
		var parsed HarnessConfig
		if err := yaml.Unmarshal(data, &parsed); err != nil {
			return fmt.Errorf("parse %s: %w", harnessPath, err)
		}
		if parsed.Server.Host == "" {
			parsed.Server.Host = DefaultHost
		}
		if parsed.Server.Port == 0 {
			parsed.Server.Port = DefaultPort
		}
		if parsed.DefaultScratchDir == "" {
			parsed.DefaultScratchDir = DefaultScratchDir
		}
		if parsed.ProfileSets == nil {
			parsed.ProfileSets = make(map[string]map[string]ModelProfile)
		}
		harnessCfg = parsed
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", harnessPath, err)
	}

	var localCfg LocalConfig
	localPath := filepath.Join(w.HomeDir, "local.yaml")
	if data, err := os.ReadFile(localPath); err == nil {
		if err := yaml.Unmarshal(data, &localCfg); err != nil {
			return fmt.Errorf("parse %s: %w", localPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", localPath, err)
	}

	envMap := make(map[string]string)
	envPath := filepath.Join(w.HomeDir, "local.env")
	if data, err := os.ReadFile(envPath); err == nil {
		parsedEnv, err := ParseEnv(string(data))
		if err != nil {
			return fmt.Errorf("parse %s: %w", envPath, err)
		}
		envMap = parsedEnv
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", envPath, err)
	}

	personas, err := loadPersonasDir(filepath.Join(w.HomeDir, "personas"))
	if err != nil {
		return err
	}
	skills, err := loadSkillsDir(filepath.Join(w.HomeDir, "skills"))
	if err != nil {
		return err
	}
	teams, err := loadTeamsDir(filepath.Join(w.HomeDir, "teams"))
	if err != nil {
		return err
	}

	notes, err := readModelNotes(w.HomeDir)
	if err != nil {
		return err
	}
	w.notes = notes
	w.Harness = harnessCfg
	w.Local = localCfg
	w.Env = envMap
	w.Personas = personas
	w.Skills = skills
	w.Teams = teams
	return nil
}

// HarnessSnapshot returns a race-free deep copy of the current HarnessConfig.
func (w *Workspace) HarnessSnapshot() HarnessConfig {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.Harness.Clone()
}

// LocalSnapshot returns a race-free deep copy of the current LocalConfig.
func (w *Workspace) LocalSnapshot() LocalConfig {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.Local.Clone()
}

// CopyProfileSets returns a race-free deep copy of configured profile sets.
func (w *Workspace) CopyProfileSets() map[string]map[string]ModelProfile {
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := make(map[string]map[string]ModelProfile, len(w.Harness.ProfileSets))
	for ps, tiers := range w.Harness.ProfileSets {
		tm := make(map[string]ModelProfile, len(tiers))
		for t, prof := range tiers {
			tm[t] = prof
		}
		out[ps] = tm
	}
	return out
}

// SaveHarnessConfig atomically persists harness.yaml with LF line endings and updates memory.
func (w *Workspace) SaveHarnessConfig(cfg HarnessConfig) error {
	cfg = cfg.Clone()
	if cfg.Server.Host == "" {
		cfg.Server.Host = DefaultHost
	}
	if cfg.Server.Port == 0 {
		cfg.Server.Port = DefaultPort
	}
	if cfg.DefaultScratchDir == "" {
		cfg.DefaultScratchDir = DefaultScratchDir
	}
	if cfg.ProfileSets == nil {
		cfg.ProfileSets = make(map[string]map[string]ModelProfile)
	}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal harness.yaml: %w", err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := writeAtomicLF(filepath.Join(w.HomeDir, "harness.yaml"), string(raw), 0o644); err != nil {
		return err
	}
	w.Harness = cfg
	return nil
}

// SaveLocalConfig atomically persists local.yaml with LF line endings and updates memory.
func (w *Workspace) SaveLocalConfig(cfg LocalConfig) error {
	cfg = cfg.Clone()
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal local.yaml: %w", err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := writeAtomicLF(filepath.Join(w.HomeDir, "local.yaml"), string(raw), 0o644); err != nil {
		return err
	}
	w.Local = cfg
	return nil
}

// SaveLocalEnv atomically persists local.env with 0600 permissions and updates memory.
func (w *Workspace) SaveLocalEnv(vars map[string]string) error {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		val := vars[k]
		if strings.ContainsAny(val, " \t\n\"'#") {
			escaped := strings.ReplaceAll(val, `\`, `\\`)
			escaped = strings.ReplaceAll(escaped, `"`, `\"`)
			escaped = strings.ReplaceAll(escaped, "\n", `\n`)
			fmt.Fprintf(&sb, "%s=\"%s\"\n", k, escaped)
		} else {
			fmt.Fprintf(&sb, "%s=%s\n", k, val)
		}
	}
	if err := writeAtomicLF(filepath.Join(w.HomeDir, "local.env"), sb.String(), 0o600); err != nil {
		return err
	}
	copied := make(map[string]string, len(vars))
	for k, v := range vars {
		copied[k] = v
	}
	w.mu.Lock()
	w.Env = copied
	w.mu.Unlock()
	return nil
}

// ParseEnv parses KEY=VALUE lines (with optional `export `, `#` comments, and quoted values).
func ParseEnv(raw string) (map[string]string, error) {
	res := make(map[string]string)
	normalized := normalizeLF(raw)
	lines := strings.Split(normalized, "\n")
	for idx, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "export ") {
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "export "))
		}
		eq := strings.IndexByte(trimmed, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("line %d: invalid KEY=VALUE entry", idx+1)
		}
		key := strings.TrimSpace(trimmed[:eq])
		val := strings.TrimSpace(trimmed[eq+1:])
		if key == "" {
			return nil, fmt.Errorf("line %d: empty key", idx+1)
		}
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			quote := val[0]
			val = val[1 : len(val)-1]
			if quote == '"' {
				val = strings.ReplaceAll(val, `\n`, "\n")
				val = strings.ReplaceAll(val, `\"`, `"`)
				val = strings.ReplaceAll(val, `\\`, `\`)
			}
		} else if hash := strings.Index(val, " #"); hash >= 0 {
			val = strings.TrimSpace(val[:hash])
		}
		res[key] = val
	}
	return res, nil
}

// ParseMarkdownFrontmatter splits a Markdown file with leading `---` YAML frontmatter into metadata and body.
func ParseMarkdownFrontmatter(raw string, metaOut any) (string, error) {
	normalized := normalizeLF(raw)
	trimmedLeading := strings.TrimLeft(normalized, "\uFEFF") // strip optional UTF-8 BOM
	if !strings.HasPrefix(trimmedLeading, "---\n") && trimmedLeading != "---" {
		return "", fmt.Errorf("missing opening YAML frontmatter delimiter '---'")
	}
	rest := strings.TrimPrefix(trimmedLeading, "---\n")
	var yamlPart, bodyPart string
	if idx := strings.Index(rest, "\n---\n"); idx >= 0 {
		yamlPart = rest[:idx]
		bodyPart = rest[idx+len("\n---\n"):]
	} else if strings.HasSuffix(rest, "\n---") {
		yamlPart = strings.TrimSuffix(rest, "\n---")
		bodyPart = ""
	} else {
		return "", fmt.Errorf("missing closing YAML frontmatter delimiter '---'")
	}

	dec := yaml.NewDecoder(strings.NewReader(yamlPart))
	if err := dec.Decode(metaOut); err != nil {
		return "", fmt.Errorf("decode YAML frontmatter: %w", err)
	}
	return strings.TrimSpace(bodyPart), nil
}

// ParsePersona parses raw Markdown+frontmatter into a Persona.
func ParsePersona(idFallback, raw, filePath string) (*Persona, error) {
	var p Persona
	body, err := ParseMarkdownFrontmatter(raw, &p)
	if err != nil {
		return nil, err
	}
	if p.ID == "" {
		p.ID = idFallback
	}
	p.Body = body
	p.FilePath = filePath
	return &p, nil
}

// ParseSkill parses raw SKILL.md Markdown+frontmatter into a Skill.
func ParseSkill(id, raw, dirPath, filePath string) (*Skill, error) {
	var s Skill
	body, err := ParseMarkdownFrontmatter(raw, &s)
	if err != nil {
		return nil, err
	}
	if s.ID == "" {
		s.ID = id
	}
	s.Body = body
	s.DirPath = dirPath
	s.FilePath = filePath
	return &s, nil
}

// ParseTeam parses raw YAML into a Team.
func ParseTeam(idFallback, raw, filePath string) (*Team, error) {
	var t Team
	if err := yaml.Unmarshal([]byte(normalizeLF(raw)), &t); err != nil {
		return nil, fmt.Errorf("decode team YAML: %w", err)
	}
	if t.ID == "" {
		t.ID = idFallback
	}
	t.FilePath = filePath
	return &t, nil
}

func loadPersonasDir(dir string) (map[string]*Persona, error) {
	res := make(map[string]*Persona)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil
		}
		return nil, fmt.Errorf("read personas dir %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		fileID := strings.TrimSuffix(e.Name(), ".md")
		pPath := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(pPath)
		if err != nil {
			return nil, fmt.Errorf("read persona %s: %w", pPath, err)
		}
		p, err := ParsePersona(fileID, string(data), pPath)
		if err != nil {
			return nil, fmt.Errorf("parse persona %s: %w", pPath, err)
		}
		res[fileID] = p
	}
	return res, nil
}

func loadSkillsDir(dir string) (map[string]*Skill, error) {
	res := make(map[string]*Skill)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil
		}
		return nil, fmt.Errorf("read skills dir %s: %w", dir, err)
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		skillID := e.Name()
		skillDir := filepath.Join(dir, skillID)
		skillMD := filepath.Join(skillDir, "SKILL.md")
		data, err := os.ReadFile(skillMD)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read skill %s: %w", skillMD, err)
		}
		s, err := ParseSkill(skillID, string(data), skillDir, skillMD)
		if err != nil {
			return nil, fmt.Errorf("parse skill %s: %w", skillMD, err)
		}
		res[skillID] = s
	}
	return res, nil
}

func loadTeamsDir(dir string) (map[string]*Team, error) {
	res := make(map[string]*Team)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil
		}
		return nil, fmt.Errorf("read teams dir %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		var fileID string
		switch {
		case strings.HasSuffix(e.Name(), ".yaml"):
			fileID = strings.TrimSuffix(e.Name(), ".yaml")
		case strings.HasSuffix(e.Name(), ".yml"):
			fileID = strings.TrimSuffix(e.Name(), ".yml")
		default:
			continue
		}
		tPath := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(tPath)
		if err != nil {
			return nil, fmt.Errorf("read team %s: %w", tPath, err)
		}
		t, err := ParseTeam(fileID, string(data), tPath)
		if err != nil {
			return nil, fmt.Errorf("parse team %s: %w", tPath, err)
		}
		res[fileID] = t
	}
	return res, nil
}

// EffectiveServer returns the daemon host/port after applying local.yaml overrides.
func (w *Workspace) EffectiveServer() ServerConfig {
	w.mu.RLock()
	defer w.mu.RUnlock()

	srv := w.Harness.Server
	if srv.Host == "" {
		srv.Host = DefaultHost
	}
	if srv.Port == 0 {
		srv.Port = DefaultPort
	}
	if w.Local.Server != nil {
		if w.Local.Server.Host != "" {
			srv.Host = w.Local.Server.Host
		}
		if w.Local.Server.Port != 0 {
			srv.Port = w.Local.Server.Port
		}
	}
	if w.Local.Host != "" {
		srv.Host = w.Local.Host
	}
	if w.Local.Port != 0 {
		srv.Port = w.Local.Port
	}
	return srv
}

// EffectiveProfileSet returns the active profile set name (override -> local.yaml -> harness.yaml -> sorted first).
func (w *Workspace) EffectiveProfileSet(override string) string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.effectiveProfileSetLocked(override)
}

func (w *Workspace) effectiveProfileSetLocked(override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override)
	}
	if strings.TrimSpace(w.Local.DefaultProfileSet) != "" {
		return strings.TrimSpace(w.Local.DefaultProfileSet)
	}
	if strings.TrimSpace(w.Harness.DefaultProfileSet) != "" {
		return strings.TrimSpace(w.Harness.DefaultProfileSet)
	}
	names := make([]string, 0, len(w.Harness.ProfileSets))
	for k := range w.Harness.ProfileSets {
		names = append(names, k)
	}
	sort.Strings(names)
	if len(names) > 0 {
		return names[0]
	}
	return ""
}

// EffectiveDefaultAutonomy returns the global default autonomy mode (local.yaml -> harness.yaml -> AutonomyWorkspaceAuto).
func (w *Workspace) EffectiveDefaultAutonomy() AutonomyMode {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.effectiveDefaultAutonomyLocked()
}

func (w *Workspace) effectiveDefaultAutonomyLocked() AutonomyMode {
	if norm := NormalizeAutonomyMode(string(w.Local.DefaultAutonomy)); norm != "" {
		return norm
	}
	if norm := NormalizeAutonomyMode(string(w.Harness.DefaultAutonomy)); norm != "" {
		return norm
	}
	return AutonomyWorkspaceAuto
}

// EffectiveScratchDir returns the expanded default scratch workspaces directory.
func (w *Workspace) EffectiveScratchDir() string {
	w.mu.RLock()
	defer w.mu.RUnlock()

	dir := w.Harness.DefaultScratchDir
	if strings.TrimSpace(w.Local.DefaultScratchDir) != "" {
		dir = w.Local.DefaultScratchDir
	}
	if strings.TrimSpace(dir) == "" {
		dir = DefaultScratchDir
	}
	return ExpandHome(dir)
}

// BinaryPath returns the configured override path for a CLI backend ("agy", "codex", "claude") or the backend name itself.
func (w *Workspace) BinaryPath(backend string) string {
	w.mu.RLock()
	defer w.mu.RUnlock()

	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "agy":
		if w.Local.Binaries.Agy != "" {
			return ExpandHome(w.Local.Binaries.Agy)
		}
		if w.Local.AgyPath != "" {
			return ExpandHome(w.Local.AgyPath)
		}
		return "agy"
	case "codex":
		if w.Local.Binaries.Codex != "" {
			return ExpandHome(w.Local.Binaries.Codex)
		}
		if w.Local.CodexPath != "" {
			return ExpandHome(w.Local.CodexPath)
		}
		return "codex"
	case "claude":
		if w.Local.Binaries.Claude != "" {
			return ExpandHome(w.Local.Binaries.Claude)
		}
		if w.Local.ClaudePath != "" {
			return ExpandHome(w.Local.ClaudePath)
		}
		return "claude"
	default:
		return backend
	}
}

// ResolveModelTier looks up a tier in the active (or overridden) profile_set.
func (w *Workspace) ResolveModelTier(tier, profileSetOverride string) (ModelProfile, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.resolveModelTierLocked(tier, profileSetOverride)
}

func (w *Workspace) resolveModelTierLocked(tier, profileSetOverride string) (ModelProfile, bool) {
	if tier == "" {
		return ModelProfile{}, false
	}
	psName := w.effectiveProfileSetLocked(profileSetOverride)
	tiers, ok := w.Harness.ProfileSets[psName]
	if !ok {
		return ModelProfile{}, false
	}
	prof, ok := tiers[tier]
	return prof, ok
}

// ResolveSkillEnv collects required_env variables from local.env (with os.Getenv fallback) for the given skills.
func (w *Workspace) ResolveSkillEnv(skillIDs []string) (env map[string]string, missing []string) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.resolveSkillEnvLocked(skillIDs)
}

func (w *Workspace) resolveSkillEnvLocked(skillIDs []string) (map[string]string, []string) {
	env := make(map[string]string)
	missingSet := make(map[string]bool)
	for _, sid := range skillIDs {
		sk, ok := w.Skills[sid]
		if !ok {
			continue
		}
		for _, key := range sk.RequiredEnv {
			key = strings.TrimSpace(key)
			if key == "" {
				continue
			}
			if val, exists := w.Env[key]; exists && val != "" {
				env[key] = val
			} else if osVal := os.Getenv(key); osVal != "" {
				env[key] = osVal
			} else {
				missingSet[key] = true
			}
		}
	}
	missing := make([]string, 0, len(missingSet))
	for k := range missingSet {
		missing = append(missing, k)
	}
	sort.Strings(missing)
	return env, missing
}

// EffectiveMCPServers returns the merged global MCP server catalog (local.yaml overrides harness.yaml).
func (w *Workspace) EffectiveMCPServers() map[string]MCPServerSpec {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.effectiveMCPCatalogLocked()
}

func (w *Workspace) effectiveMCPCatalogLocked() map[string]MCPServerSpec {
	catalog := make(map[string]MCPServerSpec, len(w.Harness.MCPServers)+len(w.Local.MCPServers))
	for k, spec := range w.Harness.MCPServers {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		cp := spec.Clone()
		if strings.TrimSpace(cp.Name) == "" {
			cp.Name = key
		}
		catalog[key] = cp
	}
	for k, spec := range w.Local.MCPServers {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		cp := spec.Clone()
		if strings.TrimSpace(cp.Name) == "" {
			cp.Name = key
		}
		catalog[key] = cp
	}
	return catalog
}

func (w *Workspace) expandEnvPlaceholdersLocked(raw string) string {
	if !strings.Contains(raw, "${") {
		return raw
	}
	return envPlaceholderRegex.ReplaceAllStringFunc(raw, func(match string) string {
		sub := envPlaceholderRegex.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		key := sub[1]
		if val, exists := w.Env[key]; exists && val != "" {
			return val
		}
		if osVal := os.Getenv(key); osVal != "" {
			return osVal
		}
		if val, exists := w.Env[key]; exists {
			return val
		}
		return ""
	})
}

func (w *Workspace) expandMCPServerSpecLocked(spec MCPServerSpec) MCPServerSpec {
	out := spec.Clone()
	out.Name = strings.TrimSpace(out.Name)
	out.Command = strings.TrimSpace(w.expandEnvPlaceholdersLocked(out.Command))
	out.URL = strings.TrimSpace(w.expandEnvPlaceholdersLocked(out.URL))
	for i, arg := range out.Args {
		out.Args[i] = w.expandEnvPlaceholdersLocked(arg)
	}
	if len(out.Env) > 0 {
		expandedEnv := make(map[string]string, len(out.Env))
		for k, v := range out.Env {
			expandedEnv[strings.TrimSpace(k)] = w.expandEnvPlaceholdersLocked(v)
		}
		out.Env = expandedEnv
	}
	if len(out.Headers) > 0 {
		expandedHeaders := make(map[string]string, len(out.Headers))
		for k, v := range out.Headers {
			expandedHeaders[strings.TrimSpace(k)] = w.expandEnvPlaceholdersLocked(v)
		}
		out.Headers = expandedHeaders
	}
	out.Type = out.EffectiveType()
	return out
}

// ResolveExternalMCPs resolves, deduplicates, validates, and expands ${VAR} placeholders for external MCP servers
// attached via assigned skillIDs and memberAttachments (memberAttachments override same-named skill MCPs;
// reserved name "harness" is strictly forbidden).
func (w *Workspace) ResolveExternalMCPs(skillIDs []string, memberAttachments []MCPAttachment) ([]MCPServerSpec, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.resolveExternalMCPsLocked(skillIDs, memberAttachments)
}

func (w *Workspace) resolveExternalMCPsLocked(skillIDs []string, memberAttachments []MCPAttachment) ([]MCPServerSpec, error) {
	if len(skillIDs) == 0 && len(memberAttachments) == 0 {
		return nil, nil
	}
	catalog := w.effectiveMCPCatalogLocked()

	var order []string
	byKey := make(map[string]MCPServerSpec)

	applyAttachment := func(att MCPAttachment) error {
		var rawSpec MCPServerSpec
		switch {
		case att.Inline != nil:
			rawSpec = att.Inline.Clone()
		case strings.TrimSpace(att.Ref) != "":
			ref := strings.TrimSpace(att.Ref)
			if strings.EqualFold(ref, "harness") {
				return fmt.Errorf("external MCP server name %q is reserved for Harness coordination", ref)
			}
			found, ok := catalog[ref]
			if !ok {
				return fmt.Errorf("unknown mcp_servers reference %q", ref)
			}
			rawSpec = found.Clone()
		default:
			return fmt.Errorf("empty mcp_servers attachment")
		}

		if err := validateMCPServerSpec(rawSpec.Name, rawSpec); err != nil {
			return err
		}
		expanded := w.expandMCPServerSpecLocked(rawSpec)
		if err := validateMCPServerSpec(expanded.Name, expanded); err != nil {
			return err
		}

		dedupKey := strings.ToLower(expanded.Name)
		if _, exists := byKey[dedupKey]; !exists {
			order = append(order, dedupKey)
		}
		byKey[dedupKey] = expanded
		return nil
	}

	seenSkills := make(map[string]bool, len(skillIDs))
	for _, rawSkillID := range skillIDs {
		sid := strings.TrimSpace(rawSkillID)
		if sid == "" || seenSkills[sid] {
			continue
		}
		seenSkills[sid] = true
		sk, ok := w.Skills[sid]
		if !ok {
			continue
		}
		for _, att := range sk.MCPServers {
			if err := applyAttachment(att); err != nil {
				return nil, fmt.Errorf("skill %q: %w", sid, err)
			}
		}
	}

	for _, att := range memberAttachments {
		if err := applyAttachment(att); err != nil {
			return nil, err
		}
	}

	if len(order) == 0 {
		return nil, nil
	}
	res := make([]MCPServerSpec, 0, len(order))
	for _, k := range order {
		res = append(res, byKey[k])
	}
	return res, nil
}

func cloneMCPAttachments(in []MCPAttachment) []MCPAttachment {
	if len(in) == 0 {
		return nil
	}
	out := make([]MCPAttachment, len(in))
	for i, a := range in {
		out[i] = a.Clone()
	}
	return out
}

// ResolveMember computes effective runtime parameters for a team member.
// Priority: explicit member fields -> tier from active profile_set -> persona.default_tier / persona defaults -> system default.
func (w *Workspace) ResolveMember(team *Team, memberID, profileSetOverride string) (*ResolvedMember, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()

	if team == nil {
		return nil, fmt.Errorf("nil team")
	}
	member, ok := team.MemberByID(memberID)
	if !ok {
		return nil, fmt.Errorf("member %q not found in team %q", memberID, team.ID)
	}

	var persona *Persona
	if member.Persona != "" {
		if p, exists := w.Personas[member.Persona]; exists {
			cp := *p
			persona = &cp
		}
	}

	// 1. Tier cascade: member.Tier -> persona.DefaultTier -> DefaultTier
	var memberTierProfile ModelProfile
	var hasMemberTier bool
	if member.Tier != "" {
		memberTierProfile, hasMemberTier = w.resolveModelTierLocked(member.Tier, profileSetOverride)
	}

	var personaTierProfile ModelProfile
	var hasPersonaTier bool
	if persona != nil && persona.DefaultTier != "" {
		personaTierProfile, hasPersonaTier = w.resolveModelTierLocked(persona.DefaultTier, profileSetOverride)
	}

	defaultTierProfile, hasDefaultTier := w.resolveModelTierLocked(DefaultTier, profileSetOverride)

	effectiveTier := member.Tier
	if effectiveTier == "" && persona != nil && persona.DefaultTier != "" {
		effectiveTier = persona.DefaultTier
	}
	if effectiveTier == "" {
		effectiveTier = DefaultTier
	}

	// 2. Backend cascade: member.Backend -> member.Tier profile -> persona.DefaultTier profile -> default tier profile -> DefaultBackend
	backend := strings.TrimSpace(member.Backend)
	if backend == "" && hasMemberTier && memberTierProfile.Backend != "" {
		backend = memberTierProfile.Backend
	}
	if backend == "" && hasPersonaTier && personaTierProfile.Backend != "" {
		backend = personaTierProfile.Backend
	}
	if backend == "" && hasDefaultTier && defaultTierProfile.Backend != "" {
		backend = defaultTierProfile.Backend
	}
	if backend == "" {
		backend = DefaultBackend
	}

	// 3. Model cascade: member.Model -> member.Tier profile -> persona.DefaultTier profile -> default tier profile -> DefaultModel
	model := strings.TrimSpace(member.Model)
	if model == "" && hasMemberTier && memberTierProfile.Model != "" {
		model = memberTierProfile.Model
	}
	if model == "" && hasPersonaTier && personaTierProfile.Model != "" {
		model = personaTierProfile.Model
	}
	if model == "" && hasDefaultTier && defaultTierProfile.Model != "" {
		model = defaultTierProfile.Model
	}
	if model == "" {
		model = DefaultModel
	}

	// 4. Effort cascade: member.Effort -> member.Tier profile -> persona.DefaultTier profile -> persona.DefaultEffort -> default tier profile -> DefaultEffort
	effort := strings.TrimSpace(member.Effort)
	if effort == "" && hasMemberTier && memberTierProfile.Effort != "" {
		effort = memberTierProfile.Effort
	}
	if effort == "" && hasPersonaTier && personaTierProfile.Effort != "" {
		effort = personaTierProfile.Effort
	}
	if effort == "" && persona != nil && strings.TrimSpace(persona.DefaultEffort) != "" {
		effort = strings.TrimSpace(persona.DefaultEffort)
	}
	if effort == "" && hasDefaultTier && defaultTierProfile.Effort != "" {
		effort = defaultTierProfile.Effort
	}
	if effort == "" {
		effort = DefaultEffort
	}

	// 5. WorkspaceAccess: member.WorkspaceAccess -> persona.WorkspaceAccess -> WorkspaceReadWrite
	wsAccess := member.WorkspaceAccess
	if wsAccess == "" && persona != nil && persona.WorkspaceAccess != "" {
		wsAccess = persona.WorkspaceAccess
	}
	if wsAccess == "" {
		wsAccess = WorkspaceReadWrite
	}

	// 6. WorkspaceMode: member.WorkspaceMode -> persona.PreferredWorkspaceMode -> WorkspaceShared
	wsMode := member.WorkspaceMode
	if wsMode == "" && persona != nil && persona.PreferredWorkspaceMode != "" {
		wsMode = persona.PreferredWorkspaceMode
	}
	if wsMode == "" {
		wsMode = WorkspaceShared
	}

	// 7. Autonomy: member.Autonomy -> persona.DefaultAutonomy -> team.Defaults.Autonomy -> ws.EffectiveDefaultAutonomy() -> AutonomyWorkspaceAuto
	autonomy := NormalizeAutonomyMode(string(member.Autonomy))
	if autonomy == "" && persona != nil && persona.DefaultAutonomy != "" {
		autonomy = NormalizeAutonomyMode(string(persona.DefaultAutonomy))
	}
	if autonomy == "" && team.Defaults.Autonomy != "" {
		autonomy = NormalizeAutonomyMode(string(team.Defaults.Autonomy))
	}
	if autonomy == "" {
		autonomy = w.effectiveDefaultAutonomyLocked()
	}
	if autonomy == "" {
		autonomy = AutonomyWorkspaceAuto
	}

	// 8. SessionScope & ResetTurns
	scope := member.SessionScope
	if scope == "" {
		scope = SessionScopePersistent
	}
	resetTurns := member.ResetTurns
	if scope == SessionScopeResetEveryNTurns && resetTurns <= 0 {
		resetTurns = 10
	}

	skills := append([]string(nil), member.Skills...)
	env, missing := w.resolveSkillEnvLocked(skills)
	extMCPs, err := w.resolveExternalMCPsLocked(skills, member.MCPServers)
	if err != nil {
		return nil, fmt.Errorf("member %q external MCPs: %w", member.ID, err)
	}

	return &ResolvedMember{
		ID:              member.ID,
		PersonaID:       member.Persona,
		Persona:         persona,
		Tier:            effectiveTier,
		Backend:         backend,
		Model:           model,
		Effort:          effort,
		Autonomy:        autonomy,
		SessionScope:    scope,
		ResetTurns:      resetTurns,
		WorkspaceMode:   wsMode,
		WorkspaceAccess: wsAccess,
		CanComplete:     member.CanComplete,
		Skills:          skills,
		ExternalMCPs:    extMCPs,
		Env:             env,
		MissingEnv:      missing,
	}, nil
}

// GetPersona returns a copy of a loaded Persona by ID.
func (w *Workspace) GetPersona(id string) (*Persona, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	p, ok := w.Personas[id]
	if !ok {
		return nil, false
	}
	cp := *p
	cp.SuggestedSkills = append([]string(nil), p.SuggestedSkills...)
	return &cp, true
}

// ListPersonas returns all personas sorted by ID.
func (w *Workspace) ListPersonas() []*Persona {
	w.mu.RLock()
	defer w.mu.RUnlock()
	ids := make([]string, 0, len(w.Personas))
	for id := range w.Personas {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]*Persona, 0, len(ids))
	for _, id := range ids {
		cp := *w.Personas[id]
		cp.SuggestedSkills = append([]string(nil), cp.SuggestedSkills...)
		out = append(out, &cp)
	}
	return out
}

// GetSkill returns a copy of a loaded Skill by ID.
func (w *Workspace) GetSkill(id string) (*Skill, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	s, ok := w.Skills[id]
	if !ok {
		return nil, false
	}
	cp := *s
	cp.RequiredEnv = append([]string(nil), s.RequiredEnv...)
	cp.MCPServers = cloneMCPAttachments(s.MCPServers)
	return &cp, true
}

// ListSkills returns all skills sorted by ID.
func (w *Workspace) ListSkills() []*Skill {
	w.mu.RLock()
	defer w.mu.RUnlock()
	ids := make([]string, 0, len(w.Skills))
	for id := range w.Skills {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]*Skill, 0, len(ids))
	for _, id := range ids {
		cp := *w.Skills[id]
		cp.RequiredEnv = append([]string(nil), cp.RequiredEnv...)
		cp.MCPServers = cloneMCPAttachments(cp.MCPServers)
		out = append(out, &cp)
	}
	return out
}

// GetTeam returns a deep copy of a loaded Team by ID.
func (w *Workspace) GetTeam(id string) (*Team, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	t, ok := w.Teams[id]
	if !ok {
		return nil, false
	}
	cp := *t
	cp.Topology.Edges = append([]string(nil), t.Topology.Edges...)
	cp.Members = make([]TeamMember, len(t.Members))
	for i, m := range t.Members {
		cp.Members[i] = m
		cp.Members[i].Skills = append([]string(nil), m.Skills...)
		cp.Members[i].AllowedSpawnPersonas = append([]string(nil), m.AllowedSpawnPersonas...)
		cp.Members[i].MCPServers = cloneMCPAttachments(m.MCPServers)
	}
	return &cp, true
}

// ListTeams returns all teams sorted by ID.
func (w *Workspace) ListTeams() []*Team {
	w.mu.RLock()
	defer w.mu.RUnlock()
	ids := make([]string, 0, len(w.Teams))
	for id := range w.Teams {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]*Team, 0, len(ids))
	for _, id := range ids {
		t := w.Teams[id]
		cp := *t
		cp.Topology.Edges = append([]string(nil), t.Topology.Edges...)
		cp.Members = make([]TeamMember, len(t.Members))
		for i, m := range t.Members {
			cp.Members[i] = m
			cp.Members[i].Skills = append([]string(nil), m.Skills...)
			cp.Members[i].AllowedSpawnPersonas = append([]string(nil), m.AllowedSpawnPersonas...)
			cp.Members[i].MCPServers = cloneMCPAttachments(m.MCPServers)
		}
		out = append(out, &cp)
	}
	return out
}

func normalizeLF(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

func hasCRLF(data []byte) bool {
	return bytes.Contains(data, []byte("\r\n")) || bytes.Contains(data, []byte("\r"))
}

func writeAtomicLF(targetPath, content string, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	normalized := normalizeLF(content)
	tmp, err := os.CreateTemp(dir, ".harness-tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.WriteString(normalized); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpName, targetPath, err)
	}
	cleanup = false
	return nil
}
