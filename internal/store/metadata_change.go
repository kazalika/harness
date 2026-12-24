package store

// MetadataChange identifies a committed record or a tombstone. Consumers
// can coalesce dirty IDs and reconcile the latest state via GetChat/GetRun.
// These are local hints, not a durable log: rebuild after a crash or edits
// by other processes. Repeated deletes may emit duplicate tombstones.
type MetadataChange struct {
	Scope   string // "chat" or "run"
	ID      string
	Deleted bool
}

// NewWithMetadataObserver opens a store with an optional projection hook.
// observe runs under the record lock in commit order for that ID and may
// run concurrently for other IDs. It must only mark pending work, never
// block or call back into Store. New leaves the hook disabled.
func NewWithMetadataObserver(stateDir string, observe func(MetadataChange)) (*Store, error) {
	s, err := New(stateDir)
	if err != nil {
		return nil, err
	}
	s.observeMetadata = observe
	return s, nil
}

func (s *Store) notifyMetadata(scope, id string, deleted bool) {
	if s.observeMetadata != nil {
		s.observeMetadata(MetadataChange{Scope: scope, ID: id, Deleted: deleted})
	}
}

func (s *Store) commitChatUnlocked(id string, rec *ChatRecord) (*ChatRecord, error) {
	s.chatCache.forget(id)
	if err := writeJSONAtomic(s.chatMetaPath(id), rec, 0o644); err != nil {
		return nil, err
	}
	s.notifyMetadata("chat", id, false)
	cp := cloneChatRecord(*rec)
	return &cp, nil
}

func (s *Store) commitRunUnlocked(id string, rec *RunRecord) (*RunRecord, error) {
	s.runCache.forget(id)
	if err := writeJSONAtomic(s.runMetaPath(id), rec, 0o644); err != nil {
		return nil, err
	}
	s.notifyMetadata("run", id, false)
	cp := cloneRunRecord(*rec)
	return &cp, nil
}
