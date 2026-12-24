package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/engine"
	"harness/internal/store"
)

// --- JSON Helpers ---

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8*1024*1024))
	if err != nil {
		return fmt.Errorf("read request body: %w", err)
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("request body is required")
	}
	if err := json.Unmarshal([]byte(trimmed), dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func mapStoreError(err error) int {
	switch {
	case errors.Is(err, engine.ErrDraining):
		return http.StatusServiceUnavailable
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrInvalidID), errors.Is(err, store.ErrInvalidArtifact):
		return http.StatusBadRequest
	case errors.Is(err, store.ErrRevisionConflict), errors.Is(err, engine.ErrMembershipConflict):
		return http.StatusConflict
	default:
		return http.StatusBadRequest
	}
}

// --- System & Catalog Handlers ---

// SystemStatusResponse is returned by GET /api/system/status.
type SystemStatusResponse struct {
	UpgradeStatus
	HomeDir           string                                    `json:"home_dir"`
	ActiveProfileSet  string                                    `json:"active_profile_set"`
	DefaultAutonomy   string                                    `json:"default_autonomy"`
	ProfileSets       map[string]map[string]config.ModelProfile `json:"profile_sets"`
	DefaultScratchDir string                                    `json:"default_scratch_dir"`
	Doctor            engine.SystemDoctorReport                 `json:"doctor"`
	Models            []adapter.ModelInfo                       `json:"models"`
	ModelsByBackend   map[string][]adapter.ModelInfo            `json:"models_by_backend"`
	QuotaErrors       map[string]string                         `json:"quota_errors,omitempty"`
	Quota             *adapter.QuotaSnapshot                    `json:"quota,omitempty"`
	Quotas            map[string]*adapter.QuotaSnapshot         `json:"quotas,omitempty"`
}

