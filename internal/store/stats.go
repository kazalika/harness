package store

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

var ErrStatsRange = errors.New("range must be 7d, 30d, 90d, 365d or all")

type Counts struct {
	Turns    int   `json:"turns"`
	Errors   int   `json:"errors"`
	Cancels  int   `json:"cancels"`
	Input    int64 `json:"input_tokens"`
	Fresh    int64 `json:"new_input_tokens"`
	Cached   int64 `json:"cached_tokens"`
	Read     int64 `json:"cached_read_tokens"`
	Write    int64 `json:"cached_write_tokens"`
	Thought  int64 `json:"thought_tokens"`
	Output   int64 `json:"output_tokens"`
	Total    int64 `json:"total_tokens"`
	Duration int64 `json:"duration_ms_sum"`
}

func (c *Counts) add(v Counts) {
	c.Turns += v.Turns
	c.Errors += v.Errors
	c.Cancels += v.Cancels
	c.Input += v.Input
	c.Fresh += v.Fresh
	c.Cached += v.Cached
	c.Read += v.Read
	c.Write += v.Write
	c.Thought += v.Thought
	c.Output += v.Output
	c.Total += v.Total
	c.Duration += v.Duration
}

type DayStats struct {
	Date  string `json:"date,omitempty"`
	Chats int    `json:"chats"`
	Runs  int    `json:"runs"`
	Counts
}

type GroupStats struct {
	Name    string `json:"name"`
	Backend string `json:"backend,omitempty"`
	Counts
	Efforts []string `json:"efforts_used,omitempty"`
	P50     int64    `json:"p50_duration_ms,omitempty"`
	P95     int64    `json:"p95_duration_ms,omitempty"`
	hist    histogram
}

type Stats struct {
	Range        string        `json:"range"`
	GeneratedAt  time.Time     `json:"generated_at"`
	Totals       DayStats      `json:"totals"`
	Daily        []DayStats    `json:"daily"`
	ByBackend    []GroupStats  `json:"by_backend"`
	ByModel      []GroupStats  `json:"by_model"`
	ByTeam       []GroupStats  `json:"by_team"`
	ByRole       []GroupStats  `json:"by_role"`
	QuotaHistory []QuotaSeries `json:"quota_history"`
}

// Exact milliseconds through 127 ms, then retain the top seven bits.
// Mergeable across any range, with <1.6% relative error and bounded size.
type histogram map[int64]int

func (h histogram) record(ms int64) {
	if ms <= 0 {
		return
	}
	step := int64(1)
	for ms/step >= 128 {
		step *= 2
	}
	h[ms/step*step]++
}

func (h histogram) percentiles() (int64, int64) {
	keys := make([]int64, 0, len(h))
	n := 0
	for ms, count := range h {
		keys = append(keys, ms)
		n += count
	}
	slices.Sort(keys)
	at := func(rank int) int64 {
		for _, ms := range keys {
			rank -= h[ms]
			if rank <= 0 {
				return ms
			}
		}
		return 0
	}
	a, b := at((n+1)/2), at(n/2+1)
	return a + (b-a)/2, at((95*n + 99) / 100)
}

type dimensions struct {
	Scope   string `json:"scope"`
	Backend string `json:"backend"`
	Model   string `json:"model"`
	Effort  string `json:"effort"`
	Team    string `json:"team_id"`
	Role    string `json:"role"`
}
type bucket struct {
	dimensions
	Counts
	Latency histogram `json:"latency_ms"`
}

type statDay struct {
	Sessions map[string][]int64 `json:"sessions"`
	Buckets  []*bucket          `json:"buckets"`
}
type month map[string]*statDay
type eventKey struct {
	session string
	seq     int64
}
type statsIndex struct {
	mu     sync.Mutex
	ready  bool
	months map[string]month
	seen   map[eventKey]bool
	quota  map[string][]QuotaSeries
}

func (x *statsIndex) invalidate() {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.ready = false
	x.months = nil
	x.seen = nil
}

