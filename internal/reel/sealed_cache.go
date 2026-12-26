package reel

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/self-deprecated/agent-reel/internal/visualstore"
)

// sealedEntryBytes is the accounted fixed cost of one retained value: its
// stamps, map slot and struct.
const sealedEntryBytes = 1 << 10

// sealedCache keeps values derived only from a sealed file's content across
// the requests of one library server, keyed by recording ID. seal.Open
// authenticated the file for one lstat identity, so a value holds exactly as
// long as that identity does (the listCache rule): every hit lstats the file
// (dev, ino, size, mode, owner, mtime, ctime) and the absence of its journal
// siblings again, and any difference reads the file afresh. Failures are never
// retained.
//
// Values are shared between callers, which must copy what they hand out.
type sealedCache[V any] struct {
	mu                   sync.Mutex
	entries              map[string]sealedEntry[V]
	bytes                int
	maxEntries, maxBytes int

	grace   time.Duration
	wallNow func() time.Time

	hits   atomic.Int64
	misses atomic.Int64
}
type sealedEntry[V any] struct {
	value    V
	size     int
	stamps   []fileStamp // the file first
	cachedAt time.Time
}

func newSealedCache[V any](entries, bytes int) *sealedCache[V] {
	return &sealedCache[V]{entries: map[string]sealedEntry[V]{}, maxEntries: entries, maxBytes: bytes, grace: listCacheGraceDefault, wallNow: time.Now}
}

// sealedStamps stamps a sealed file and its absent journal siblings. It
// refuses a file with a sibling, as seal.Open does.
func sealedStamps(path string) ([]fileStamp, bool) {
	file, ok := stampPath(path)
	if !ok || file.absent {
		return nil, false
	}
	stamps := append(make([]fileStamp, 0, 1+len(visualstore.SealedSiblings)), file)
	for _, suffix := range visualstore.SealedSiblings {
		sibling, ok := stampPath(path + suffix)
		if !ok || !sibling.absent {
			return nil, false
		}
		stamps = append(stamps, sibling)
	}
	return stamps, true
}

// load returns the value retained for the sealed file of recording id at path,
// or reads it. read also returns the value's approximate size in memory. The
// value is retained only when the file did not change during the read and was
// already older than the grace before it, so a later write always moves a stamp.
// A nil cache always reads.
func (c *sealedCache[V]) load(id, path string, read func() (V, int, error)) (V, error) {
	if c == nil {
		value, _, err := read()
		return value, err
	}
	started := c.wallNow()
	if value, ok := c.lookup(id, path, started); ok {
		c.hits.Add(1)
		return value, nil
	}
	c.misses.Add(1)
	stamps, stamped := sealedStamps(path)
	value, size, err := read()
	if err != nil || !stamped || !stampsSafeToCache(stamps, started, c.grace) || !stampsMatch(stamps) {
		return value, err
	}
	c.store(id, sealedEntry[V]{value: value, size: size + sealedEntryBytes + len(stamps)*len(path), stamps: stamps, cachedAt: started})
	return value, nil
}

func (c *sealedCache[V]) lookup(id, path string, wall time.Time) (value V, ok bool) {
	c.mu.Lock()
	entry, ok := c.entries[id]
	c.mu.Unlock()
	if !ok {
		return value, false
	}
	if entry.stamps[0].path != path || wall.Before(entry.cachedAt) || !stampsMatch(entry.stamps) {
		c.mu.Lock()
		c.drop(id)
		c.mu.Unlock()
		return value, false
	}
	return entry.value, true
}

// store evicts arbitrary entries to stay within the bounds: pollers cycle
// through a whole page, where evicting the least recently used never hits.
func (c *sealedCache[V]) store(id string, entry sealedEntry[V]) {
	if entry.size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop(id)
	for old := range c.entries {
		if len(c.entries) < c.maxEntries && c.bytes+entry.size <= c.maxBytes {
			break
		}
		c.drop(old)
	}
	c.entries[id] = entry
	c.bytes += entry.size
}

// drop requires mu.
func (c *sealedCache[V]) drop(id string) {
	if old, ok := c.entries[id]; ok {
		c.bytes -= old.size
		delete(c.entries, id)
	}
}
