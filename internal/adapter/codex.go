package adapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// CodexConfig configures CodexAdapter binary location, CODEX_HOME override, and process termination grace periods.
type CodexConfig struct {
	BinaryPath        string
	RealCodexDir      string        // Optional override for ~/.codex (used in tests; defaults to $CODEX_HOME or ~/.codex)
	KillGracePeriod   time.Duration // Default 3s
	CancelGracePeriod time.Duration // Default 3s
}

type codexModelsCacheEntry struct {
	path    string
	size    int64
	modTime time.Time
	valid   bool
	models  []ModelInfo
}

// CodexAdapter implements BackendAdapter for OpenAI Codex CLI (`codex exec --json` / `codex exec resume <thread_id> --json`).
type CodexAdapter struct {
	cfg CodexConfig

	modelsCacheMu sync.RWMutex
	modelsCache   codexModelsCacheEntry
}

// NewCodexAdapter creates a CodexAdapter with sensible defaults.
func NewCodexAdapter(cfg CodexConfig) *CodexAdapter {
	if strings.TrimSpace(cfg.BinaryPath) == "" {
		cfg.BinaryPath = "codex"
	}
	if cfg.KillGracePeriod <= 0 {
		cfg.KillGracePeriod = 3 * time.Second
	}
	if cfg.CancelGracePeriod <= 0 {
		cfg.CancelGracePeriod = 3 * time.Second
	}
	return &CodexAdapter{cfg: cfg}
}

func (c *CodexAdapter) Name() string {
	return "codex"
}

func (c *CodexAdapter) codexDir() (string, error) {
	if strings.TrimSpace(c.cfg.RealCodexDir) != "" {
		return strings.TrimSpace(c.cfg.RealCodexDir), nil
	}
	if envHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); envHome != "" {
		return envHome, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home for ~/.codex: %w", err)
	}
	return filepath.Join(home, ".codex"), nil
}

func (c *CodexAdapter) resolveBinary() (string, error) {
	bin := strings.TrimSpace(c.cfg.BinaryPath)
	if bin == "" {
		bin = "codex"
	}
	if p, err := exec.LookPath(bin); err == nil {
		return p, nil
	}
	// When using default bare "codex" and daemon PATH lacks user-local bin dirs, check OS-specific fallbacks.
	if cand, ok := resolveDefaultFallbackBinary(bin, "codex"); ok {
		return cand, nil
	}
	return "", fmt.Errorf("codex binary %q not found in PATH", bin)
}

// Doctor checks codex CLI installation, version, and ChatGPT/OpenAI authentication readiness without reading token secrets.
func (c *CodexAdapter) Doctor(ctx context.Context) (BackendHealth, error) {
	health := BackendHealth{
		Backend: "codex",
		Details: make(map[string]string),
	}

	foundPath, err := c.resolveBinary()
	if err != nil {
		health.Ready = false
		health.Message = fmt.Sprintf("codex CLI (%q) not installed in PATH; switch profile_set to 'agy-default' or install OpenAI Codex CLI", c.cfg.BinaryPath)
		return health, nil
	}
	health.BinaryPath = foundPath

	verCtx, cancelVer := context.WithTimeout(ctx, 5*time.Second)
	defer cancelVer()
	verCmd := exec.CommandContext(verCtx, foundPath, "--version")
	configureCommandContextGroup(verCmd)
	if out, vErr := verCmd.CombinedOutput(); vErr == nil {
		health.Version = strings.TrimSpace(string(out))
	}

	codexHome, homeErr := c.codexDir()
	if homeErr == nil {
		authPath := filepath.Join(codexHome, "auth.json")
		if info, sErr := os.Stat(authPath); sErr == nil && !info.IsDir() && info.Size() > 2 {
			health.Authenticated = true
			health.Details["auth_file"] = "present"
		} else {
			health.Details["auth_file"] = "missing"
		}
	}

	if !health.Authenticated {
		if strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) != "" || strings.TrimSpace(os.Getenv("CODEX_API_KEY")) != "" {
			health.Authenticated = true
			health.Details["api_key_env"] = "present"
		}
	}

	if !health.Authenticated {
		loginCtx, cancelLogin := context.WithTimeout(ctx, 4*time.Second)
		defer cancelLogin()
		loginCmd := exec.CommandContext(loginCtx, foundPath, "login", "status")
		configureCommandContextGroup(loginCmd)
		if homeErr == nil && strings.TrimSpace(c.cfg.RealCodexDir) != "" {
			loginCmd.Env = mergeEnvMap(os.Environ(), map[string]string{"CODEX_HOME": codexHome})
		}
		if out, lErr := loginCmd.CombinedOutput(); lErr == nil {
			lowerOut := strings.ToLower(strings.TrimSpace(string(out)))
			if strings.Contains(lowerOut, "logged in") && !strings.Contains(lowerOut, "not logged in") {
				health.Authenticated = true
				health.Details["login_status"] = "authenticated"
			}
		}
	}

	health.Ready = true
	if health.Authenticated {
		health.Message = "codex exec JSONL runtime ready and authenticated"
	} else {
		health.Message = "codex binary found (run 'codex login' if ChatGPT/OpenAI session is not initialized)"
	}
	return health, nil
}

// DefaultCodexModels returns the empirically verified ChatGPT subscription model catalog (docs/CODEX_PROTOCOL_SPIKE.md §2).
func DefaultCodexModels() []ModelInfo {
	efforts := []string{"low", "medium", "high", "xhigh"}
	return []ModelInfo{
		{ID: "gpt-6.3-astra", BaseID: "gpt-6.3-astra", DisplayName: "GPT-6.3-Astra", Backend: "codex", AllowedEfforts: efforts},
		{ID: "gpt-6.2-sol", BaseID: "gpt-6.2-sol", DisplayName: "GPT-6.2-Sol", Backend: "codex", AllowedEfforts: efforts},
		{ID: "gpt-6.2-astra", BaseID: "gpt-6.2-astra", DisplayName: "GPT-6.2-Astra", Backend: "codex", AllowedEfforts: efforts},
		{ID: "gpt-6.1-terra", BaseID: "gpt-6.1-terra", DisplayName: "GPT-6.1 Terra", Backend: "codex", AllowedEfforts: efforts},
		{ID: "gpt-6.1-sol", BaseID: "gpt-6.1-sol", DisplayName: "GPT-6.1-Sol", Backend: "codex", AllowedEfforts: efforts},
		{ID: "gpt-6-astra", BaseID: "gpt-6-astra", DisplayName: "GPT-6-Astra", Backend: "codex", AllowedEfforts: efforts},
		{ID: "gpt-6-sol", BaseID: "gpt-6-sol", DisplayName: "GPT-6-Sol", Backend: "codex", AllowedEfforts: efforts},
		{ID: "gpt-6-luna", BaseID: "gpt-6-luna", DisplayName: "GPT-6-Luna", Backend: "codex", AllowedEfforts: efforts},
		{ID: "gpt-5.6-luna", BaseID: "gpt-5.6-luna", DisplayName: "GPT-5.6-Luna", Backend: "codex", AllowedEfforts: efforts},
	}
}

