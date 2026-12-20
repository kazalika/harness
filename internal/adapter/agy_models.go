package adapter

import "strings"

// NormalizeAgyModel normalizes human-readable names ("Gemini 4 Carbon", effort "high")
// or raw ACP slugs into exact agy modelId values per docs/AGY_PROTOCOL_SPIKE.md §3.2.
func NormalizeAgyModel(model, effort string) string {
	rawModel := strings.TrimSpace(model)
	lower := strings.ToLower(rawModel)

	// Extract embedded effort if present in parentheses or hyphen suffix, e.g. "Gemini 4 Carbon (High)" or "gemini-4-neon-xhigh".
	embeddedEffort := ""
	for _, lvl := range []string{"xhigh", "high", "medium", "low"} {
		paren := "(" + lvl + ")"
		if strings.HasSuffix(lower, paren) {
			embeddedEffort = lvl
			lower = strings.TrimSpace(strings.TrimSuffix(lower, paren))
			break
		}
		hyphen := "-" + lvl
		if strings.HasSuffix(lower, hyphen) {
			embeddedEffort = lvl
			lower = strings.TrimSuffix(lower, hyphen)
			break
		}
	}

	// Orchestrator models take NO effort suffix.
	switch lower {
	case "orchestrator (neon)", "gemini-pro-orchestrator-neon", "orchestrator-neon":
		return "gemini-pro-orchestrator-neon"
	case "orchestrator (carbon)", "orchestrator", "gemini-pro-orchestrator", "orchestrator-carbon":
		return "gemini-pro-orchestrator"
	}

	base := ""
	allowXHigh := false

	switch lower {
	case "", "gemini 4 neon", "neon", "gemini-4-neon":
		base = "gemini-4-neon"
		allowXHigh = true
	case "gemini 4 carbon", "carbon", "gemini-4-carbon":
		base = "gemini-4-carbon"
		allowXHigh = false
	case "gemini 4 hydrogen", "hydrogen", "gemini-4-hydrogen":
		base = "gemini-4-hydrogen"
		allowXHigh = true
	case "claude opus 5.5", "claude-opus-5-5", "claude-opus-5.5", "opus 5.5":
		base = "claude-opus-5-5"
		allowXHigh = false
	case "claude sonnet 5.5", "claude-sonnet-5-5", "claude-sonnet-5.5", "sonnet 5.5":
		base = "claude-sonnet-5-5"
		allowXHigh = false
	default:
		// Custom or future slug: normalize spaces/dots to hyphens, allow xhigh unless carbon/claude.
		slug := strings.ReplaceAll(lower, " ", "-")
		slug = strings.ReplaceAll(slug, ".", "-")
		base = slug
		allowXHigh = !strings.Contains(slug, "carbon") && !strings.HasPrefix(slug, "claude-")
	}

	eff := strings.ToLower(strings.TrimSpace(effort))
	if eff == "" {
		eff = embeddedEffort
	}
	switch eff {
	case "none", "low":
		eff = "low"
	case "", "medium", "med":
		eff = "medium"
	case "high":
		eff = "high"
	case "xhigh", "max":
		if allowXHigh {
			eff = "xhigh"
		} else {
			eff = "high"
		}
	default:
		eff = "medium"
	}

	return base + "-" + eff
}

// QuotaGroupForModel returns the agy usage bucket group prefix ("gemini" or "3p") for a model.
func QuotaGroupForModel(model string) string {
	norm := NormalizeAgyModel(model, "")
	if strings.HasPrefix(norm, "claude-") || strings.HasPrefix(norm, "gpt-") || strings.HasPrefix(norm, "3p-") {
		return "3p"
	}
	return "gemini"
}

// DefaultAgyModels returns the empirical catalog of agy models from docs/AGY_PROTOCOL_SPIKE.md §3.1.
func DefaultAgyModels() []ModelInfo {
	return []ModelInfo{
		{ID: "gemini-4-neon-high", BaseID: "gemini-4-neon", DisplayName: "Gemini 4 Neon (High)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high", "xhigh"}, QuotaGroup: "gemini"},
		{ID: "gemini-4-neon-xhigh", BaseID: "gemini-4-neon", DisplayName: "Gemini 4 Neon (XHigh)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high", "xhigh"}, QuotaGroup: "gemini"},
		{ID: "gemini-4-neon-medium", BaseID: "gemini-4-neon", DisplayName: "Gemini 4 Neon (Medium)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high", "xhigh"}, QuotaGroup: "gemini"},
		{ID: "gemini-4-neon-low", BaseID: "gemini-4-neon", DisplayName: "Gemini 4 Neon (Low)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high", "xhigh"}, QuotaGroup: "gemini"},
		{ID: "gemini-4-carbon-high", BaseID: "gemini-4-carbon", DisplayName: "Gemini 4 Carbon (High)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high"}, QuotaGroup: "gemini"},
		{ID: "gemini-4-carbon-medium", BaseID: "gemini-4-carbon", DisplayName: "Gemini 4 Carbon (Medium)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high"}, QuotaGroup: "gemini"},
		{ID: "gemini-4-carbon-low", BaseID: "gemini-4-carbon", DisplayName: "Gemini 4 Carbon (Low)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high"}, QuotaGroup: "gemini"},
		{ID: "gemini-4-hydrogen-high", BaseID: "gemini-4-hydrogen", DisplayName: "Gemini 4 Hydrogen (High)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high", "xhigh"}, QuotaGroup: "gemini"},
		{ID: "gemini-4-hydrogen-xhigh", BaseID: "gemini-4-hydrogen", DisplayName: "Gemini 4 Hydrogen (XHigh)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high", "xhigh"}, QuotaGroup: "gemini"},
		{ID: "gemini-4-hydrogen-medium", BaseID: "gemini-4-hydrogen", DisplayName: "Gemini 4 Hydrogen (Medium)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high", "xhigh"}, QuotaGroup: "gemini"},
		{ID: "gemini-4-hydrogen-low", BaseID: "gemini-4-hydrogen", DisplayName: "Gemini 4 Hydrogen (Low)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high", "xhigh"}, QuotaGroup: "gemini"},
		{ID: "gemini-pro-orchestrator-neon", BaseID: "gemini-pro-orchestrator-neon", DisplayName: "Orchestrator (Neon)", Backend: "agy", QuotaGroup: "gemini"},
		{ID: "gemini-pro-orchestrator", BaseID: "gemini-pro-orchestrator", DisplayName: "Orchestrator (Carbon)", Backend: "agy", QuotaGroup: "gemini"},
		{ID: "claude-opus-5-5-high", BaseID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5 (High)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high"}, QuotaGroup: "3p"},
		{ID: "claude-opus-5-5-medium", BaseID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5 (Medium)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high"}, QuotaGroup: "3p"},
		{ID: "claude-opus-5-5-low", BaseID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5 (Low)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high"}, QuotaGroup: "3p"},
		{ID: "claude-sonnet-5-5-high", BaseID: "claude-sonnet-5-5", DisplayName: "Claude Sonnet 5.5 (High)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high"}, QuotaGroup: "3p"},
		{ID: "claude-sonnet-5-5-medium", BaseID: "claude-sonnet-5-5", DisplayName: "Claude Sonnet 5.5 (Medium)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high"}, QuotaGroup: "3p"},
		{ID: "claude-sonnet-5-5-low", BaseID: "claude-sonnet-5-5", DisplayName: "Claude Sonnet 5.5 (Low)", Backend: "agy", AllowedEfforts: []string{"low", "medium", "high"}, QuotaGroup: "3p"},
	}
}