func terminalTurn(typ string) bool {
	switch typ {
	case "assistant_message", "turn_completed", "turn_failed", "turn_cancelled", "turn_cancelled_or_failed":
		return true
	}
	return false
}

// A terminal journal event is the only billable fact. Intermediate usage_update
// events are cumulative. Never copy arbitrary event payloads into this index.
func (x *statsIndex) add(ev Event, d dimensions) bool {
	key := eventKey{ev.Scope + ":" + ev.TargetID, ev.Seq}
	if ev.Seq <= 0 || ev.Timestamp.IsZero() || x.seen[key] {
		return false
	}
	var p struct {
		Backend, Model, Effort string
		Persona                *string `json:"persona_id"`
		Usage                  AgentUsage
		Duration               int64 `json:"duration_ms"`
		Cancelled              bool
	}
	if len(ev.Payload) > 0 && json.Unmarshal(ev.Payload, &p) != nil {
		return false
	}
	if p.Model != "" {
		d.Model = p.Model
		d.Effort = p.Effort
	}
	if p.Backend != "" {
		d.Backend = p.Backend
	}
	d.Scope = ev.Scope
	if ev.Scope == "run" {
		d.Role = ev.AgentID
	} else if p.Persona != nil {
		d.Role = *p.Persona
	}
	c := usageCounts(p.Usage, 1, p.Duration)
	if ev.Type == "turn_cancelled" || p.Cancelled {
		c.Cancels = 1
	} else if ev.Type == "turn_failed" || ev.Type == "turn_cancelled_or_failed" {
		c.Errors = 1
	}
	x.accumulate(key, ev.Timestamp, d, c)
	return true
}

func usageCounts(u AgentUsage, turns int, duration int64) Counts {
	cache := u.CachedReadTokens + u.CachedWriteTokens
	// Older ACP events reported fresh input only.
	if u.InputTokens < cache || (cache > 0 && u.TotalTokens >= u.InputTokens+cache+u.OutputTokens) {
		u.InputTokens += cache
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.InputTokens + u.OutputTokens
	}
	return Counts{
		Turns: turns, Input: u.InputTokens, Fresh: u.InputTokens - cache, Cached: cache,
		Read: u.CachedReadTokens, Write: u.CachedWriteTokens, Thought: u.ThoughtTokens,
		Output: u.OutputTokens, Total: u.TotalTokens, Duration: duration,
	}
}

func (x *statsIndex) accumulate(key eventKey, ts time.Time, d dimensions, c Counts) {
	date := ts.UTC().Format(time.DateOnly)
	m := x.months[date[:7]]
	if m == nil {
		m = month{}
		x.months[date[:7]] = m
	}
	day := m[date]
	if day == nil {
		day = &statDay{Sessions: map[string][]int64{}}
		m[date] = day
	}
	day.Sessions[key.session] = append(day.Sessions[key.session], key.seq)
	x.seen[key] = true
	for _, b := range day.Buckets {
		if b.dimensions == d {
			b.Counts.add(c)
			b.Latency.record(c.Duration)
			return
		}
	}
	b := &bucket{d, c, histogram{}}
	b.Latency.record(c.Duration)
	day.Buckets = append(day.Buckets, b)
}

func (s *Store) checkStatsDir() error {
	info, err := os.Lstat(s.statsPath(""))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("stats path is not a directory")
	}
	return nil
}

func (s *Store) statsPath(name string) string { return filepath.Join(s.stateDir, "stats", name) }