func (s *Server) handleSystemStatus(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("brief") == "1" {
		writeJSON(w, 200, s.upgradeStatus(r.Context()))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	ws := s.eng.Workspace()
	activePS := ws.EffectiveProfileSet("")
	profileSets := copyProfileSets(ws)

	refresh := r.URL.Query().Get("refresh") == "1" || strings.EqualFold(r.URL.Query().Get("refresh"), "true")
	if r.URL.Query().Get("quotas") == "1" {
		cache := s.getQuotaSnapshots(r.Context(), activePS, profileSets, refresh)
		writeJSON(w, http.StatusOK, cache)
		return
	}

	// Quotas have an independent deadline and do not depend on diagnostics.
	quotaResult := make(chan quotaCacheState, 1)
	go func() {
		quotaResult <- s.getQuotaSnapshots(r.Context(), activePS, profileSets, refresh)
	}()

	doc, _ := s.eng.Doctor(ctx)
	if doc.Backends == nil {
		doc.Backends = []adapter.BackendHealth{}
	}

	models := []adapter.ModelInfo{}
	modelsByBackend := make(map[string][]adapter.ModelInfo)
	for _, ad := range s.eng.ListAdapters() {
		name := strings.ToLower(ad.Name())
		mCtx, mCancel := context.WithTimeout(ctx, 4*time.Second)
		list, err := ad.ListModels(mCtx)
		mCancel()
		if err != nil || list == nil {
			list = []adapter.ModelInfo{}
		}
		modelsByBackend[name] = list
		models = append(models, list...)
	}

	cache := <-quotaResult
	writeJSON(w, http.StatusOK, SystemStatusResponse{
		UpgradeStatus:     s.upgradeStatus(r.Context()),
		HomeDir:           ws.HomeDir,
		ActiveProfileSet:  activePS,
		DefaultAutonomy:   string(ws.EffectiveDefaultAutonomy()),
		ProfileSets:       profileSets,
		DefaultScratchDir: ws.EffectiveScratchDir(),
		Doctor:            doc,
		Models:            models,
		ModelsByBackend:   modelsByBackend,
		Quota:             cache.Quota,
		QuotaErrors:       cache.QuotaErrors,
		Quotas:            cache.Quotas,
	})
}

func (s *Server) getQuotaSnapshots(
	ctx context.Context,
	activePS string,
	profileSets map[string]map[string]config.ModelProfile,
	forceRefresh bool,
) quotaCacheState {
	started := time.Now()
	s.quotaMu.Lock()
	defer s.quotaMu.Unlock()

	// Share an overlapping refresh. Previously returned maps may still be encoding.
	if s.quotaCache.fetchedAt.After(started) || (!forceRefresh && time.Since(s.quotaCache.fetchedAt) < s.quotaCacheTTL) {
		return s.quotaCache
	}

	quotas := make(map[string]*adapter.QuotaSnapshot)
	maps.Copy(quotas, s.quotaCache.Quotas)
	failures := make(map[string]string)
	qCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var qMu sync.Mutex
	var qWG sync.WaitGroup
	for _, ad := range s.eng.ListAdapters() {
		qWG.Add(1)
		go func() {
			defer qWG.Done()
			name := strings.ToLower(ad.Name())
			snap, err := ad.QueryQuota(qCtx)
			if err == nil && snap != nil {
				s.eng.RecordQuota(name, snap)
			}
			qMu.Lock()
			defer qMu.Unlock()
			if err == nil && snap != nil {
				for _, group := range snap.Groups {
					if len(group.Buckets) > 0 {
						quotas[name] = snap
						return
					}
				}
			}
			// CLI errors can contain raw stderr. Expose only the failure category.
			switch {
			case errors.Is(err, adapter.ErrBackendUnavailable) && quotas[name] == nil:
				return // Optional CLI never configured on this machine.
			case errors.Is(err, context.DeadlineExceeded) || qCtx.Err() == context.DeadlineExceeded:
				failures[name] = "quota request timed out"
			case err != nil:
				failures[name] = "quota request failed"
			default:
				failures[name] = "no quota data"
			}
		}()
	}
	qWG.Wait()

	var primary *adapter.QuotaSnapshot
	if tiers, ok := profileSets[activePS]; ok {
		for _, tierName := range []string{"frontier", "coder", "reasoning", "fast"} {
			if prof, exists := tiers[tierName]; exists {
				if q, has := quotas[strings.ToLower(prof.Backend)]; has && q != nil {
					primary = q
					break
				}
			}
		}
	}
	if primary == nil {
		if q, ok := quotas["agy"]; ok && q != nil {
			primary = q
		}
	}
	if primary == nil {
		names := make([]string, 0, len(quotas))
		for k := range quotas {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			if quotas[k] != nil {
				primary = quotas[k]
				break
			}
		}
	}

	if ctx.Err() != nil {
		return s.quotaCache
	}
	s.quotaCache = quotaCacheState{
		QuotaErrors: failures,
		fetchedAt:   time.Now(),
		Quotas:      quotas,
		Quota:       primary,
	}
	return s.quotaCache
}

func copyProfileSets(ws *config.Workspace) map[string]map[string]config.ModelProfile {
	return ws.CopyProfileSets()
}

func (s *Server) handleSetProfileSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProfileSet string `json:"profile_set"`
		Scope      string `json:"scope"` // "local" (default) | "harness"
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ps := strings.TrimSpace(req.ProfileSet)
	if ps == "" {
		writeJSONError(w, http.StatusBadRequest, "profile_set is required")
		return
	}

	ws := s.eng.Workspace()
	profileSets := copyProfileSets(ws)
	if _, exists := profileSets[ps]; !exists {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unknown profile_set %q", ps))
		return
	}

	if strings.EqualFold(strings.TrimSpace(req.Scope), "harness") {
		hCfg := ws.HarnessSnapshot()
		hCfg.DefaultProfileSet = ps
		if err := ws.SaveHarnessConfig(hCfg); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		lCfg := ws.LocalSnapshot()
		if lCfg.DefaultProfileSet != "" {
			lCfg.DefaultProfileSet = ps
			if err := ws.SaveLocalConfig(lCfg); err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
	} else {
		lCfg := ws.LocalSnapshot()
		lCfg.DefaultProfileSet = ps
		if err := ws.SaveLocalConfig(lCfg); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	if err := ws.Reload(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"active_profile_set": ws.EffectiveProfileSet(""),
		"profile_sets":       copyProfileSets(ws),
	})
}

func (s *Server) handleSetSystemAutonomy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DefaultAutonomy string `json:"default_autonomy"`
		Autonomy        string `json:"autonomy"`
		Scope           string `json:"scope"` // "local" (default) | "harness"
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	raw := strings.TrimSpace(req.DefaultAutonomy)
	if raw == "" {
		raw = strings.TrimSpace(req.Autonomy)
	}
	if raw == "" || !config.IsValidAutonomyMode(raw) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid default_autonomy %q (expected full-access, full-auto, workspace-auto, or supervised)", raw))
		return
	}
	norm := config.NormalizeAutonomyMode(raw)

	ws := s.eng.Workspace()
	if strings.EqualFold(strings.TrimSpace(req.Scope), "harness") {
		hCfg := ws.HarnessSnapshot()
		hCfg.DefaultAutonomy = norm
		if err := ws.SaveHarnessConfig(hCfg); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		lCfg := ws.LocalSnapshot()
		if lCfg.DefaultAutonomy != "" {
			lCfg.DefaultAutonomy = norm
			if err := ws.SaveLocalConfig(lCfg); err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
	} else {
		lCfg := ws.LocalSnapshot()
		lCfg.DefaultAutonomy = norm
		if err := ws.SaveLocalConfig(lCfg); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	if err := ws.Reload(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"default_autonomy": string(ws.EffectiveDefaultAutonomy()),
	})
}