type codexModelsCacheFile struct {
	Models []struct {
		Slug                     string            `json:"slug"`
		DisplayName              string            `json:"display_name"`
		Visibility               string            `json:"visibility"`
		Priority                 int               `json:"priority"`
		SupportedReasoningLevels []json.RawMessage `json:"supported_reasoning_levels"`
	} `json:"models"`
}

func (c *CodexAdapter) readCachedModels() []ModelInfo {
	codexHome, err := c.codexDir()
	if err != nil {
		return nil
	}
	cachePath := filepath.Join(codexHome, "models_cache.json")
	fi, err := os.Stat(cachePath)
	if err != nil {
		c.modelsCacheMu.Lock()
		if c.modelsCache.valid {
			c.modelsCache = codexModelsCacheEntry{}
		}
		c.modelsCacheMu.Unlock()
		return nil
	}

	c.modelsCacheMu.RLock()
	if c.modelsCache.valid &&
		c.modelsCache.path == cachePath &&
		c.modelsCache.size == fi.Size() &&
		c.modelsCache.modTime.Equal(fi.ModTime()) {
		cached := c.modelsCache.models
		c.modelsCacheMu.RUnlock()
		return cached
	}
	c.modelsCacheMu.RUnlock()

	f, err := os.Open(cachePath)
	if err != nil {
		c.modelsCacheMu.Lock()
		c.modelsCache = codexModelsCacheEntry{}
		c.modelsCacheMu.Unlock()
		return nil
	}
	openFI, statErr := f.Stat()
	raw, readErr := io.ReadAll(f)
	_ = f.Close()
	if readErr != nil {
		return nil
	}
	if statErr == nil {
		fi = openFI
	}

	out := parseCodexModelsCacheJSON(raw)

	c.modelsCacheMu.Lock()
	c.modelsCache = codexModelsCacheEntry{
		path:    cachePath,
		size:    fi.Size(),
		modTime: fi.ModTime(),
		valid:   true,
		models:  out,
	}
	c.modelsCacheMu.Unlock()
	return out
}

func parseCodexModelsCacheJSON(raw []byte) []ModelInfo {
	var parsed codexModelsCacheFile
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Models) == 0 {
		return nil
	}

	type rankedModel struct {
		prio int
		idx  int
		info ModelInfo
	}
	var ranked []rankedModel
	for i, m := range parsed.Models {
		slug := strings.TrimSpace(m.Slug)
		if slug == "" {
			continue
		}
		vis := strings.ToLower(strings.TrimSpace(m.Visibility))
		if vis != "" && vis != "list" {
			continue
		}
		disp := strings.TrimSpace(m.DisplayName)
		if disp == "" {
			disp = slug
		}
		efforts := parseCodexReasoningLevels(m.SupportedReasoningLevels)
		if len(efforts) == 0 {
			efforts = []string{"low", "medium", "high", "xhigh"}
		}
		prio := m.Priority
		if prio <= 0 {
			prio = 1000 + i
		}
		ranked = append(ranked, rankedModel{
			prio: prio,
			idx:  i,
			info: ModelInfo{
				ID:             slug,
				BaseID:         slug,
				DisplayName:    disp,
				Backend:        "codex",
				AllowedEfforts: efforts,
			},
		})
	}
	if len(ranked) == 0 {
		return nil
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].prio != ranked[j].prio {
			return ranked[i].prio < ranked[j].prio
		}
		return ranked[i].idx < ranked[j].idx
	})
	out := make([]ModelInfo, 0, len(ranked))
	for _, r := range ranked {
		out = append(out, r.info)
	}
	return out
}

func cloneModelInfos(in []ModelInfo) []ModelInfo {
	if len(in) == 0 {
		return nil
	}
	out := make([]ModelInfo, len(in))
	for i, m := range in {
		if len(m.AllowedEfforts) > 0 {
			eff := make([]string, len(m.AllowedEfforts))
			copy(eff, m.AllowedEfforts)
			m.AllowedEfforts = eff
		}
		out[i] = m
	}
	return out
}

func parseCodexReasoningLevels(rawLevels []json.RawMessage) []string {
	allowedStd := map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true}
	seen := make(map[string]bool, 4)
	var out []string
	for _, item := range rawLevels {
		trimmed := bytes.TrimSpace(item)
		if len(trimmed) == 0 {
			continue
		}
		var lvl string
		switch trimmed[0] {
		case '"':
			_ = json.Unmarshal(trimmed, &lvl)
		case '{':
			var obj struct {
				Effort string `json:"effort"`
				Level  string `json:"level"`
			}
			if json.Unmarshal(trimmed, &obj) == nil {
				lvl = obj.Effort
				if lvl == "" {
					lvl = obj.Level
				}
			}
		}
		lvl = strings.ToLower(strings.TrimSpace(lvl))
		if allowedStd[lvl] && !seen[lvl] {
			seen[lvl] = true
			out = append(out, lvl)
		}
	}
	return out
}

// ListModels returns live visible models from <CODEX_HOME>/models_cache.json (0 network/tokens)
// or falls back to DefaultCodexModels().
func (c *CodexAdapter) ListModels(_ context.Context) ([]ModelInfo, error) {
	if cached := c.readCachedModels(); len(cached) > 0 {
		return cloneModelInfos(cached), nil
	}
	return DefaultCodexModels(), nil
}

