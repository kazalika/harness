package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var safeRecordIDRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Store manages all local machine runtime state under $HARNESS_HOME/state/.
type Store struct {
	stateDir string

	mu           sync.Mutex
	recordLocks  map[string]*sync.Mutex
	chatJournals map[string]*eventJournal
	runJournals  map[string]*eventJournal
	boards       map[string]*ArtifactBoard

	globalSubsMu    sync.Mutex
	globalSubs      map[uint64]chan Event
	nextGlobalSubID uint64
}

// New opens or initializes the filesystem Store rooted at stateDir (e.g. ~/.harness/state).
func New(stateDir string) (*Store, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, fmt.Errorf("stateDir is required")
	}
	for _, sub := range []string{stateDir, filepath.Join(stateDir, "chats"), filepath.Join(stateDir, "runs")} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", sub, err)
		}
	}
	return &Store{
		stateDir:     stateDir,
		recordLocks:  make(map[string]*sync.Mutex),
		chatJournals: make(map[string]*eventJournal),
		runJournals:  make(map[string]*eventJournal),
		boards:       make(map[string]*ArtifactBoard),
		globalSubs:   make(map[uint64]chan Event),
	}, nil
}

// StateDir returns the root state directory path.
func (s *Store) StateDir() string {
	return s.stateDir
}

// ChatDir returns state/chats/<chat_id>.
func (s *Store) ChatDir(chatID string) string {
	return filepath.Join(s.stateDir, "chats", chatID)
}

// RunDir returns state/runs/<run_id>.
func (s *Store) RunDir(runID string) string {
	return filepath.Join(s.stateDir, "runs", runID)
}

// ArtifactsDir returns state/runs/<run_id>/artifacts.
func (s *Store) ArtifactsDir(runID string) string {
	return filepath.Join(s.RunDir(runID), "artifacts")
}

// NewID generates a collision-free, sortable identifier with the given prefix (e.g. "chat" or "run").
func NewID(prefix string) string {
	var randBytes [5]byte
	_, _ = rand.Read(randBytes[:])
	ts := time.Now().UTC().Format("20060102-150405")
	if prefix == "" {
		return fmt.Sprintf("%s-%s", ts, hex.EncodeToString(randBytes[:]))
	}
	return fmt.Sprintf("%s_%s_%s", prefix, ts, hex.EncodeToString(randBytes[:]))
}