// PersonaCatalogItem includes raw disk Markdown+Frontmatter alongside parsed Persona fields for the UI editor.
type PersonaCatalogItem struct {
	config.Persona
	RawContent string `json:"raw_content"`
}

// SkillCatalogItem includes raw SKILL.md Markdown+Frontmatter alongside parsed Skill fields.
type SkillCatalogItem struct {
	config.Skill
	RawContent string `json:"raw_content"`
}

// TeamCatalogItem includes raw YAML and computed Adjacency map alongside parsed Team fields.
type TeamCatalogItem struct {
	config.Team
	Adjacency  map[string][]string `json:"adjacency"`
	RawContent string              `json:"raw_content"`
}

func (s *Server) handleGetCatalog(w http.ResponseWriter, _ *http.Request) {
	ws := s.eng.Workspace()
	personas := ws.ListPersonas()
	skills := ws.ListSkills()
	teams := ws.ListTeams()

	personaItems := make([]PersonaCatalogItem, 0, len(personas))
	for _, p := range personas {
		raw, _ := os.ReadFile(p.FilePath)
		personaItems = append(personaItems, PersonaCatalogItem{
			Persona:    *p,
			RawContent: string(raw),
		})
	}

	skillItems := make([]SkillCatalogItem, 0, len(skills))
	for _, sk := range skills {
		raw, _ := os.ReadFile(sk.FilePath)
		skillItems = append(skillItems, SkillCatalogItem{
			Skill:      *sk,
			RawContent: string(raw),
		})
	}

	teamItems := make([]TeamCatalogItem, 0, len(teams))
	for _, tm := range teams {
		raw, _ := os.ReadFile(tm.FilePath)
		adj, _ := tm.Adjacency()
		if adj == nil {
			adj = map[string][]string{}
		}
		teamItems = append(teamItems, TeamCatalogItem{
			Team:       *tm,
			Adjacency:  adj,
			RawContent: string(raw),
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"active_profile_set": ws.EffectiveProfileSet(""),
		"default_autonomy":   string(ws.EffectiveDefaultAutonomy()),
		"profile_sets":       copyProfileSets(ws),
		"personas":           personaItems,
		"skills":             skillItems,
		"teams":              teamItems,
	})
}

func (s *Server) handleUpsertCatalog(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind    string `json:"kind"`
		ID      string `json:"id"`
		Content string `json:"content"`
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	ws := s.eng.Workspace()
	savedPath, err := ws.UpsertEntity(req.Kind, strings.TrimSpace(req.ID), req.Content)
	if err != nil {
		var verr *config.ValidationError
		if errors.As(err, &verr) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":  err.Error(),
				"issues": verr.Issues,
			})
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := ws.Reload(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	issues := ws.ValidateReport()
	if issues == nil {
		issues = []config.ValidationIssue{}
	}
	canonicalKind, _ := config.NormalizeEntityKind(req.Kind)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "saved",
		"kind":   canonicalKind,
		"id":     strings.TrimSpace(req.ID),
		"path":   savedPath,
		"issues": issues,
	})
}

