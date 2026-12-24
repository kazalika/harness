package engine

import (
	"context"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/store"
)

func addTurnUsage(usage *store.AgentUsage, res adapter.TurnResult) {
	usage.DurationMs += res.DurationMs
	if u := res.Usage; u != nil {
		usage.InputTokens += u.InputTokens
		usage.CachedReadTokens += u.CachedReadTokens
		usage.CachedWriteTokens += u.CachedWriteTokens
		usage.OutputTokens += u.OutputTokens
		usage.ThoughtTokens += u.ThoughtTokens
		usage.TotalTokens += u.TotalTokens
	}
}

func (e *Engine) RecordQuota(backend string, q *adapter.QuotaSnapshot) {
	points := map[string]store.QuotaPoint{}
	for _, group := range q.Groups {
		for _, b := range group.Buckets {
			points[b.ID] = store.QuotaPoint{Remaining: b.RemainingPct, Reset: b.ResetTime}
		}
	}
	if err := e.store.RecordQuota(backend, q.FetchedAt, points); err != nil {
		log.Printf("record quota: %v", err)
	}
}

type modelInsight struct {
	adapter.ModelInfo
	ModelID    string           `json:"model_id"`
	Remaining  *float64         `json:"remaining_pct"`
	Turns      int              `json:"turns"`
	LowSample  bool             `json:"low_sample"`
	P50        int64            `json:"p50_duration_ms"`
	P95        int64            `json:"p95_duration_ms"`
	Average    float64          `json:"avg_tokens_per_turn"`
	Cache      float64          `json:"cache_hit_pct"`
	ErrorRate  float64          `json:"error_rate_pct"`
	CancelRate float64          `json:"cancel_rate_pct"`
	Efforts    []string         `json:"efforts_used"`
	Note       config.ModelNote `json:"note"`
}

func (e *Engine) ModelInsights(ctx context.Context, period, backend, tag string) (map[string]any, error) {
	if _, err := store.StatsDays(period); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	type catalog struct {
		name   string
		models []adapter.ModelInfo
		quota  *adapter.QuotaSnapshot
	}
	adapters := e.ListAdapters()
	catalogs := make([]catalog, len(adapters))
	var wg sync.WaitGroup
	for i, ad := range adapters {
		name := strings.ToLower(ad.Name())
		if backend != "" && backend != name {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			models, err := ad.ListModels(ctx)
			if err != nil {
				return
			}
			q, err := ad.QueryQuota(ctx)
			if err == nil && q != nil {
				e.RecordQuota(name, q)
			} else {
				q = nil
			}
			catalogs[i] = catalog{name, models, q}
		}()
	}
	wg.Wait()
	known := map[[2]string]bool{}
	for _, c := range catalogs {
		for _, m := range c.models {
			known[[2]string{c.name, m.ID}] = true
		}
	}
	stats, err := e.store.StatsForModels(period, func(provider, model, effort string) string {
		id := model
		switch provider {
		case "agy":
			id = adapter.NormalizeAgyModel(model, effort)
		case "codex":
			id, _ = adapter.NormalizeCodexModelAndEffort(model, effort, nil)
		}
		if known[[2]string{provider, id}] {
			return id
		}
		return model
	})
	if err != nil {
		return nil, err
	}
	observed := map[[2]string]store.GroupStats{}
	for _, row := range stats.ByModel {
		observed[[2]string{row.Backend, row.Name}] = row
	}
	notes := map[[2]string]config.ModelNote{}
	for _, note := range e.ws.ModelNotes() {
		notes[[2]string{note.Backend, note.ModelID}] = note
	}
	rows := []modelInsight{}
	for _, c := range catalogs {
		name, q := c.name, c.quota
		for _, m := range c.models {
			m.Backend = name
			key := [2]string{name, m.ID}
			note := notes[key]
			if tag != "" && !slices.Contains(note.RoleTags, tag) {
				continue
			}
			g := observed[key]
			if m.QuotaGroup == "" && name == "codex" {
				m.QuotaGroup = "codex"
			}
			row := modelInsight{ModelInfo: m, ModelID: m.ID, Turns: g.Turns, LowSample: g.Turns < 10, P50: g.P50, P95: g.P95, Efforts: g.Efforts, Note: note}
			if g.Turns > 0 {
				row.Average = float64(g.Total) / float64(g.Turns)
				row.ErrorRate = 100 * float64(g.Errors) / float64(g.Turns)
				row.CancelRate = 100 * float64(g.Cancels) / float64(g.Turns)
			}
			if g.Input > 0 {
				row.Cache = 100 * float64(g.Read) / float64(g.Input)
			}
			if q != nil {
				if pct, ok := q.MinRemainingPctForPrefix(m.QuotaGroup + "-"); ok {
					row.Remaining = &pct
				} else if len(q.Groups) == 1 && len(q.Groups[0].Buckets) > 0 {
					pct := q.MinRemainingPct()
					row.Remaining = &pct
				}
			}
			rows = append(rows, row)
		}
	}
	return map[string]any{"range": stats.Range, "models": rows}, nil
}
