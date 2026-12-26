package reel

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/self-deprecated/agent-reel/internal/visualstore"
)

// sealedEntryBytes is the accounted fixed cost of one retained value: its
// stamp, map slot and struct.
const sealedEntryBytes = 1 << 10

// sealedAgeMax bounds how long a value is served without authenticating its
// file again: a change no stamp shows, such as silent disk corruption, is
// noticed within it. Each value lives a random half to whole of it, so values
// read together do not expire together.
const sealedAgeMax = 10 * time.Minute

// sealedCache keeps values derived only from a sealed file's content across
// the requests of one library server, keyed by recording ID. seal.Open
// authenticated the file for one lstat identity, so a value holds as long as
// that identity does (the listCache rule), and for at most sealedAgeMax: every
// hit lstats the file (dev, ino, size, mode, owner, mtime, ctime) and the
// absence of its journal siblings again, and any difference reads the file
// afresh. Failures are never retained.
//
// Values are shared between callers, so V must be immutable: strings, numbers
// and structs of them, never a pointer, slice or map.
type sealedCache[V any] struct {
	mu                   sync.Mutex
	entries              map[string]sealedEntry[V]
	bytes                int
	maxEntries, maxBytes int

	grace time.Duration
	// wallNow has no monotonic reading: Go would compare those instead and hide
	// a wall clock that was set back. running is never set back, so sealedAgeMax
	// holds even then.
	wallNow func() time.Time
	running func() time.Duration
	stamp   func(path string) (fileStamp, bool)

	hits   atomic.Int64
	misses atomic.Int64
}
type sealedEntry[V any] struct {
	value             V
	size              int
	stamp             fileStamp
	cachedAt, expires time.Time
	expiresRunning    time.Duration
}

func newSealedCache[V any](entries, bytes int) *sealedCache[V] {
	made := time.Now()
	return &sealedCache[V]{entries: map[string]sealedEntry[V]{}, maxEntries: entries, maxBytes: bytes, grace: listCacheGraceDefault,
		wallNow: func() time.Time { return time.Now().Round(0) },
		running: func() time.Duration { return time.Since(made) },
		stamp:   sealedStamp}
}

// sealedStamp stamps a sealed file. Like seal.Open it refuses a file with a
// journal sibling.
func sealedStamp(path string) (fileStamp, bool) {
	file, ok := stampPath(path)
	if !ok || file.absent {
		return fileStamp{}, false
	}
	for _, suffix := range visualstore.SealedSiblings {
		if sibling, ok := stampPath(path + suffix); !ok || !sibling.absent {
			return fileStamp{}, false
		}
	}
	return file, true
}

// unchanged stamps old's file again and compares; librarySame also requires
// that the user still owns it.
func (c *sealedCache[V]) unchanged(old fileStamp) bool {
	now, ok := c.stamp(old.path)
	return ok && librarySame(old.info, now.info) && old.ctime.Equal(now.ctime)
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
	started, running := c.wallNow(), c.running()
	if value, ok := c.lookup(id, path, started, running); ok {
		c.hits.Add(1)
		return value, nil
	}
	c.misses.Add(1)
	stamp, stamped := c.stamp(path)
	value, size, err := read()
	if err != nil || !stamped || !stampsSafeToCache([]fileStamp{stamp}, started, c.grace) || !c.unchanged(stamp) {
		return value, err
	}
	life := sealedAgeMax/2 + rand.N(sealedAgeMax/2)
	c.store(id, sealedEntry[V]{value: value, size: size + sealedEntryBytes + len(path), stamp: stamp, cachedAt: started, expires: started.Add(life), expiresRunning: running + life})
	return value, nil
}

func (c *sealedCache[V]) lookup(id, path string, wall time.Time, running time.Duration) (value V, ok bool) {
	c.mu.Lock()
	entry, ok := c.entries[id]
	c.mu.Unlock()
	if !ok {
		return value, false
	}
	aged := wall.Before(entry.cachedAt) || !wall.Before(entry.expires) || running >= entry.expiresRunning
	if aged || entry.stamp.path != path || !c.unchanged(entry.stamp) {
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