// NormalizeCodexModelAndEffort canonicalizes a Codex model name (or "" / "default" -> "" to use CLI default)
// and reasoning effort ("low" | "medium" | "high" | "xhigh").
func NormalizeCodexModelAndEffort(model, effort string, cachedCatalog []ModelInfo) (string, string) {
	rawModel := strings.TrimSpace(model)
	lower := strings.ToLower(rawModel)

	embeddedEffort := ""
	for _, lvl := range []string{"xhigh", "high", "medium", "low"} {
		paren := "(" + lvl + ")"
		if strings.HasSuffix(lower, paren) {
			embeddedEffort = lvl
			rawModel = strings.TrimSpace(rawModel[:len(rawModel)-len(paren)])
			lower = strings.ToLower(rawModel)
			break
		}
	}

	normEffort := strings.ToLower(strings.TrimSpace(effort))
	if normEffort == "" {
		normEffort = embeddedEffort
	}
	switch normEffort {
	case "":
		normEffort = ""
	case "none", "minimal", "low":
		normEffort = "low"
	case "med", "medium":
		normEffort = "medium"
	case "high":
		normEffort = "high"
	case "xhigh", "max", "ultra", "persistent":
		normEffort = "xhigh"
	default:
		normEffort = "medium"
	}

	if lower == "" || lower == "default" || lower == "inherit" {
		return "", normEffort
	}

	catalog := cachedCatalog
	if len(catalog) == 0 {
		catalog = DefaultCodexModels()
	}
	for _, m := range catalog {
		if strings.EqualFold(m.ID, rawModel) || strings.EqualFold(m.DisplayName, rawModel) {
			return m.ID, normEffort
		}
	}

	// If a live models_cache.json is present and an older harness.yaml still references pre-spike placeholders
	// ("gpt-5.4", "gpt-5.3-codex", "gpt-5.4-mini") absent from the user's Codex catalog, map to verified equivalents.
	if len(cachedCatalog) > 0 {
		switch lower {
		case "gpt-5.4", "gpt-5.3-codex":
			return cachedCatalog[0].ID, normEffort
		case "gpt-5.4-mini":
			for _, m := range cachedCatalog {
				if strings.Contains(m.ID, "sol") || strings.Contains(m.ID, "luna") {
					return m.ID, normEffort
				}
			}
			return cachedCatalog[0].ID, normEffort
		}
	}

	slug := strings.ReplaceAll(lower, " ", "-")
	return slug, normEffort
}

type codexRateLimitWindow struct {
	UsedPercent        float64         `json:"usedPercent"`
	WindowDurationMins *int64          `json:"windowDurationMins"`
	ResetsAt           json.RawMessage `json:"resetsAt"`
}

type codexRateLimitSnapshot struct {
	LimitID   string                `json:"limitId"`
	LimitName string                `json:"limitName"`
	PlanType  string                `json:"planType"`
	Primary   *codexRateLimitWindow `json:"primary"`
	Secondary *codexRateLimitWindow `json:"secondary"`
}

type codexGetRateLimitsResult struct {
	OrdinaryUsageAllowed *bool                             `json:"ordinaryUsageAllowed"`
	RateLimits           codexRateLimitSnapshot            `json:"rateLimits"`
	RateLimitsByLimitID  map[string]codexRateLimitSnapshot `json:"rateLimitsByLimitId"`
}

func formatCodexQuotaWindow(w *codexRateLimitWindow, fallback string) (windowID string, label string) {
	if w == nil || w.WindowDurationMins == nil || *w.WindowDurationMins <= 0 {
		return fallback, fallback
	}
	mins := *w.WindowDurationMins
	switch {
	case mins >= 7200:
		return "weekly", "Weekly Limit Remaining"
	case mins >= 240 && mins <= 360:
		return "5h", "Five Hour Limit Remaining"
	case mins == 1440:
		return "24h", "Daily Limit Remaining"
	case mins%60 == 0:
		h := mins / 60
		return fmt.Sprintf("%dh", h), fmt.Sprintf("%dh Limit Remaining", h)
	default:
		return fmt.Sprintf("%dm", mins), fmt.Sprintf("%dm Limit Remaining", mins)
	}
}

func buildCodexQuotaBucket(prefix, fallback string, w *codexRateLimitWindow, usageBlocked bool) (QuotaBucket, bool) {
	if w == nil {
		return QuotaBucket{}, false
	}
	used := w.UsedPercent
	if used < 0 {
		used = 0
	}
	if used > 100 {
		used = 100
	}
	remPct := 100 - used
	if usageBlocked {
		remPct = 0
	}
	win, label := formatCodexQuotaWindow(w, fallback)
	b := QuotaBucket{
		ID:                fmt.Sprintf("%s-%s", prefix, win),
		Name:              label,
		Window:            win,
		RemainingFraction: remPct / 100.0,
		RemainingPct:      remPct,
	}
	var reset time.Time
	var epoch int64
	if json.Unmarshal(w.ResetsAt, &epoch) == nil && epoch > 0 {
		if epoch >= 1e12 {
			reset = time.UnixMilli(epoch)
		} else {
			reset = time.Unix(epoch, 0)
		}
	} else if err := json.Unmarshal(w.ResetsAt, &reset); err != nil {
		return b, true // Missing or malformed reset must not hide a valid balance.
	}
	if !reset.IsZero() && reset.Year() <= 9999 {
		utc := reset.UTC()
		b.ResetTime = &utc
	}
	return b, true
}