func (s *Server) handleValidateCatalog(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind    string `json:"kind"`
		ID      string `json:"id"`
		Preview bool   `json:"preview"`
		Content string `json:"content"`
	}
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// The editor only needs parsed topology while typing. Avoid cloning
	// the workspace or writing a draft until explicit validation.
	if req.Preview && req.Kind == "team" {
		team, err := config.ParseTeam(req.ID, req.Content, "")
		if err == nil {
			if adj, err := team.Adjacency(); err == nil {
				writeJSON(w, http.StatusOK, TeamCatalogItem{Team: *team, Adjacency: adj})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"valid": false})
		return
	}
	ws := s.eng.Workspace()

	// If no draft entity was submitted, validate the current $HARNESS_HOME workspace.
	if strings.TrimSpace(req.Kind) == "" && strings.TrimSpace(req.Content) == "" {
		issues := ws.ValidateReport()
		if issues == nil {
			issues = []config.ValidationIssue{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"valid":  len(issues) == 0,
			"issues": issues,
		})
		return
	}

	// Validate draft entity in an isolated temporary clone of config files without modifying disk.
	issues, err := validateDraftInTempWorkspace(ws.HomeDir, req.Kind, strings.TrimSpace(req.ID), req.Content)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"valid": false,
			"issues": []config.ValidationIssue{
				{
					EntityKind: req.Kind,
					EntityID:   strings.TrimSpace(req.ID),
					Message:    err.Error(),
				},
			},
		})
		return
	}
	if issues == nil {
		issues = []config.ValidationIssue{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"valid":  len(issues) == 0,
		"issues": issues,
	})
}

func validateDraftInTempWorkspace(srcHome, kind, id, content string) ([]config.ValidationIssue, error) {
	tmpHome, err := os.MkdirTemp("", "harness-validate-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpHome)

	for _, rel := range []string{"harness.yaml", "local.yaml", "personas", "skills", "teams"} {
		src := filepath.Join(srcHome, rel)
		info, sErr := os.Stat(src)
		if sErr != nil {
			continue
		}
		dst := filepath.Join(tmpHome, rel)
		if !info.IsDir() {
			data, rErr := os.ReadFile(src)
			if rErr == nil {
				_ = os.WriteFile(dst, data, 0o644)
			}
			continue
		}
		_ = filepath.WalkDir(src, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return nil
			}
			subRel, rErr := filepath.Rel(src, p)
			if rErr != nil {
				return nil
			}
			target := filepath.Join(dst, subRel)
			if d.IsDir() {
				return os.MkdirAll(target, 0o755)
			}
			data, rErr := os.ReadFile(p)
			if rErr == nil {
				_ = os.MkdirAll(filepath.Dir(target), 0o755)
				_ = os.WriteFile(target, data, 0o644)
			}
			return nil
		})
	}

	tmpWS, err := config.Load(tmpHome)
	if err != nil {
		return nil, err
	}
	if _, err := tmpWS.UpsertEntity(kind, id, content); err != nil {
		var verr *config.ValidationError
		if errors.As(err, &verr) {
			return verr.Issues, nil
		}
		return nil, err
	}
	return tmpWS.ValidateReport(), nil
}

// --- Single Chat Handlers ---

// ChatDetailResponse embeds store.ChatRecord and appends live active status + event history.
type ChatDetailResponse struct {
	store.ChatRecord
	ActiveMessageID string                    `json:"active_message_id"`
	QueuedMessages  []store.QueuedChatMessage `json:"queued_messages"`
	Active          bool                      `json:"active"`
	Events          []store.Event             `json:"events"`
	LastSeq         int64                     `json:"last_seq"`
}

