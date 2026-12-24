package store

import (
	"bytes"
	"encoding/json"
	"sync"
)

// Bound the number of decoded records and their source buffers independently
// of the size of the history. Large records still use the normal decoder.
const (
	maxCachedRecords = 1024 // per kind
	maxCachedJSON    = 16 << 10
)

type metadataEntry[T any] struct {
	raw    []byte
	record *T
}

// Only list scans populate this cache. The record lock serializes access
// for a single ID. The cache lock protects the map across different IDs.
type metadataCache[T any] struct {
	mu      sync.Mutex
	entries map[string]metadataEntry[T]
}

func (c *metadataCache[T]) forget(id string) {
	c.mu.Lock()
	delete(c.entries, id)
	c.mu.Unlock()
}

// Always compare the actual bytes read under the record lock. File size,
// inode and timestamps are insufficient to detect all external replacements.
// Cached records are immutable. Even the first caller gets its own copy.
func (c *metadataCache[T]) decode(id string, raw []byte, forList bool, clone func(T) T) (*T, error) {
	if !forList || cap(raw) > maxCachedJSON {
		var rec T
		err := json.Unmarshal(raw, &rec)
		if err != nil || forList {
			c.forget(id)
		}
		return &rec, err
	}

	c.mu.Lock()
	entry, ok := c.entries[id]
	c.mu.Unlock()
	if !ok || !bytes.Equal(raw, entry.raw) {
		var rec T
		if err := json.Unmarshal(raw, &rec); err != nil {
			c.forget(id)
			return nil, err
		}
		entry = metadataEntry[T]{raw: raw, record: &rec}
		c.mu.Lock()
		if c.entries == nil {
			c.entries = make(map[string]metadataEntry[T])
		}
		delete(c.entries, id)
		if len(c.entries) >= maxCachedRecords {
			// Evict an arbitrary entry. FIFO would thrash on repeated
			// sequential scans just above the limit.
			for key := range c.entries {
				delete(c.entries, key)
				break
			}
		}
		c.entries[id] = entry
		c.mu.Unlock()
	}
	out := clone(*entry.record)
	return &out, nil
}