// EnsureAuthToken loads or creates state/auth.token with strict 0600 permissions.
func (s *Store) EnsureAuthToken() (string, error) {
	tokenPath := filepath.Join(s.stateDir, "auth.token")
	if data, err := os.ReadFile(tokenPath); err == nil {
		tok := strings.TrimSpace(string(data))
		if len(tok) >= 32 {
			_ = os.Chmod(tokenPath, 0o600)
			return tok, nil
		}
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate auth token: %w", err)
	}
	tok := hex.EncodeToString(raw[:])
	if err := writeBytesAtomic(tokenPath, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	return tok, nil
}

func validateRecordID(id string) error {
	if id == "" || strings.Contains(id, "..") || strings.ContainsAny(id, `/\`) || !safeRecordIDRegex.MatchString(id) {
		return fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	return nil
}

func (s *Store) recordLock(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.recordLocks[key]
	if !ok {
		m = &sync.Mutex{}
		s.recordLocks[key] = m
	}
	return m
}

func (s *Store) publishGlobal(ev Event) {
	s.globalSubsMu.Lock()
	defer s.globalSubsMu.Unlock()
	for _, ch := range s.globalSubs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// SubscribeAll subscribes to live events emitted across all chats and runs.
func (s *Store) SubscribeAll() (<-chan Event, func()) {
	s.globalSubsMu.Lock()
	defer s.globalSubsMu.Unlock()

	s.nextGlobalSubID++
	id := s.nextGlobalSubID
	ch := make(chan Event, subscriberBufferSize)
	s.globalSubs[id] = ch

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			s.globalSubsMu.Lock()
			if existing, ok := s.globalSubs[id]; ok {
				delete(s.globalSubs, id)
				close(existing)
			}
			s.globalSubsMu.Unlock()
		})
	}
	return ch, cancel
}

// --- Single Chat Storage ---

func (s *Store) chatMetaPath(chatID string) string {
	return filepath.Join(s.ChatDir(chatID), "chat.json")
}

func (s *Store) chatJournal(chatID string) *eventJournal {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.chatJournals[chatID]
	if !ok {
		j = newEventJournal(filepath.Join(s.ChatDir(chatID), "events.jsonl"), "chat", chatID, s.publishGlobal)
		s.chatJournals[chatID] = j
	}
	return j
}

// CreateChat persists a new Single Chat record and initializes its directory.
func (s *Store) CreateChat(rec ChatRecord) (*ChatRecord, error) {
	if rec.ID == "" {
		rec.ID = NewID("chat")
	}
	if err := validateRecordID(rec.ID); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	if strings.TrimSpace(rec.Title) == "" {
		rec.Title = "New Chat"
	}

	lock := s.recordLock("chat:" + rec.ID)
	lock.Lock()
	defer lock.Unlock()

	if err := os.MkdirAll(s.ChatDir(rec.ID), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir chat %s: %w", rec.ID, err)
	}
	if err := writeJSONAtomic(s.chatMetaPath(rec.ID), rec, 0o644); err != nil {
		return nil, err
	}
	cp := cloneChatRecord(rec)
	return &cp, nil
}

// GetChat loads a Single Chat record from disk.
func (s *Store) GetChat(chatID string) (*ChatRecord, error) {
	if err := validateRecordID(chatID); err != nil {
		return nil, err
	}
	lock := s.recordLock("chat:" + chatID)
	lock.Lock()
	defer lock.Unlock()

	return s.getChatUnlocked(chatID)
}

func (s *Store) getChatUnlocked(chatID string) (*ChatRecord, error) {
	data, err := os.ReadFile(s.chatMetaPath(chatID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: chat %q", ErrNotFound, chatID)
		}
		return nil, fmt.Errorf("read chat %s: %w", chatID, err)
	}
	var rec ChatRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("parse chat %s: %w", chatID, err)
	}
	return &rec, nil
}

// UpdateChat overwrites an existing Single Chat record atomically.
func (s *Store) UpdateChat(rec ChatRecord) (*ChatRecord, error) {
	if err := validateRecordID(rec.ID); err != nil {
		return nil, err
	}
	lock := s.recordLock("chat:" + rec.ID)
	lock.Lock()
	defer lock.Unlock()

	if _, err := os.Stat(s.chatMetaPath(rec.ID)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: chat %q", ErrNotFound, rec.ID)
		}
		return nil, err
	}
	rec.UpdatedAt = time.Now().UTC()
	if err := writeJSONAtomic(s.chatMetaPath(rec.ID), rec, 0o644); err != nil {
		return nil, err
	}
	cp := cloneChatRecord(rec)
	return &cp, nil
}

// MutateChat atomically reads, mutates, and persists a Single Chat record under a per-chat mutex.
func (s *Store) MutateChat(chatID string, fn func(*ChatRecord) error) (*ChatRecord, error) {
	if err := validateRecordID(chatID); err != nil {
		return nil, err
	}
	lock := s.recordLock("chat:" + chatID)
	lock.Lock()
	defer lock.Unlock()

	rec, err := s.getChatUnlocked(chatID)
	if err != nil {
		return nil, err
	}
	if err := fn(rec); err != nil {
		return nil, err
	}
	rec.UpdatedAt = time.Now().UTC()
	if err := writeJSONAtomic(s.chatMetaPath(chatID), rec, 0o644); err != nil {
		return nil, err
	}
	cp := cloneChatRecord(*rec)
	return &cp, nil
}

// ListChats returns all chats ordered by Pinned (true first), then UpdatedAt descending.
func (s *Store) ListChats() ([]ChatRecord, error) {
	chatsRoot := filepath.Join(s.stateDir, "chats")
	entries, err := os.ReadDir(chatsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []ChatRecord
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		rec, err := s.GetChat(e.Name())
		if err != nil {
			continue
		}
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Pinned != out[j].Pinned {
			return out[i].Pinned
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

// DeleteChat removes a Single Chat directory (including read-only staged skills).
func (s *Store) DeleteChat(chatID string) error {
	if err := validateRecordID(chatID); err != nil {
		return err
	}
	lock := s.recordLock("chat:" + chatID)
	lock.Lock()
	defer lock.Unlock()

	s.mu.Lock()
	if j, ok := s.chatJournals[chatID]; ok {
		j.closeAllSubscribers()
		delete(s.chatJournals, chatID)
	}
	s.mu.Unlock()

	return removeAllForceWritable(s.ChatDir(chatID))
}

// AppendChatEvent appends an immutable event with monotonic Seq to chats/<chat_id>/events.jsonl.
func (s *Store) AppendChatEvent(chatID, eventType, agentID string, payload any) (Event, error) {
	if err := validateRecordID(chatID); err != nil {
		return Event{}, err
	}
	return s.chatJournal(chatID).append(eventType, agentID, payload)
}

// ReadChatEvents reads all events in chats/<chat_id>/events.jsonl with Seq > afterSeq.
func (s *Store) ReadChatEvents(chatID string, afterSeq int64) ([]Event, error) {
	if err := validateRecordID(chatID); err != nil {
		return nil, err
	}
	return s.chatJournal(chatID).readAfter(afterSeq)
}

// SubscribeChat atomically replays events after afterSeq and opens a live event stream for chatID.
func (s *Store) SubscribeChat(chatID string, afterSeq int64) ([]Event, <-chan Event, func(), error) {
	if err := validateRecordID(chatID); err != nil {
		return nil, nil, nil, err
	}
	return s.chatJournal(chatID).subscribe(afterSeq)
}

// --- Team Run Storage ---

func (s *Store) runMetaPath(runID string) string {
	return filepath.Join(s.RunDir(runID), "run.json")
}

func (s *Store) runJournal(runID string) *eventJournal {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.runJournals[runID]
	if !ok {
		j = newEventJournal(filepath.Join(s.RunDir(runID), "events.jsonl"), "run", runID, s.publishGlobal)
		s.runJournals[runID] = j
	}
	return j
}

// Artifacts returns the versioned ArtifactBoard for runID.
func (s *Store) Artifacts(runID string) (*ArtifactBoard, error) {
	if err := validateRecordID(runID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.boards[runID]
	if !ok {
		b = newArtifactBoard(s.ArtifactsDir(runID))
		s.boards[runID] = b
	}
	return b, nil
}

// WriteArtifact is a convenience wrapper around Artifacts(runID).WriteArtifact.
func (s *Store) WriteArtifact(runID, name, summary, content, mode string, expectedRevision *int) (ArtifactMeta, error) {
	b, err := s.Artifacts(runID)
	if err != nil {
		return ArtifactMeta{}, err
	}
	return b.WriteArtifact(name, summary, content, mode, expectedRevision)
}

// ReadArtifact is a convenience wrapper around Artifacts(runID).ReadArtifact.
func (s *Store) ReadArtifact(runID, name string) (Artifact, error) {
	b, err := s.Artifacts(runID)
	if err != nil {
		return Artifact{}, err
	}
	return b.ReadArtifact(name)
}

// ListArtifacts is a convenience wrapper around Artifacts(runID).ListArtifacts.
func (s *Store) ListArtifacts(runID string) ([]ArtifactMeta, error) {
	b, err := s.Artifacts(runID)
	if err != nil {
		return nil, err
	}
	return b.ListArtifacts()
}

// CreateRun persists a new Team Run record and initializes runs/<run_id>/{artifacts,agents,worktrees}.
func (s *Store) CreateRun(rec RunRecord) (*RunRecord, error) {
	if rec.ID == "" {
		rec.ID = NewID("run")
	}
	if err := validateRecordID(rec.ID); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	if rec.StartedAt.IsZero() {
		rec.StartedAt = now
	}
	rec.UpdatedAt = now
	if rec.Status == "" {
		rec.Status = RunStatusRunning
	}
	if rec.Agents == nil {
		rec.Agents = make(map[string]AgentStateSnapshot)
	}

	lock := s.recordLock("run:" + rec.ID)
	lock.Lock()
	defer lock.Unlock()

	runDir := s.RunDir(rec.ID)
	for _, sub := range []string{
		runDir,
		filepath.Join(runDir, "artifacts"),
		filepath.Join(runDir, "agents"),
		filepath.Join(runDir, "worktrees"),
	} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", sub, err)
		}
	}

	if err := writeJSONAtomic(s.runMetaPath(rec.ID), rec, 0o644); err != nil {
		return nil, err
	}
	cp := cloneRunRecord(rec)
	return &cp, nil
}

// GetRun loads a Team Run record from disk.
func (s *Store) GetRun(runID string) (*RunRecord, error) {
	if err := validateRecordID(runID); err != nil {
		return nil, err
	}
	lock := s.recordLock("run:" + runID)
	lock.Lock()
	defer lock.Unlock()

	return s.getRunUnlocked(runID)
}

func (s *Store) getRunUnlocked(runID string) (*RunRecord, error) {
	data, err := os.ReadFile(s.runMetaPath(runID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: run %q", ErrNotFound, runID)
		}
		return nil, fmt.Errorf("read run %s: %w", runID, err)
	}
	var rec RunRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("parse run %s: %w", runID, err)
	}
	if rec.Agents == nil {
		rec.Agents = make(map[string]AgentStateSnapshot)
	}
	return &rec, nil
}

// UpdateRun overwrites an existing Team Run record atomically.
func (s *Store) UpdateRun(rec RunRecord) (*RunRecord, error) {
	if err := validateRecordID(rec.ID); err != nil {
		return nil, err
	}
	lock := s.recordLock("run:" + rec.ID)
	lock.Lock()
	defer lock.Unlock()

	if _, err := os.Stat(s.runMetaPath(rec.ID)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: run %q", ErrNotFound, rec.ID)
		}
		return nil, err
	}
	rec.UpdatedAt = time.Now().UTC()
	if err := writeJSONAtomic(s.runMetaPath(rec.ID), rec, 0o644); err != nil {
		return nil, err
	}
	cp := cloneRunRecord(rec)
	return &cp, nil
}

// MutateRun atomically reads, mutates, and persists a Team Run record under a per-run mutex.
func (s *Store) MutateRun(runID string, fn func(*RunRecord) error) (*RunRecord, error) {
	if err := validateRecordID(runID); err != nil {
		return nil, err
	}
	lock := s.recordLock("run:" + runID)
	lock.Lock()
	defer lock.Unlock()

	rec, err := s.getRunUnlocked(runID)
	if err != nil {
		return nil, err
	}
	if err := fn(rec); err != nil {
		return nil, err
	}
	rec.UpdatedAt = time.Now().UTC()
	if err := writeJSONAtomic(s.runMetaPath(runID), rec, 0o644); err != nil {
		return nil, err
	}
	cp := cloneRunRecord(*rec)
	return &cp, nil
}

// ListRuns returns all Team Runs ordered by CreatedAt descending.
func (s *Store) ListRuns() ([]RunRecord, error) {
	runsRoot := filepath.Join(s.stateDir, "runs")
	entries, err := os.ReadDir(runsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []RunRecord
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		rec, err := s.GetRun(e.Name())
		if err != nil {
			continue
		}
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// DeleteRun removes a Team Run directory (restoring write permissions on read-only staged skills before removal).
func (s *Store) DeleteRun(runID string) error {
	if err := validateRecordID(runID); err != nil {
		return err
	}
	lock := s.recordLock("run:" + runID)
	lock.Lock()
	defer lock.Unlock()

	s.mu.Lock()
	if j, ok := s.runJournals[runID]; ok {
		j.closeAllSubscribers()
		delete(s.runJournals, runID)
	}
	delete(s.boards, runID)
	s.mu.Unlock()

	return removeAllForceWritable(s.RunDir(runID))
}

// AppendRunEvent appends an immutable event with monotonic Seq to runs/<run_id>/events.jsonl.
func (s *Store) AppendRunEvent(runID, eventType, agentID string, payload any) (Event, error) {
	if err := validateRecordID(runID); err != nil {
		return Event{}, err
	}
	return s.runJournal(runID).append(eventType, agentID, payload)
}

// ReadRunEvents reads all events in runs/<run_id>/events.jsonl with Seq > afterSeq.
func (s *Store) ReadRunEvents(runID string, afterSeq int64) ([]Event, error) {
	if err := validateRecordID(runID); err != nil {
		return nil, err
	}
	return s.runJournal(runID).readAfter(afterSeq)
}

// RunSnapshot reads metadata and history under the same locks, without
// initializing (and potentially repairing) the journal on a read-only GET.
func (s *Store) RunSnapshot(runID string) (*RunRecord, []Event, error) {
	if err := validateRecordID(runID); err != nil {
		return nil, nil, err
	}
	lock := s.recordLock("run:" + runID)
	lock.Lock()
	defer lock.Unlock()
	j := s.runJournal(runID)
	j.mu.Lock()
	defer j.mu.Unlock()
	rec, err := s.getRunUnlocked(runID)
	if err != nil {
		return nil, nil, err
	}
	events, err := j.readAfterLocked(0)
	return rec, events, err
}

// SubscribeRun atomically replays events after afterSeq and opens a live event stream for runID.
func (s *Store) SubscribeRun(runID string, afterSeq int64) ([]Event, <-chan Event, func(), error) {
	if err := validateRecordID(runID); err != nil {
		return nil, nil, nil, err
	}
	return s.runJournal(runID).subscribe(afterSeq)
}

// --- Helpers ---

func cloneChatRecord(r ChatRecord) ChatRecord {
	r.ContextPaths = append([]string(nil), r.ContextPaths...)
	r.FocusFiles = append([]string(nil), r.FocusFiles...)
	r.Skills = append([]string(nil), r.Skills...)
	r.PromotedRunIDs = append([]string(nil), r.PromotedRunIDs...)
	return r
}

func cloneRunRecord(r RunRecord) RunRecord {
	r.ContextPaths = append([]string(nil), r.ContextPaths...)
	r.FocusFiles = append([]string(nil), r.FocusFiles...)
	r.RecommendedArtifacts = append([]string(nil), r.RecommendedArtifacts...)
	if r.CompletedAt != nil {
		t := *r.CompletedAt
		r.CompletedAt = &t
	}
	if r.Metrics.StartQuotaPct != nil {
		v := *r.Metrics.StartQuotaPct
		r.Metrics.StartQuotaPct = &v
	}
	if r.Metrics.LastQuotaPct != nil {
		v := *r.Metrics.LastQuotaPct
		r.Metrics.LastQuotaPct = &v
	}
	if len(r.MemberOverrides) > 0 {
		overrides := make(map[string]RunMemberOverride, len(r.MemberOverrides))
		for k, v := range r.MemberOverrides {
			if v.Skills != nil {
				skCopy := append([]string(nil), (*v.Skills)...)
				v.Skills = &skCopy
			}
			overrides[k] = v
		}
		r.MemberOverrides = overrides
	} else {
		r.MemberOverrides = nil
	}
	agents := make(map[string]AgentStateSnapshot, len(r.Agents))
	for k, v := range r.Agents {
		agents[k] = v
	}
	r.Agents = agents
	return r
}

func writeJSONAtomic(targetPath string, v any, perm os.FileMode) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal json for %s: %w", targetPath, err)
	}
	b = append(b, '\n')
	return writeBytesAtomic(targetPath, b, perm)
}

func writeBytesAtomic(targetPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".store-tmp-*")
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

	if _, err := tmp.Write(data); err != nil {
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

func removeAllForceWritable(root string) error {
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700)
		} else {
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	return os.RemoveAll(root)
}