func (s *Server) handleListChats(w http.ResponseWriter, _ *http.Request) {
	chats, err := s.eng.Store().ListChats()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if chats == nil {
		chats = []store.ChatRecord{}
	}
	for i := range chats {
		chats[i].QueuedMessages = nil
		chats[i].RecentMessageIDs = nil
	}
	writeJSON(w, http.StatusOK, chats)
}

func (s *Server) handleCreateChat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title string `json:"title"`

		ContextPaths []string `json:"context_paths,omitempty"`
		Cwd          string   `json:"cwd"`
		ProfileSet   string   `json:"profile_set"`
		Tier         string   `json:"tier"`
		Backend      string   `json:"backend"`
		Model        string   `json:"model"`
		Effort       string   `json:"effort"`
		PersonaID    string   `json:"persona_id"`
		Skills       []string `json:"skills"`
		Autonomy     string   `json:"autonomy"`
	}
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	chat, err := s.eng.CreateChat(r.Context(), engine.CreateChatParams{
		Title:        req.Title,
		ContextPaths: req.ContextPaths,
		Cwd:          req.Cwd,
		ProfileSet:   req.ProfileSet,
		Tier:         req.Tier,
		Backend:      req.Backend,
		Model:        req.Model,
		Effort:       req.Effort,
		PersonaID:    req.PersonaID,
		Skills:       req.Skills,
		Autonomy:     req.Autonomy,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, chat)
}

func (s *Server) handleGetChat(w http.ResponseWriter, r *http.Request) {
	chatID := r.PathValue("id")
	chat, events, activeID, err := s.eng.ChatSnapshot(chatID)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	chat.RecentMessageIDs = nil
	events, lastSeq := compactEvents(events)
	writeJSON(w, http.StatusOK, ChatDetailResponse{
		ChatRecord:      *chat,
		Active:          activeID != "",
		ActiveMessageID: activeID,
		QueuedMessages:  append([]store.QueuedChatMessage{}, chat.QueuedMessages...),
		Events:          events,
		LastSeq:         lastSeq,
	})
}

func (s *Server) handleDeleteChat(w http.ResponseWriter, r *http.Request) {
	chatID := r.PathValue("id")
	if _, err := s.eng.Store().GetChat(chatID); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	if err := s.eng.DeleteChat(chatID); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted", "id": chatID})
}

func (s *Server) handleSwitchChatModel(w http.ResponseWriter, r *http.Request) {
	chatID := r.PathValue("id")
	var req struct {
		ProfileSet string    `json:"profile_set"`
		Tier       string    `json:"tier"`
		Backend    string    `json:"backend"`
		Model      string    `json:"model"`
		Effort     string    `json:"effort"`
		PersonaID  *string   `json:"persona_id"`
		Skills     *[]string `json:"skills"`
		Autonomy   string    `json:"autonomy"`
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := s.eng.SwitchChatModel(r.Context(), chatID, engine.SwitchChatModelParams{
		ProfileSet: req.ProfileSet,
		Tier:       req.Tier,
		Backend:    req.Backend,
		Model:      req.Model,
		Effort:     req.Effort,
		PersonaID:  req.PersonaID,
		Skills:     req.Skills,
		Autonomy:   req.Autonomy,
	})
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleCancelChatTurn(w http.ResponseWriter, r *http.Request) {
	chatID := r.PathValue("id")
	if _, err := s.eng.Store().GetChat(chatID); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	if err := s.eng.CancelChatMessage(chatID, r.URL.Query().Get("message_id")); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled", "chat_id": chatID})
}

func (s *Server) handleResolveChatPermission(w http.ResponseWriter, r *http.Request) {
	chatID := r.PathValue("id")
	reqID := r.PathValue("reqID")
	var req struct {
		Allow bool `json:"allow"`
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.eng.ResolveChatPermission(r.Context(), chatID, reqID, req.Allow); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "resolved",
		"request_id": reqID,
		"allow":      req.Allow,
	})
}

func (s *Server) handlePromoteChat(w http.ResponseWriter, r *http.Request) {
	chatID := r.PathValue("id")
	var req struct {
		TeamID string `json:"team_id"`
		Goal   string `json:"goal"`

		ContextPaths    []string                           `json:"context_paths,omitempty"`
		Cwd             string                             `json:"cwd"`
		ProfileSet      string                             `json:"profile_set"`
		Unattended      *bool                              `json:"unattended"`
		Autonomy        string                             `json:"autonomy"`
		MemberOverrides map[string]store.RunMemberOverride `json:"member_overrides"`
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.TeamID) == "" {
		writeJSONError(w, http.StatusBadRequest, "team_id is required")
		return
	}
	runRec, err := s.eng.PromoteChatToTeam(s.bgCtx, engine.PromoteChatParams{
		ChatID:          chatID,
		TeamID:          req.TeamID,
		Goal:            req.Goal,
		ContextPaths:    req.ContextPaths,
		Cwd:             req.Cwd,
		ProfileSet:      req.ProfileSet,
		Unattended:      req.Unattended,
		Autonomy:        req.Autonomy,
		MemberOverrides: req.MemberOverrides,
	})
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, runRec)
}