func (s *Store) saveStats(name string, v any) error {
	if err := s.checkStatsDir(); err != nil {
		return err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeBytesAtomic(s.statsPath(name), data, 0600)
}

type turnSource struct {
	Backend, Model, Effort string
	Team                   string `json:"team_id"`
	Persona                string `json:"persona_id"`
	Agents                 map[string]AgentStateSnapshot
	Updated                time.Time `json:"updated_at"`
	Turns                  int       `json:"turn_count"`
	Usage                  AgentUsage
	Metrics                RunMetrics
}

func (src turnSource) dims(agent string) dimensions {
	if a, ok := src.Agents[agent]; ok {
		return dimensions{Backend: a.Backend, Model: a.Model, Effort: a.Effort, Team: src.Team}
	}
	return dimensions{Backend: src.Backend, Model: src.Model, Effort: src.Effort, Team: src.Team, Role: src.Persona}
}

func (s *Store) source(scope, id string) (turnSource, error) {
	var src turnSource
	raw, err := os.ReadFile(filepath.Join(s.stateDir, scope+"s", id, scope+".json"))
	if err == nil {
		err = json.Unmarshal(raw, &src)
	}
	return src, err
}

// Very old imports can have only cumulative metadata. Attribute that
// aggregate to its last update, never invent durations or individual turns.
// Sequence zero marks this provisional entry and is invalid in a journal.
func (x *statsIndex) addSnapshot(scope, id string, src turnSource) {
	u, turns := src.Usage, src.Turns
	if scope == "run" {
		m := src.Metrics
		turns = m.TotalTurns
		u = AgentUsage{InputTokens: m.InputTokens, CachedReadTokens: m.CachedReadTokens, CachedWriteTokens: m.CachedWriteTokens, ThoughtTokens: m.ThoughtTokens, OutputTokens: m.OutputTokens, TotalTokens: m.TotalTokens}
	}
	if src.Updated.IsZero() || turns == 0 && u.TotalTokens == 0 {
		return
	}
	d := src.dims("")
	d.Scope = scope
	x.accumulate(eventKey{scope + ":" + id, 0}, src.Updated, d, usageCounts(u, turns, 0))
}

func (s *Store) scanTurns(scope, id string) error {
	src, err := s.source(scope, id)
	if err != nil {
		return err
	}
	found := false
	scan := func(input io.Reader) error {
		r := bufio.NewReader(input)
		for {
			line, err := r.ReadBytes('\n')
			// Avoid decoding large tool and text streams. Preserve later valid lines
			// after a damaged record, without repairing the authoritative journal.
			if bytes.Contains(line, []byte(`"turn_`)) || bytes.Contains(line, []byte(`"assistant_message"`)) || bytes.Contains(line, []byte(`"model_switched"`)) || bytes.Contains(line, []byte(`"member_updated"`)) {
				var ev Event
				if json.Unmarshal(line, &ev) == nil {
					ev.Scope, ev.TargetID = scope, id
					switch {
					case terminalTurn(ev.Type):
						if s.stats.add(ev, src.dims(ev.AgentID)) {
							found = true
						}
					case ev.Type == "model_switched" && scope == "chat":
						var change turnSource
						if json.Unmarshal(ev.Payload, &change) == nil && change.Model != "" {
							src.Backend, src.Model, src.Effort = change.Backend, change.Model, change.Effort
						}
					case ev.Type == "member_updated" && scope == "run":
						var change AgentStateSnapshot
						if json.Unmarshal(ev.Payload, &change) == nil && change.Model != "" && src.Agents != nil {
							src.Agents[ev.AgentID] = change
						}
					}
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	if scope == "run" {
		j := s.runJournal(id)
		j.mu.Lock()
		defer j.mu.Unlock()
		cp, err := j.loadCheckpoint()
		if err != nil {
			return err
		}
		for _, m := range cp.ArchivedSegments {
			f, err := os.Open(j.archivePath(m.File))
			if err != nil {
				return err
			}
			z, err := gzip.NewReader(f)
			if err == nil {
				err = errors.Join(scan(z), z.Close())
			}
			if err = errors.Join(err, f.Close()); err != nil {
				return err
			}
		}
	}
	f, err := os.Open(filepath.Join(s.stateDir, scope+"s", id, "events.jsonl"))
	if err == nil {
		if err = errors.Join(scan(f), f.Close()); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if !found {
		s.stats.addSnapshot(scope, id, src)
	}
	return nil
}

// Reconcile once per process. A crash can leave a committed journal ahead
// of its projection, so even a well-formed old month is not authoritative.
// Only read files here: never acquire a Store record lock under stats.mu.
func (s *Store) ensureStats() error {
	x := &s.stats
	if x.ready {
		return nil
	}
	x.months = map[string]month{}
	x.seen = map[eventKey]bool{}
	defer func() {
		if !x.ready {
			x.months = nil
		}
	}()
	for _, scope := range []string{"chat", "run"} {
		entries, err := os.ReadDir(filepath.Join(s.stateDir, scope+"s"))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !entry.IsDir() || validateRecordID(entry.Name()) != nil {
				continue
			}
			if err := s.scanTurns(scope, entry.Name()); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	for key, m := range x.months {
		if err := s.saveStats("daily-"+key+".json", m); err != nil {
			return err
		}
	}
	if err := s.checkStatsDir(); err != nil {
		return err
	}
	files, err := os.ReadDir(s.statsPath(""))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, file := range files {
		name := file.Name()
		if _, err := time.Parse("daily-2006-01.json", name); err == nil && file.Type().IsRegular() && x.months[name[6:13]] == nil {
			if err := os.Remove(s.statsPath(name)); err != nil {
				return err
			}
		}
	}
	x.ready = true
	return nil
}

// Before the first query only load the active month. A turn must not pay
// for replaying every historical journal just to update its own bucket.
func (s *Store) activeMonth(key string) error {
	x := &s.stats
	if x.ready || x.months[key] != nil {
		return nil
	}
	if x.months == nil {
		x.months = map[string]month{}
		x.seen = map[eventKey]bool{}
	}
	if err := s.checkStatsDir(); err != nil {
		return err
	}
	raw, err := os.ReadFile(s.statsPath("daily-" + key + ".json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var m month
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	for _, day := range m {
		if day == nil || day.Sessions == nil {
			return errors.New("invalid stats day")
		}
		for _, b := range day.Buckets {
			if b == nil || b.Latency == nil {
				return errors.New("invalid stats bucket")
			}
		}
	}
	for _, day := range m {
		for session, seqs := range day.Sessions {
			for _, seq := range seqs {
				x.seen[eventKey{session, seq}] = true
			}
		}
	}
	x.months[key] = m
	return nil
}

func (s *Store) observeTurn(ev Event) {
	if !terminalTurn(ev.Type) {
		return
	}
	x := &s.stats
	x.mu.Lock()
	defer x.mu.Unlock()
	key := ev.Timestamp.UTC().Format("2006-01")
	if err := s.activeMonth(key); err != nil {
		log.Printf("stats month needs rebuild: %v", err)
		return
	}
	if x.seen[eventKey{ev.Scope + ":" + ev.TargetID, 0}] {
		// The journal now supersedes a provisional metadata-only aggregate.
		x.ready = false
		x.months = nil
		return
	}
	src, err := s.source(ev.Scope, ev.TargetID)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("stats metadata: %v", err)
		}
		return
	}
	if x.add(ev, src.dims(ev.AgentID)) {
		if err := s.saveStats("daily-"+key+".json", x.months[key]); err != nil {
			log.Printf("stats projection: %v", err)
			x.ready = false
			x.months = nil
		}
	}
}

type groups map[[2]string]*GroupStats

func (g groups) add(name, backend string, b *bucket) {
	if name == "" {
		return
	}
	k := [2]string{backend, name}
	row := g[k]
	if row == nil {
		row = &GroupStats{Name: name, Backend: backend, hist: histogram{}}
		g[k] = row
	}
	row.Counts.add(b.Counts)
	if backend != "" {
		for ms, n := range b.Latency {
			row.hist[ms] += n
		}
		if b.Effort != "" && !slices.Contains(row.Efforts, b.Effort) {
			row.Efforts = append(row.Efforts, b.Effort)
		}
	}
}

func (g groups) rows() []GroupStats {
	out := make([]GroupStats, 0, len(g))
	for _, row := range g {
		row.P50, row.P95 = row.hist.percentiles()
		row.hist = nil
		slices.Sort(row.Efforts)
		out = append(out, *row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		if out[i].Backend != out[j].Backend {
			return out[i].Backend < out[j].Backend
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func StatsDays(period string) (int, error) {
	switch period {
	case "7d":
		return 7, nil
	case "", "30d":
		return 30, nil
	case "90d":
		return 90, nil
	case "365d":
		return 365, nil
	case "all":
		return 0, nil
	default:
		return 0, ErrStatsRange
	}
}

func (s *Store) Stats(period string) (Stats, error) {
	return s.StatsForModels(period, nil)
}

// StatsForModels optionally resolves user-facing model names and efforts to
// provider IDs before merging per-model duration histograms.
func (s *Store) StatsForModels(period string, resolve func(backend, model, effort string) string) (Stats, error) {
	now := time.Now().UTC()
	if period == "" {
		period = "30d"
	}
	days, err := StatsDays(period)
	if err != nil {
		return Stats{}, err
	}
	end := now.Format(time.DateOnly)
	start := ""
	if days > 0 {
		start = now.AddDate(0, 0, 1-days).Format(time.DateOnly)
	}
	x := &s.stats
	x.mu.Lock()
	defer x.mu.Unlock()
	if err := s.ensureStats(); err != nil {
		return Stats{}, err
	}
	out := Stats{Range: period, GeneratedAt: now, Daily: []DayStats{}, QuotaHistory: []QuotaSeries{}}
	sessions := make(map[string]bool, min(16384, len(x.seen)))
	models, providers, teams, roles := groups{}, groups{}, groups{}, groups{}
	for _, m := range x.months {
		for date, d := range m {
			if date < start || date > end {
				continue
			}
			daily := DayStats{Date: date}
			for id := range d.Sessions {
				chat := strings.HasPrefix(id, "chat:")
				if chat {
					daily.Chats++
				} else {
					daily.Runs++
				}
				if !sessions[id] {
					sessions[id] = true
					if chat {
						out.Totals.Chats++
					} else {
						out.Totals.Runs++
					}
				}
			}
			for _, b := range d.Buckets {
				daily.Counts.add(b.Counts)
				model := b.Model
				if resolve != nil {
					model = resolve(b.Backend, b.Model, b.Effort)
				}
				models.add(model, b.Backend, b)
				providers.add(b.Backend, "", b)
				teams.add(b.Team, "", b)
				roles.add(b.Role, "", b)
			}
			out.Totals.Counts.add(daily.Counts)
			out.Daily = append(out.Daily, daily)
		}
	}
	sort.Slice(out.Daily, func(i, j int) bool { return out.Daily[i].Date < out.Daily[j].Date })
	out.ByBackend, out.ByModel, out.ByTeam, out.ByRole = providers.rows(), models.rows(), teams.rows(), roles.rows()
	if err := s.quotaHistory(&out, start, end); err != nil {
		return Stats{}, err
	}
	return out, nil
}

type QuotaPoint struct {
	TS        time.Time  `json:"ts"`
	Remaining float64    `json:"remaining_pct"`
	Reset     *time.Time `json:"reset_at,omitempty"`
}
type QuotaSeries struct {
	Backend string       `json:"backend"`
	Bucket  string       `json:"bucket_id"`
	Points  []QuotaPoint `json:"points"`
}

func (s *Store) loadQuota() error {
	if s.stats.quota != nil {
		return nil
	}
	months := map[string][]QuotaSeries{}
	if err := s.checkStatsDir(); err != nil {
		return err
	}
	files, err := os.ReadDir(s.statsPath(""))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, file := range files {
		name := file.Name()
		if _, err := time.Parse("quota-2006-01.json", name); err != nil || !file.Type().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(s.statsPath(name))
		if err != nil {
			return err
		}
		var series []QuotaSeries
		if err := json.Unmarshal(raw, &series); err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}
		months[name[6:13]] = series
	}
	s.stats.quota = months
	return nil
}

// RecordQuota coalesces repeated CLI polls, keeping material changes and resets.
func (s *Store) RecordQuota(backend string, ts time.Time, points map[string]QuotaPoint) error {
	if len(points) == 0 {
		return nil
	}
	if ts.IsZero() {
		ts = time.Now()
	}
	ts = ts.UTC()
	key := ts.Format("2006-01")
	x := &s.stats
	x.mu.Lock()
	defer x.mu.Unlock()
	if err := s.loadQuota(); err != nil {
		return err
	}
	series := x.quota[key]
	changed := false
	for id, p := range points {
		if id == "" || math.IsNaN(p.Remaining) || p.Remaining < 0 || p.Remaining > 100 {
			continue
		}
		p.TS = ts
		i := slices.IndexFunc(series, func(q QuotaSeries) bool { return q.Backend == backend && q.Bucket == id })
		if i < 0 {
			i = len(series)
			series = append(series, QuotaSeries{Backend: backend, Bucket: id})
		}
		list := series[i].Points
		if len(list) > 0 {
			last := list[len(list)-1]
			sameReset := last.Reset == nil && p.Reset == nil || last.Reset != nil && p.Reset != nil && last.Reset.Equal(*p.Reset)
			if ts.Before(last.TS) || (sameReset && ts.Sub(last.TS) < 5*time.Minute && math.Abs(last.Remaining-p.Remaining) < 1) {
				continue
			}
		}
		series[i].Points = append(list, p)
		changed = true
	}
	if changed {
		if err := s.saveStats("quota-"+key+".json", series); err != nil {
			x.quota = nil
			return err
		}
		x.quota[key] = series
	}
	return nil
}

// Keep full resolution on disk. For dense series report the daily low and
// closing reading, so a year of five-minute polls stays cheap to encode.
func (s *Store) quotaHistory(out *Stats, start, end string) error {
	if err := s.loadQuota(); err != nil {
		return err
	}
	var months []string
	for m := range s.stats.quota {
		if m+"-31" >= start && m <= end {
			months = append(months, m)
		}
	}
	slices.Sort(months)
	index := map[[2]string]int{}
	for _, m := range months {
		for _, series := range s.stats.quota[m] {
			k := [2]string{series.Backend, series.Bucket}
			points := series.Points
			if start != "" {
				from, _ := time.Parse(time.DateOnly, start)
				i := sort.Search(len(points), func(i int) bool { return !points[i].TS.Before(from) })
				points = points[i:]
			}
			if len(points) == 0 {
				continue
			}
			i, ok := index[k]
			if !ok {
				i = len(out.QuotaHistory)
				index[k] = i
				out.QuotaHistory = append(out.QuotaHistory, QuotaSeries{Backend: k[0], Bucket: k[1]})
			}
			row := &out.QuotaHistory[i]
			if len(points) < 64 {
				row.Points = append(row.Points, points...)
				continue
			}
			for len(points) > 0 {
				day := points[0].TS.Truncate(24 * time.Hour)
				n := sort.Search(len(points), func(i int) bool { return !points[i].TS.Before(day.Add(24 * time.Hour)) })
				low := points[0]
				for _, p := range points[1:n] {
					if p.Remaining < low.Remaining {
						low = p
					}
				}
				row.Points = append(row.Points, low)
				if last := points[n-1]; !last.TS.Equal(low.TS) {
					row.Points = append(row.Points, last)
				}
				points = points[n:]
			}
		}
	}
	return nil
}

func (s *Store) NotifyModelNotes() {
	s.publishGlobal(Event{Timestamp: time.Now().UTC(), Type: "model_notes_updated"})
}