// QueryQuota reads live ChatGPT/OpenAI subscription limits (weekly / 5h windows and plan tier)
// for 0 LLM tokens via `codex app-server --stdio` (`account/rateLimits/read`).
func (c *CodexAdapter) QueryQuota(ctx context.Context) (*QuotaSnapshot, error) {
	resolvedBin, err := c.resolveBinary()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBackendUnavailable, err)
	}
	codexHome, err := c.codexDir()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) == "" && strings.TrimSpace(os.Getenv("CODEX_API_KEY")) == "" {
		info, err := os.Stat(filepath.Join(codexHome, "auth.json"))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if err != nil || info.IsDir() || info.Size() <= 2 {
			return nil, fmt.Errorf("%w: codex authentication not configured", ErrBackendUnavailable)
		}
	}

	cmdCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, resolvedBin, "app-server", "--stdio")
	configureCommandContextGroup(cmd)
	if strings.TrimSpace(c.cfg.RealCodexDir) != "" {
		cmd.Env = mergeEnvMap(os.Environ(), map[string]string{"CODEX_HOME": codexHome})
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	registerStartedProcess(cmd)
	defer func() {
		_ = stdin.Close()
		_ = killProcessGroup(cmd)
		_ = cmd.Wait()
		releaseStartedProcess(cmd)
	}()

	writeMsg := func(payload string) error {
		_, err := io.WriteString(stdin, payload+"\n")
		if err != nil && cmdCtx.Err() != nil {
			return cmdCtx.Err()
		}
		return err
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	readReply := func(id int, result any) error {
		for scanner.Scan() {
			var env struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if json.Unmarshal(scanner.Bytes(), &env) != nil || env.ID != id {
				continue
			}
			if len(env.Error) > 0 && string(env.Error) != "null" {
				return fmt.Errorf("codex app-server rejected request %d", id)
			}
			if result != nil {
				return json.Unmarshal(env.Result, result)
			}
			return nil
		}
		if err := cmdCtx.Err(); err != nil {
			return err
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		return fmt.Errorf("codex app-server closed before reply %d", id)
	}

	if err := writeMsg(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"harness","version":"1.0.0"}}}`); err != nil {
		return nil, err
	}
	if err := readReply(1, nil); err != nil {
		return nil, err
	}
	if err := writeMsg(`{"jsonrpc":"2.0","method":"initialized","params":{}}`); err != nil {
		return nil, err
	}
	if err := writeMsg(`{"jsonrpc":"2.0","id":2,"method":"account/rateLimits/read","params":{"excludeResetCreditDetails":true}}`); err != nil {
		return nil, err
	}

	var parsed codexGetRateLimitsResult
	if err := readReply(2, &parsed); err != nil {
		return nil, err
	}

	usageBlocked := parsed.OrdinaryUsageAllowed != nil && !*parsed.OrdinaryUsageAllowed
	snapshots := make([]codexRateLimitSnapshot, 0, 2)
	if len(parsed.RateLimitsByLimitID) > 0 {
		keys := make([]string, 0, len(parsed.RateLimitsByLimitID))
		for k := range parsed.RateLimitsByLimitID {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := parsed.RateLimitsByLimitID[k]
			if strings.TrimSpace(s.LimitID) == "" {
				s.LimitID = k
			}
			snapshots = append(snapshots, s)
		}
	} else {
		snapshots = append(snapshots, parsed.RateLimits)
	}

	var groups []QuotaGroup
	for _, s := range snapshots {
		prefix := strings.TrimSpace(s.LimitID)
		if prefix == "" {
			prefix = "codex"
		}
		var buckets []QuotaBucket
		if b, ok := buildCodexQuotaBucket(prefix, "weekly", s.Primary, usageBlocked); ok {
			buckets = append(buckets, b)
		}
		if b, ok := buildCodexQuotaBucket(prefix, "5h", s.Secondary, usageBlocked); ok {
			buckets = append(buckets, b)
		}
		if len(buckets) == 0 {
			continue
		}
		groupName := "OpenAI Codex"
		if strings.TrimSpace(s.LimitName) != "" {
			groupName = strings.TrimSpace(s.LimitName)
		} else if prefix != "codex" {
			groupName = "OpenAI Codex · " + prefix
		}
		desc := ""
		if plan := strings.TrimSpace(s.PlanType); plan != "" && plan != "unknown" {
			desc = "Plan: " + plan
		}
		groups = append(groups, QuotaGroup{
			Name:        groupName,
			Description: desc,
			Buckets:     buckets,
		})
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("codex returned no quota windows")
	}

	return &QuotaSnapshot{
		Backend:   "codex",
		FetchedAt: time.Now().UTC(),
		Groups:    groups,
	}, nil
}

// StartSession validates the codex binary and creates a stateless-per-turn codexSession
// backed by persistent Codex thread storage (`codex exec` -> `codex exec resume <thread_id>`).
func (c *CodexAdapter) StartSession(_ context.Context, cfg SessionConfig) (AgentSession, error) {
	resolvedBin, err := c.resolveBinary()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBackendUnavailable, err)
	}

	cfg.Autonomy = NormalizeAutonomyMode(string(cfg.Autonomy))
	resumeID := strings.TrimSpace(cfg.ResumeProviderSessionID)

	return &codexSession{
		adapter:            c,
		binaryPath:         resolvedBin,
		cfg:                cfg,
		sessionID:          resumeID,
		model:              cfg.Model,
		effort:             cfg.Effort,
		autonomy:           cfg.Autonomy,
		initialTurnPending: resumeID == "",
	}, nil
}

type activeCodexProc struct {
	cmd       *exec.Cmd
	waitDone  chan struct{}
	cancelled atomic.Bool
}

type codexSession struct {
	adapter    *CodexAdapter
	binaryPath string
	cfg        SessionConfig

	turnMu sync.Mutex

	stateMu            sync.RWMutex
	sessionID          string
	model              string
	effort             string
	autonomy           AutonomyMode
	initialTurnPending bool
	closed             bool

	procMu     sync.Mutex
	activeProc *activeCodexProc
}

func (s *codexSession) ProviderSessionID() string {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.sessionID
}

func (s *codexSession) setProviderSessionID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	s.stateMu.Lock()
	s.sessionID = id
	s.initialTurnPending = false
	s.stateMu.Unlock()
}

func (s *codexSession) isClosed() bool {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.closed
}

// SetModel updates the model and reasoning effort used on subsequent `codex exec` / `codex exec resume` turns.
func (s *codexSession) SetModel(_ context.Context, model, effort string) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.closed {
		return ErrSessionClosed
	}
	s.model = strings.TrimSpace(model)
	s.effort = strings.TrimSpace(effort)
	return nil
}

// SetAutonomy updates the autonomy/sandbox policy applied on subsequent `codex exec` / `codex exec resume` turns.
func (s *codexSession) SetAutonomy(_ context.Context, mode AutonomyMode) error {
	norm := NormalizeAutonomyMode(string(mode))
	if norm == "" {
		norm = AutonomyWorkspaceAuto
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.closed {
		return ErrSessionClosed
	}
	s.autonomy = norm
	return nil
}

// ResolvePermission returns ErrPermissionNotFound because non-interactive `codex exec` runs with approval_policy="never" (or full bypass).
func (s *codexSession) ResolvePermission(_ context.Context, requestID string, _ bool) error {
	return fmt.Errorf("%w: %q", ErrPermissionNotFound, requestID)
}

// CancelTurn terminates any currently running `codex exec` process group (`SIGTERM -> grace -> SIGKILL`).
func (s *codexSession) CancelTurn(_ context.Context) error {
	s.procMu.Lock()
	proc := s.activeProc
	s.procMu.Unlock()
	if proc == nil {
		return nil
	}
	proc.cancelled.Store(true)
	terminateProcessGroup(proc.cmd, proc.waitDone, s.adapter.cfg.CancelGracePeriod)
	return nil
}

// Close marks the session closed and terminates any in-flight `codex exec` process group.
func (s *codexSession) Close() error {
	s.stateMu.Lock()
	s.closed = true
	s.stateMu.Unlock()

	s.procMu.Lock()
	proc := s.activeProc
	s.procMu.Unlock()
	if proc != nil {
		proc.cancelled.Store(true)
		terminateProcessGroup(proc.cmd, proc.waitDone, s.adapter.cfg.KillGracePeriod)
	}
	return nil
}

// PromptTurn executes a single non-interactive turn via `codex exec --json` (first turn)
// or `codex exec resume <thread_id> --json` (subsequent/resumed turns), streaming JSONL updates.
func (s *codexSession) PromptTurn(ctx context.Context, prompt string, handler StreamHandler) (TurnResult, error) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()

	if s.isClosed() {
		return TurnResult{}, ErrSessionClosed
	}
	if err := ctx.Err(); err != nil {
		return TurnResult{}, err
	}

	start := time.Now()

	s.stateMu.RLock()
	sid := s.sessionID
	rawModel := s.model
	rawEffort := s.effort
	autonomy := s.autonomy
	injectBootstrap := sid == "" && s.initialTurnPending
	s.stateMu.RUnlock()

	isResume := sid != ""
	stdinPayload := s.composeStdinPrompt(prompt, injectBootstrap)
	args, envOverrides := s.buildTurnArgsAndEnv(sid, isResume, rawModel, rawEffort, autonomy)

	cwd := strings.TrimSpace(s.cfg.Cwd)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	cmd := exec.Command(s.binaryPath, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	configureProcessGroup(cmd)
	cmd.Env = mergeEnvMap(os.Environ(), envOverrides)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return TurnResult{}, fmt.Errorf("codex stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return TurnResult{}, fmt.Errorf("codex stdout pipe: %w", err)
	}
	var stderrBuf limitedBuffer
	stderrBuf.max = 32 * 1024
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		return TurnResult{}, fmt.Errorf("start codex exec: %w", err)
	}
	registerStartedProcess(cmd)

	proc := &activeCodexProc{
		cmd:      cmd,
		waitDone: make(chan struct{}),
	}

	s.procMu.Lock()
	s.activeProc = proc
	s.procMu.Unlock()

	// Re-check session close / ctx cancel right after registering proc to eliminate close-vs-start race.
	if s.isClosed() {
		proc.cancelled.Store(true)
		go terminateProcessGroup(cmd, proc.waitDone, s.adapter.cfg.KillGracePeriod)
	}

	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			proc.cancelled.Store(true)
			terminateProcessGroup(cmd, proc.waitDone, s.adapter.cfg.CancelGracePeriod)
		case <-stopWatch:
		}
	}()

	defer func() {
		close(stopWatch)
		s.procMu.Lock()
		if s.activeProc == proc {
			s.activeProc = nil
		}
		s.procMu.Unlock()
	}()

	// Deliver full prompt envelope over stdin and close EOF so long system prompts never hit ARG_MAX or ps aux.
	go func() {
		_, _ = io.WriteString(stdinPipe, stdinPayload)
		_ = stdinPipe.Close()
	}()

	state := newCodexTurnStreamState(handler)
	scanErr := readCodexJSONLStream(stdoutPipe, s, state)

	// Per Go os/exec.StdoutPipe contract, cmd.Wait() MUST be called strictly after all reads from stdoutPipe finish.
	waitErr := cmd.Wait()
	releaseStartedProcess(cmd)
	close(proc.waitDone)

	finalSID := s.ProviderSessionID()
	finalText := state.finalText()

	res := TurnResult{
		ProviderSessionID: finalSID,
		StopReason:        "end_turn",
		ToolCallsCount:    state.toolCallsCount,
		DurationMs:        time.Since(start).Milliseconds(),
		Text:              finalText,
		Usage:             state.lastUsage,
	}

	if proc.cancelled.Load() || ctx.Err() != nil {
		res.StopReason = "cancelled"
		if ctxErr := ctx.Err(); ctxErr != nil {
			return res, ctxErr
		}
		if s.isClosed() {
			return res, ErrSessionClosed
		}
		return res, context.Canceled
	}

	if scanErr != nil {
		res.StopReason = "error"
		return res, fmt.Errorf("read codex jsonl stream: %w (stderr: %s)", scanErr, strings.TrimSpace(stderrBuf.String()))
	}

	if state.turnFailed || waitErr != nil {
		res.StopReason = "error"
		errDetail := strings.TrimSpace(state.errMsg)
		if errDetail == "" {
			errDetail = strings.TrimSpace(stderrBuf.String())
		}
		if waitErr != nil && errDetail != "" {
			return res, fmt.Errorf("codex exec failed: %s (%w)", errDetail, waitErr)
		}
		if waitErr != nil {
			return res, fmt.Errorf("codex exec failed: %w", waitErr)
		}
		return res, fmt.Errorf("codex turn failed: %s", errDetail)
	}

	// Mark initial bootstrap consumed even if a test mock omitted thread.started.
	s.stateMu.Lock()
	s.initialTurnPending = false
	s.stateMu.Unlock()

	if handler != nil {
		handler(StreamEvent{
			Type:  StreamTurnCompleted,
			Text:  finalText,
			Usage: state.lastUsage,
		})
	}
	return res, nil
}

func (s *codexSession) composeStdinPrompt(prompt string, injectBootstrap bool) string {
	if !injectBootstrap {
		return prompt
	}
	var parts []string
	if sys := strings.TrimSpace(s.cfg.SystemPromptAppend); sys != "" {
		parts = append(parts, "<system_instructions>\n"+sys+"\n</system_instructions>")
	}
	if brief := strings.TrimSpace(s.cfg.BootstrapBrief); brief != "" && !strings.Contains(prompt, brief) {
		parts = append(parts, brief)
	}
	parts = append(parts, prompt)
	return strings.Join(parts, "\n\n")
}

func (s *codexSession) buildTurnArgsAndEnv(
	sid string,
	isResume bool,
	rawModel, rawEffort string,
	autonomy AutonomyMode,
) ([]string, map[string]string) {
	cachedCatalog := s.adapter.readCachedModels()
	normModel, normEffort := NormalizeCodexModelAndEffort(rawModel, rawEffort, cachedCatalog)
	normAuto := NormalizeAutonomyMode(string(autonomy))

	var args []string
	if isResume {
		args = []string{"exec", "resume", sid, "--json", "--skip-git-repo-check"}
	} else {
		args = []string{"exec", "--json", "--skip-git-repo-check"}
	}

	// Isolate from user's ~/.codex/config.toml, ~/.codex/hooks.json, and custom .rules while preserving CODEX_HOME auth.
	if s.cfg.IsolateGlobalMCP {
		args = append(args, "--ignore-user-config", "--ignore-rules", "--disable", "hooks")
	}

	// Forbid nested Codex subagent spawning inside Harness Team Runs.
	forbidSubagents := s.cfg.DisableBuiltinSubagents || (s.cfg.RunID != "" && s.cfg.CoordinationMCP != nil)
	if forbidSubagents {
		if !isResume {
			args = append(args, "--no-subagents")
		}
		args = append(args, "--disable", "multi_agent", "--disable", "multi_agent_v2")
	}

	cwd := strings.TrimSpace(s.cfg.Cwd)
	if !isResume && cwd != "" {
		args = append(args, "-C", cwd)
	}

	var writeDirs []string
	for _, d := range s.cfg.writeDirs() {
		if trimmed := strings.TrimSpace(d); trimmed != "" {
			writeDirs = append(writeDirs, trimmed)
		}
	}

	// Autonomy & Sandbox flags (`exec` vs `exec resume` per docs/CODEX_PROTOCOL_SPIKE.md §1.4).
	if normAuto == AutonomyFullAuto {
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	} else {
		if !isResume {
			args = append(args, "-s", "workspace-write", "-c", `approval_policy="never"`)
			for _, d := range writeDirs {
				args = append(args, "--add-dir", d)
			}
		} else {
			args = append(args, "-c", `sandbox_mode="workspace-write"`, "-c", `approval_policy="never"`)
			if len(writeDirs) > 0 {
				if rawRoots, err := json.Marshal(writeDirs); err == nil {
					args = append(args, "-c", "sandbox_workspace_write.writable_roots="+string(rawRoots))
				}
			}
		}
	}

	if normModel != "" {
		args = append(args, "-m", normModel)
	}
	if normEffort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", normEffort))
	}

	envMap := make(map[string]string, len(s.cfg.Env)+2)
	if strings.TrimSpace(s.adapter.cfg.RealCodexDir) != "" {
		envMap["CODEX_HOME"] = strings.TrimSpace(s.adapter.cfg.RealCodexDir)
	}
	for k, v := range s.cfg.Env {
		if strings.TrimSpace(k) != "" {
			envMap[k] = v
		}
	}

	// Inject Harness Streamable HTTP Coordination MCP (`default_tools_approval_mode="approve"` is CRITICAL
	// when approval_policy="never" so Codex never rejects internal Harness MCP calls!).
	coordSrvName := "harness"
	if s.cfg.CoordinationMCP != nil && strings.TrimSpace(s.cfg.CoordinationMCP.EndpointURL) != "" {
		coordSrvName = sanitizeCodexMCPName(s.cfg.CoordinationMCP.ServerName)
		tomlCoordKey := formatCodexTOMLMCPKey(coordSrvName)
		endpoint := strings.TrimSpace(s.cfg.CoordinationMCP.EndpointURL)
		args = append(args,
			"-c", fmt.Sprintf("mcp_servers.%s.url=%s", tomlCoordKey, tomlQuote(endpoint)),
			"-c", fmt.Sprintf("mcp_servers.%s.default_tools_approval_mode=\"approve\"", tomlCoordKey),
		)
		if tok := strings.TrimSpace(s.cfg.CoordinationMCP.BearerToken); tok != "" {
			args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.bearer_token_env_var=\"HARNESS_AGENT_TOKEN\"", tomlCoordKey))
			envMap["HARNESS_AGENT_TOKEN"] = tok
		}
	}

	// Inject explicitly attached external MCP servers (both `codex exec` and `codex exec resume`).
	for _, ext := range s.cfg.ExternalMCPs {
		rawName := strings.TrimSpace(ext.Name)
		if rawName == "" || strings.EqualFold(rawName, "harness") || strings.EqualFold(rawName, coordSrvName) {
			continue
		}
		cleanName := sanitizeCodexExternalMCPName(rawName)
		if cleanName == "" || strings.EqualFold(cleanName, "harness") || strings.EqualFold(cleanName, coordSrvName) {
			continue
		}
		tomlKey := formatCodexTOMLMCPKey(cleanName)

		typ := strings.ToLower(strings.TrimSpace(ext.Type))
		urlStr := strings.TrimSpace(ext.URL)
		cmdStr := strings.TrimSpace(ext.Command)
		isHTTP := typ == "http" || (typ == "" && urlStr != "" && cmdStr == "")

		if isHTTP && urlStr != "" {
			args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.url=%s", tomlKey, tomlQuote(urlStr)))
			if len(ext.Headers) > 0 {
				args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.http_headers=%s", tomlKey, tomlInlineTable(ext.Headers)))
			}
			if normAuto != AutonomySupervised {
				args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.default_tools_approval_mode=\"approve\"", tomlKey))
			}
			continue
		}

		if cmdStr != "" {
			args = append(args,
				"-c", fmt.Sprintf("mcp_servers.%s.command=%s", tomlKey, tomlQuote(cmdStr)),
				"-c", fmt.Sprintf("mcp_servers.%s.args=%s", tomlKey, tomlStringArray(ext.Args)),
			)
			if len(ext.Env) > 0 {
				envKeys := make([]string, 0, len(ext.Env))
				for k, v := range ext.Env {
					kTrim := strings.TrimSpace(k)
					if kTrim == "" {
						continue
					}
					envKeys = append(envKeys, kTrim)
					envMap[kTrim] = v
				}
				if len(envKeys) > 0 {
					sort.Strings(envKeys)
					args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.env_vars=%s", tomlKey, tomlStringArray(envKeys)))
				}
			}
			if normAuto != AutonomySupervised {
				args = append(args, "-c", fmt.Sprintf("mcp_servers.%s.default_tools_approval_mode=\"approve\"", tomlKey))
			}
		}
	}

	// Always read prompt from stdin ("-").
	args = append(args, "-")
	return args, envMap
}

func sanitizeCodexExternalMCPName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

func formatCodexTOMLMCPKey(clean string) string {
	for _, r := range clean {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
			return tomlQuote(clean)
		}
	}
	return clean
}

func tomlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func tomlStringArray(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, tomlQuote(it))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func tomlInlineTable(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		if strings.TrimSpace(k) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s = %s", tomlQuote(strings.TrimSpace(k)), tomlQuote(m[k])))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func sanitizeCodexMCPName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "harness"
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "harness"
	}
	return b.String()
}

func mergeEnvMap(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		eq := strings.IndexByte(kv, '=')
		if eq > 0 {
			if _, replaced := overrides[kv[:eq]]; replaced {
				continue
			}
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

// --- JSONL Stream Parser for `codex exec --json` ---

func readCodexJSONLStream(r io.Reader, sess *codexSession, state *codexTurnStreamState) error {
	lr := newBoundedLineReader(r, maxAdapterLineBytes)
	for {
		line, oversized, err := lr.readLine()
		if !oversized && len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 && trimmed[0] == '{' {
				state.processJSONLLine(sess, trimmed)
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

type codexJSONLEvent struct {
	Type      string         `json:"type"`
	ThreadID  string         `json:"thread_id,omitempty"`
	SessionID string         `json:"session_id,omitempty"`
	Message   string         `json:"message,omitempty"`
	Item      codexJSONLItem `json:"item,omitempty"`
	Usage     *struct {
		InputTokens           int64 `json:"input_tokens"`
		CachedInputTokens     int64 `json:"cached_input_tokens"`
		CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
		OutputTokens          int64 `json:"output_tokens"`
		ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
		TotalTokens           int64 `json:"total_tokens"`
	} `json:"usage,omitempty"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type codexJSONLItem struct {
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	Text        string          `json:"text,omitempty"`
	Phase       string          `json:"phase,omitempty"`
	Content     json.RawMessage `json:"content,omitempty"`
	SummaryText json.RawMessage `json:"summary_text,omitempty"`
	Summary     json.RawMessage `json:"summary,omitempty"`
	Server      string          `json:"server,omitempty"`
	Tool        string          `json:"tool,omitempty"`
	Name        string          `json:"name,omitempty"`
	Command     string          `json:"command,omitempty"`
	Query       string          `json:"query,omitempty"`
	Arguments        json.RawMessage `json:"arguments,omitempty"`
	Changes          json.RawMessage `json:"changes,omitempty"`
	Status           string          `json:"status,omitempty"`
	ExitCode         *int            `json:"exit_code,omitempty"`
	AggregatedOutput string          `json:"aggregated_output,omitempty"`
	Output           string          `json:"output,omitempty"`
	Result           json.RawMessage `json:"result,omitempty"`
	Error            json.RawMessage `json:"error,omitempty"`
	Message     string          `json:"message,omitempty"`
	Severity    string          `json:"severity,omitempty"`
}

type codexTurnStreamState struct {
	handler           StreamHandler
	seenToolCalls     map[string]bool
	emittedTextLen    map[string]int
	emittedThoughtLen map[string]int
	answerItemOrder   int
	toolCallsCount    int
	answerBuilder     strings.Builder
	commentaryBuilder strings.Builder
	lastUsage         *TokenUsage
	turnFailed        bool
	errMsg            string
}

func newCodexTurnStreamState(handler StreamHandler) *codexTurnStreamState {
	return &codexTurnStreamState{
		handler:           handler,
		seenToolCalls:     make(map[string]bool),
		emittedTextLen:    make(map[string]int),
		emittedThoughtLen: make(map[string]int),
	}
}

func (st *codexTurnStreamState) finalText() string {
	ans := st.answerBuilder.String()
	if strings.TrimSpace(ans) != "" {
		return ans
	}
	return strings.TrimSpace(st.commentaryBuilder.String())
}

func (st *codexTurnStreamState) emit(ev StreamEvent) {
	if st.handler != nil {
		st.handler(ev)
	}
}

func (st *codexTurnStreamState) processJSONLLine(sess *codexSession, rawLine []byte) {
	var ev codexJSONLEvent
	if err := json.Unmarshal(rawLine, &ev); err != nil {
		return
	}

	if ev.Usage != nil {
		tot := ev.Usage.TotalTokens
		if tot == 0 {
			tot = ev.Usage.InputTokens + ev.Usage.OutputTokens
		}
		u := &TokenUsage{
			InputTokens:       ev.Usage.InputTokens,
			OutputTokens:      ev.Usage.OutputTokens,
			CachedReadTokens:  ev.Usage.CachedInputTokens,
			CachedWriteTokens: ev.Usage.CacheWriteInputTokens,
			ThoughtTokens:     ev.Usage.ReasoningOutputTokens,
			TotalTokens:       tot,
		}
		st.lastUsage = u
		st.emit(StreamEvent{
			Type:  StreamUsageUpdate,
			Usage: u,
		})
	}

	switch ev.Type {
	case "thread.started":
		tid := strings.TrimSpace(ev.ThreadID)
		if tid == "" {
			tid = strings.TrimSpace(ev.SessionID)
		}
		if tid != "" && sess != nil {
			sess.setProviderSessionID(tid)
		}

	case "item.started", "item.updated", "item.completed":
		if ev.Item.Type != "" {
			st.processItemEvent(ev.Type, &ev.Item)
		}

	case "turn.failed":
		st.turnFailed = true
		if ev.Error != nil && strings.TrimSpace(ev.Error.Message) != "" {
			st.errMsg = strings.TrimSpace(ev.Error.Message)
		} else if strings.TrimSpace(ev.Message) != "" {
			st.errMsg = strings.TrimSpace(ev.Message)
		}

	case "error":
		st.turnFailed = true
		if strings.TrimSpace(ev.Message) != "" {
			st.errMsg = strings.TrimSpace(ev.Message)
		} else if ev.Error != nil && strings.TrimSpace(ev.Error.Message) != "" {
			st.errMsg = strings.TrimSpace(ev.Error.Message)
		}
	}
}

func (st *codexTurnStreamState) processItemEvent(evType string, item *codexJSONLItem) {
	itemID := strings.TrimSpace(item.ID)

	switch item.Type {
	case "reasoning":
		txt := extractCodexReasoningText(item)
		if txt == "" {
			return
		}
		delta := computeIncrementalDelta(st.emittedThoughtLen, itemID, txt)
		if delta != "" {
			if evType == "item.completed" && !strings.HasSuffix(delta, "\n") {
				delta += "\n"
			}
			st.emit(StreamEvent{
				Type:      StreamThoughtDelta,
				Text:      delta,
				MessageID: itemID,
			})
		}

	case "agent_message":
		txt := item.Text
		if txt == "" && len(item.Content) > 0 {
			txt = extractACPTextContent(item.Content)
		}
		if txt == "" {
			return
		}
		if strings.EqualFold(strings.TrimSpace(item.Phase), "commentary") {
			delta := computeIncrementalDelta(st.emittedThoughtLen, "commentary:"+itemID, txt)
			if delta != "" {
				st.commentaryBuilder.WriteString(delta)
				if evType == "item.completed" && !strings.HasSuffix(delta, "\n") {
					st.commentaryBuilder.WriteString("\n")
					delta += "\n"
				}
				st.emit(StreamEvent{
					Type:      StreamThoughtDelta,
					Text:      delta,
					MessageID: itemID,
				})
			}
			return
		}

		_, seenBefore := st.emittedTextLen[itemID]
		delta := computeIncrementalDelta(st.emittedTextLen, itemID, txt)
		if delta == "" {
			return
		}
		if !seenBefore {
			if st.answerItemOrder > 0 && st.answerBuilder.Len() > 0 {
				delta = "\n\n" + delta
			}
			st.answerItemOrder++
		}
		st.answerBuilder.WriteString(delta)
		st.emit(StreamEvent{
			Type:      StreamTextDelta,
			Text:      delta,
			MessageID: itemID,
		})

	case "mcp_tool_call":
		toolName := strings.TrimSpace(item.Tool)
		if item.Server != "" && toolName != "" {
			toolName = strings.TrimSpace(item.Server) + "/" + toolName
		} else if toolName == "" {
			toolName = "mcp_tool_call"
		}
		status := normalizeCodexToolStatus(evType, item.Status, item.ExitCode, item.Error)
		st.emitToolItem(itemID, toolName, "mcp", toolName, status, item.Arguments, extractCodexToolResult(item))

	case "command_execution":
		var args json.RawMessage
		if strings.TrimSpace(item.Command) != "" {
			args = marshalSingleStringJSONObject(`{"command":`, item.Command)
		}
		status := normalizeCodexToolStatus(evType, item.Status, item.ExitCode, item.Error)
		st.emitToolItem(itemID, "command_execution", "execute", item.Command, status, args, extractCodexToolResult(item))

	case "file_change":
		status := normalizeCodexToolStatus(evType, item.Status, item.ExitCode, item.Error)
		st.emitToolItem(itemID, "file_change", "edit", "file_change", status, item.Changes, nil)

	case "tool_call", "dynamic_tool_call":
		toolName := strings.TrimSpace(item.Tool)
		if toolName == "" {
			toolName = strings.TrimSpace(item.Name)
		}
		if toolName == "" {
			toolName = item.Type
		}
		status := normalizeCodexToolStatus(evType, item.Status, item.ExitCode, item.Error)
		st.emitToolItem(itemID, toolName, "execute", toolName, status, item.Arguments, extractCodexToolResult(item))

	case "web_search":
		var args json.RawMessage
		if strings.TrimSpace(item.Query) != "" {
			args = marshalSingleStringJSONObject(`{"query":`, item.Query)
		}
		status := normalizeCodexToolStatus(evType, item.Status, item.ExitCode, item.Error)
		st.emitToolItem(itemID, "web_search", "search", item.Query, status, args, nil)

	case "error":
		// Ignore non-fatal warnings (e.g. model change warning on `codex exec resume -m <new_model>`).
		if strings.EqualFold(strings.TrimSpace(item.Severity), "warning") {
			return
		}
		if strings.TrimSpace(item.Message) != "" {
			st.errMsg = strings.TrimSpace(item.Message)
		}
	}
}

// marshalSingleStringJSONObject formats `{"<key>":"<val>"}` with exact encoding/json parity
// while avoiding map[string]string and reflection allocations on the common printable-ASCII path.
func marshalSingleStringJSONObject(prefix, val string) json.RawMessage {
	simple := true
	for i := 0; i < len(val); i++ {
		c := val[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			simple = false
			break
		}
	}
	if simple {
		buf := make([]byte, 0, len(prefix)+len(val)+3)
		buf = append(buf, prefix...)
		buf = append(buf, '"')
		buf = append(buf, val...)
		buf = append(buf, '"', '}')
		return json.RawMessage(buf)
	}
	quoted, err := json.Marshal(val)
	if err != nil {
		return nil
	}
	buf := make([]byte, 0, len(prefix)+len(quoted)+1)
	buf = append(buf, prefix...)
	buf = append(buf, quoted...)
	buf = append(buf, '}')
	return json.RawMessage(buf)
}

func (st *codexTurnStreamState) emitToolItem(
	itemID, toolName, toolKind, title, status string,
	args json.RawMessage,
	toolResult *ToolOutputChunk,
) {
	tcID := itemID
	if tcID == "" {
		tcID = fmt.Sprintf("codex_tc_%d", st.toolCallsCount+1)
	}
	trimmedArgs := bytes.TrimSpace(args)
	if bytes.Equal(trimmedArgs, jsonNullBytes) {
		args = nil
	}

	if !st.seenToolCalls[tcID] {
		st.seenToolCalls[tcID] = true
		st.toolCallsCount++
		st.emit(StreamEvent{
			Type:       StreamToolCall,
			ToolCallID: tcID,
			ToolName:   toolName,
			ToolStatus: status,
			ToolKind:   toolKind,
			Title:      title,
			ToolArgs:   args,
			ToolResult: toolResult,
		})
		return
	}

	st.emit(StreamEvent{
		Type:       StreamToolCallUpdate,
		ToolCallID: tcID,
		ToolName:   toolName,
		ToolStatus: status,
		ToolKind:   toolKind,
		Title:      title,
		ToolArgs:   args,
		ToolResult: toolResult,
	})
}

func normalizeCodexToolStatus(evType, rawStatus string, exitCode *int, rawErr json.RawMessage) string {
	trimmedErr := bytes.TrimSpace(rawErr)
	hasErr := len(trimmedErr) > 0 && !bytes.Equal(trimmedErr, jsonNullBytes)
	if hasErr {
		return "failed"
	}
	if exitCode != nil && *exitCode != 0 {
		return "failed"
	}
	switch strings.ToLower(strings.TrimSpace(rawStatus)) {
	case "in_progress", "running", "pending":
		return "running"
	case "failed", "error", "denied":
		return "failed"
	case "completed", "success", "done":
		return "completed"
	}
	if evType == "item.completed" {
		return "completed"
	}
	return "running"
}

func extractCodexReasoningText(item *codexJSONLItem) string {
	if item.Text != "" {
		return item.Text
	}
	for _, raw := range []json.RawMessage{item.SummaryText, item.Summary, item.Content} {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			continue
		}
		if trimmed[0] == '[' {
			var strArr []string
			if json.Unmarshal(trimmed, &strArr) == nil && len(strArr) > 0 {
				return strings.Join(strArr, "\n")
			}
		}
		if txt := extractACPTextContent(trimmed); txt != "" {
			return txt
		}
	}
	return ""
}

func computeIncrementalDelta(seenMap map[string]int, key, fullText string) string {
	if key == "" {
		return fullText
	}
	prev := seenMap[key]
	if len(fullText) <= prev {
		return ""
	}
	seenMap[key] = len(fullText)
	return fullText[prev:]
}