// --- Team Runs Handlers ---

// appendDeltaText recognizes the common single-field JSON object. Delegate
// escapes, invalid UTF-8, whitespace, duplicate keys and extensions to the
// original decoder so they have exactly the same merge semantics.
func appendDeltaText(dst *strings.Builder, raw []byte) bool {
	const prefix, suffix = `{"text":"`, `"}`
	if len(raw) >= len(prefix)+len(suffix) && string(raw[:len(prefix)]) == prefix && string(raw[len(raw)-len(suffix):]) == suffix {
		chunk := raw[len(prefix) : len(raw)-len(suffix)]
		if plainJSONString(chunk) {
			dst.Write(chunk)
			return true
		}
	}
	var payload map[string]*string
	if json.Unmarshal(raw, &payload) != nil || len(payload) != 1 || payload["text"] == nil {
		return false
	}
	dst.WriteString(*payload["text"])
	return true
}

func plainJSONString(chunk []byte) bool {
	for _, c := range chunk {
		if c < 0x20 || c == '"' || c == '\\' {
			return false
		}
	}
	return utf8.Valid(chunk)
}

// compactEvents only joins adjacent plain text chunks. Preserve unfamiliar
// payloads, agent switches and turn boundaries exactly as recorded.
func compactEvents(events []store.Event) ([]store.Event, int64) {
	out := make([]store.Event, 0)
	var lastSeq int64
	var text strings.Builder
	var pending store.Event
	flush := func() {
		if pending.Type == "" {
			return
		}
		// Keep encoding/json escaping even for plain input such as < and &.
		pending.Payload, _ = json.Marshal(struct {
			Text string `json:"text"`
		}{text.String()})
		out = append(out, pending)
		pending = store.Event{}
		text.Reset()
	}
	for _, ev := range events {
		lastSeq = max(lastSeq, ev.Seq)
		if ev.Type != pending.Type || ev.AgentID != pending.AgentID {
			flush()
		}
		if ev.Type == "thought_delta" || ev.Type == "text_delta" {
			if appendDeltaText(&text, ev.Payload) {
				pending = ev
				continue
			}
			flush()
		}
		out = append(out, ev)
	}
	flush()
	return out, lastSeq
}

// RunDetailResponse includes the board and a cursor for resuming the live stream.
type RunDetailResponse struct {
	store.RunRecord
	store.JournalPage
	Artifacts []store.ArtifactMeta `json:"artifacts"`
}

func (s *Server) handleListRuns(w http.ResponseWriter, _ *http.Request) {
	runs, err := s.eng.Store().ListRuns()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if runs == nil {
		runs = []store.RunRecord{}
	}
	writeJSON(w, http.StatusOK, runs)
}

func (s *Server) handleStartRun(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TeamID string `json:"team_id"`
		Goal   string `json:"goal"`

		ContextPaths    []string                           `json:"context_paths,omitempty"`
		Cwd             string                             `json:"cwd"`
		ProfileSet      string                             `json:"profile_set"`
		Unattended      *bool                              `json:"unattended"`
		Autonomy        string                             `json:"autonomy"`
		MemberOverrides map[string]store.RunMemberOverride `json:"member_overrides"`
		MaxWallTime     string                             `json:"max_wall_time"`
		MaxTotalTurns   int                                `json:"max_total_turns"`
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	runRec, err := s.eng.StartRun(s.bgCtx, engine.StartRunParams{
		TeamID:          req.TeamID,
		Goal:            req.Goal,
		ContextPaths:    req.ContextPaths,
		Cwd:             req.Cwd,
		ProfileSet:      req.ProfileSet,
		Unattended:      req.Unattended,
		Autonomy:        req.Autonomy,
		MemberOverrides: req.MemberOverrides,
		MaxWallTime:     req.MaxWallTime,
		MaxTotalTurns:   req.MaxTotalTurns,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, runRec)
}

type EventsPageResponse struct {
	Events    []store.Event `json:"events"`
	OldestSeq int64         `json:"oldest_seq"`
	NewestSeq int64         `json:"newest_seq"`
	LastSeq   int64         `json:"last_seq"`
	HasMore   bool          `json:"has_more"`
}

func historyParam(r *http.Request, name string, fallback int64) (int64, error) {
	q := r.URL.Query()
	if !q.Has(name) {
		return fallback, nil
	}
	n, err := strconv.ParseInt(q.Get(name), 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid %s", name)
	}
	return n, nil
}

func (s *Server) handleRunEventsPage(w http.ResponseWriter, r *http.Request) {
	before, err := historyParam(r, "before_seq", 0)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, err := historyParam(r, "limit", 300)
	if err != nil || limit == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid limit")
		return
	}
	_, p, err := s.eng.Store().RunPageSnapshot(r.PathValue("id"), before, int(min(limit, 2000)))
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	events, _ := compactEvents(p.Events)
	writeJSON(w, http.StatusOK, EventsPageResponse{Events: events, OldestSeq: p.OldestSeq, NewestSeq: p.NewestSeq, LastSeq: p.LastSeq, HasMore: p.HasMore})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	limit, err := historyParam(r, "tail_limit", 500)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if r.URL.Query().Get("events") == "0" {
		limit = -1
	}
	rec, page, err := s.eng.Store().RunPageSnapshot(runID, 0, int(min(limit, 5000)))
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	artifacts, err := s.eng.Store().ListArtifacts(runID)
	if err != nil || artifacts == nil {
		artifacts = []store.ArtifactMeta{}
	}
	page.Events, _ = compactEvents(page.Events)
	writeJSON(w, http.StatusOK, RunDetailResponse{JournalPage: page, RunRecord: *rec, Artifacts: artifacts})
}

func (s *Server) handleDeleteRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	if _, err := s.eng.Store().GetRun(runID); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	_ = s.eng.StopRun(r.Context(), runID)
	if err := s.eng.Store().DeleteRun(runID); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted", "id": runID})
}

func (s *Server) handleSendRunMessage(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	var req struct {
		TargetAgentID string `json:"target_agent_id"`
		To            string `json:"to"`
		AgentID       string `json:"agent_id"`
		Text          string `json:"text"`
		Message       string `json:"message"`
		Interrupt     bool   `json:"interrupt"`
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	target := strings.TrimSpace(req.TargetAgentID)
	if target == "" {
		target = strings.TrimSpace(req.To)
	}
	if target == "" {
		target = strings.TrimSpace(req.AgentID)
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		text = strings.TrimSpace(req.Message)
	}
	if err := s.eng.SendUserMessage(s.bgCtx, runID, target, text, req.Interrupt); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	rec, _ := s.eng.Store().GetRun(runID)
	resolvedTarget := target
	if resolvedTarget == "" && rec != nil {
		resolvedTarget = rec.EntryAgentID
	}
	runStatus := ""
	if rec != nil {
		runStatus = string(rec.Status)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "queued",
		"run_id":          runID,
		"target_agent_id": resolvedTarget,
		"run_status":      runStatus,
	})
}

func (s *Server) handlePauseRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	rec, err := s.eng.PauseRun(r.Context(), runID)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleResumeRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	var req struct {
		ProfileSet string `json:"profile_set"`
	}
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rec, err := s.eng.ResumeRun(s.bgCtx, runID, req.ProfileSet)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleWrapUpRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	if err := s.eng.WrapUpNow(r.Context(), runID); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	rec, err := s.eng.Store().GetRun(runID)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleStopRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	if err := s.eng.StopRun(r.Context(), runID); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	rec, err := s.eng.Store().GetRun(runID)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleSetRunAutonomy(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	var req struct {
		Autonomy string `json:"autonomy"`
		AgentID  string `json:"agent_id"`
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rec, err := s.eng.SetRunAutonomy(r.Context(), runID, req.AgentID, req.Autonomy)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleAddRunMember(w http.ResponseWriter, r *http.Request) {
	var req engine.AddRunMemberParams
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rec, err := s.eng.AddRunMember(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, rec)
}

func (s *Server) handleRemoveRunMember(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Reason == "" {
		req.Reason = r.URL.Query().Get("reason")
	}
	rec, err := s.eng.RemoveRunMember(r.Context(), r.PathValue("id"), r.PathValue("agentID"), req.Reason)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleUpdateRunMember(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	agentID := r.PathValue("agentID")
	var patch store.RunMemberOverride
	if err := decodeJSONBody(w, r, &patch, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rec, err := s.eng.UpdateRunMember(r.Context(), runID, agentID, patch)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleResolveRunPermission(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	reqID := r.PathValue("reqID")
	var req struct {
		AgentID string `json:"agent_id"`
		Allow   bool   `json:"allow"`
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	agentID := strings.TrimSpace(req.AgentID)
	if agentID == "" {
		// An open request may predate the visible window by many segments.
		if page, err := s.eng.Store().ReadRunEventsPage(runID, 0, -1); err == nil {
			for i := len(page.PendingPermissions) - 1; i >= 0; i-- {
				p := page.PendingPermissions[i]
				if p.RequestID == reqID {
					agentID = p.AgentID
					break
				}
			}
		}
	}
	if agentID == "" {
		writeJSONError(w, http.StatusBadRequest, "agent_id could not be determined for permission request")
		return
	}

	if err := s.eng.ResolveRunPermission(r.Context(), runID, agentID, reqID, req.Allow); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "resolved",
		"run_id":     runID,
		"agent_id":   agentID,
		"request_id": reqID,
		"allow":      req.Allow,
	})
}

func (s *Server) handleListRunArtifacts(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	if _, err := s.eng.Store().GetRun(runID); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	artifacts, err := s.eng.Store().ListArtifacts(runID)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	if artifacts == nil {
		artifacts = []store.ArtifactMeta{}
	}
	writeJSON(w, http.StatusOK, artifacts)
}

func (s *Server) handleGetRunArtifact(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	name := r.PathValue("name")
	if _, err := s.eng.Store().GetRun(runID); err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}
	art, err := s.eng.Store().ReadArtifact(runID, name)
	if err != nil {
		writeJSONError(w, mapStoreError(err), err.Error())
		return
	}

	if r.URL.Query().Get("download") == "1" || strings.EqualFold(r.URL.Query().Get("download"), "true") {
		safeName := strings.NewReplacer(`"`, "", "\r", "", "\n", "").Replace(art.Name)
		contentType := "text/plain; charset=utf-8"
		if strings.HasSuffix(strings.ToLower(safeName), ".md") {
			contentType = "text/markdown; charset=utf-8"
		} else if strings.HasSuffix(strings.ToLower(safeName), ".json") {
			contentType = "application/json; charset=utf-8"
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, safeName))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, art.Content)
		return
	}

	writeJSON(w, http.StatusOK, art)
}

func (s *Server) handleChatContext(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ContextPaths []string `json:"context_paths"`
	}
	if err := decodeJSONBody(w, r, &req, true); err != nil || req.ContextPaths == nil {
		writeJSONError(w, 400, "expected context_paths array")
		return
	}
	chat, err := s.eng.UpdateChatContext(r.PathValue("id"), req.ContextPaths)
	if err != nil {
		writeJSONError(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, chat)
}
