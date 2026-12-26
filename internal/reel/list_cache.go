package reel

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/self-deprecated/agent-reel/internal/links"
)

const listCacheGraceDefault = 2 * time.Second

// fileStamp records the exact lstat identity of a path (or its absence).
// Non-absent stamps are cached only when both mtime and ctime were already
// strictly older than readStart-grace before the file was read, preventing
// same-jiffy in-place writes from matching an earlier stamp.
type fileStamp struct {
	path   string
	absent bool
	info   os.FileInfo
	ctime  time.Time
}

func stampPath(path string) (fileStamp, bool) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileStamp{path: path, absent: true}, true
	}
	if err != nil {
		return fileStamp{}, false
	}
	ct, ok := fileCtime(st)
	if !ok {
		return fileStamp{}, false
	}
	return fileStamp{path: path, info: st, ctime: ct}, true
}

func stampsSafeToCache(stamps []fileStamp, readStart time.Time, grace time.Duration) bool {
	if grace <= 0 {
		return true
	}
	cutoff := readStart.Add(-grace)
	for _, s := range stamps {
		if s.absent {
			continue
		}
		if !s.info.ModTime().Before(cutoff) || !s.ctime.Before(cutoff) {
			return false
		}
	}
	return true
}

func stampsMatch(stamps []fileStamp) bool {
	for _, s := range stamps {
		cur, err := os.Lstat(s.path)
		if s.absent {
			if !errors.Is(err, os.ErrNotExist) {
				return false
			}
			continue
		}
		if err != nil {
			return false
		}
		ct, ok := fileCtime(cur)
		if !ok || !librarySame(s.info, cur) || !s.ctime.Equal(ct) {
			return false
		}
	}
	return true
}

// cachedTargetRow holds one target's stat-validated listOne projection (without
// link Role/Parent). Unsealed non-stopped rows still re-probe their holder
// control socket on every observation.
type cachedTargetRow struct {
	baseRow    listRecording
	dir        string
	needsProbe bool
	stamps     []fileStamp
	cachedAt   time.Time
}

type cachedLinkGrouping struct {
	grouping links.Grouping
	stamps   []fileStamp
	cachedAt time.Time
}

// listCache keeps stat-validated per-target projections and link grouping
// across periodic observations of the same library (used by service feed).
// Every hit re-verifies every contributing path's lstat fingerprint (dev, ino,
// size, mode, owner, mtime, ctime) and re-probes any unsealed non-stopped
// holder socket; any mismatch falls back to a full fresh read.
type listCache struct {
	mu       sync.Mutex
	rootPath string
	sealName string
	rootInfo os.FileInfo
	rows     map[string]cachedTargetRow
	links    *cachedLinkGrouping

	// Last verified JSON output length for the identical report, avoiding a
	// redundant json.Marshal of the full page on unchanged idle ticks.
	lastReport     listReport
	lastOutputSize int

	grace   time.Duration
	wallNow func() time.Time

	hits       atomic.Int64
	misses     atomic.Int64
	linkHits   atomic.Int64
	linkMisses atomic.Int64
}

func newListCache() *listCache {
	return &listCache{
		rows:    map[string]cachedTargetRow{},
		grace:   listCacheGraceDefault,
		wallNow: time.Now,
	}
}

// now is the wall clock without its monotonic reading: Go would compare those
// instead and hide a wall clock that was set back since an entry was cached.
func (c *listCache) now() time.Time {
	now := time.Now()
	if c.wallNow != nil {
		now = c.wallNow()
	}
	return now.Round(0)
}

// prepare aligns the cache with the current library root and seal template.
// If the library root was replaced (different inode/device) or config changed,
// every cached entry is discarded.
func (c *listCache) prepare(root, sealName string, rootInfo os.FileInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rootPath != root || c.sealName != sealName || c.rootInfo == nil || !os.SameFile(c.rootInfo, rootInfo) {
		clear(c.rows)
		c.links = nil
		c.lastReport = listReport{}
		c.lastOutputSize = 0
		c.rootPath = root
		c.sealName = sealName
		c.rootInfo = rootInfo
	}
}

func cloneListRecording(r listRecording) listRecording {
	if r.Target != nil {
		t := *r.Target
		r.Target = &t
	}
	return r
}

func (c *listCache) lookupRow(key string, wall time.Time) (listRecording, string, bool, bool) {
	c.mu.Lock()
	entry, ok := c.rows[key]
	c.mu.Unlock()
	if !ok || wall.Before(entry.cachedAt) || !stampsMatch(entry.stamps) {
		return listRecording{}, "", false, false
	}
	c.hits.Add(1)
	return cloneListRecording(entry.baseRow), entry.dir, entry.needsProbe, true
}

func (c *listCache) storeRow(key string, row listRecording, loc recordingLocation, usedRootScan bool, root string, readStart time.Time) {
	c.misses.Add(1)
	if row.Metadata != "observed" && row.Metadata != "unsupported" {
		c.mu.Lock()
		delete(c.rows, key)
		c.mu.Unlock()
		return
	}
	stamps, ok := targetRowStamps(root, key, row.ID, loc, usedRootScan)
	if !ok || !stampsSafeToCache(stamps, readStart, c.grace) {
		c.mu.Lock()
		delete(c.rows, key)
		c.mu.Unlock()
		return
	}
	base := cloneListRecording(row)
	base.Role, base.Parent = "", ""
	needsProbe := row.Metadata == "observed" && loc.Kind == "dir" && row.Status != "stopped"
	if needsProbe {
		base.Holder = "not-checked"
	}
	c.mu.Lock()
	c.rows[key] = cachedTargetRow{
		baseRow:    base,
		dir:        loc.Dir,
		needsProbe: needsProbe,
		stamps:     stamps,
		cachedAt:   readStart,
	}
	c.mu.Unlock()
}

func targetRowStamps(root, key, id string, loc recordingLocation, usedRootScan bool) ([]fileStamp, bool) {
	stamps := make([]fileStamp, 0, 6)
	add := func(path string) bool {
		st, ok := stampPath(path)
		if !ok {
			return false
		}
		stamps = append(stamps, st)
		return true
	}
	if !add(filepath.Join(root, "targets", key+".json")) {
		return nil, false
	}
	if usedRootScan {
		if !add(root) {
			return nil, false
		}
	}
	switch loc.Kind {
	case "sealed":
		if !add(loc.Path) {
			return nil, false
		}
		recDir := filepath.Join(root, "recordings", id)
		dirStamp, ok := stampPath(recDir)
		if !ok {
			return nil, false
		}
		stamps = append(stamps, dirStamp)
		if !dirStamp.absent {
			if !add(filepath.Join(recDir, "launch.json")) {
				return nil, false
			}
		}
	case "dir":
		if !add(loc.Dir) || !add(filepath.Join(loc.Dir, "state.json")) || !add(filepath.Join(loc.Dir, "launch.json")) {
			return nil, false
		}
		if !usedRootScan {
			// Default template: prove <root>/<id>.areel is still absent.
			sealedStamp, ok := stampPath(filepath.Join(root, id+".areel"))
			if !ok || !sealedStamp.absent {
				return nil, false
			}
			stamps = append(stamps, sealedStamp)
		}
	default:
		return nil, false
	}
	return stamps, true
}

func (c *listCache) pruneRows(keep []string) {
	active := make(map[string]struct{}, len(keep))
	for _, k := range keep {
		active[k] = struct{}{}
	}
	c.mu.Lock()
	for k := range c.rows {
		if _, ok := active[k]; !ok {
			delete(c.rows, k)
		}
	}
	c.mu.Unlock()
}

func (c *listCache) linkGrouping(root, sealName string) (links.Grouping, error) {
	linksDir := filepath.Join(root, links.Dir)
	if _, err := os.Lstat(linksDir); errors.Is(err, os.ErrNotExist) {
		c.mu.Lock()
		c.links = nil
		c.mu.Unlock()
		return links.Grouping{ParentOf: map[string]string{}, LinkOf: map[string]string{}, Children: map[string][]string{}}, nil
	}
	wall := c.now()
	c.mu.Lock()
	cached := c.links
	c.mu.Unlock()
	if cached != nil && !wall.Before(cached.cachedAt) && stampsMatch(cached.stamps) {
		c.linkHits.Add(1)
		return cached.grouping, nil
	}
	c.linkMisses.Add(1)
	readStart := c.now()
	grouping, usedLaunchTemplates, err := linkGroupingTracked(root, sealName)
	if err != nil {
		c.mu.Lock()
		c.links = nil
		c.mu.Unlock()
		return links.Grouping{}, err
	}
	if !usedLaunchTemplates {
		if stamps, ok := linkGroupingStamps(root, linksDir); ok && stampsSafeToCache(stamps, readStart, c.grace) {
			c.mu.Lock()
			c.links = &cachedLinkGrouping{grouping: grouping, stamps: stamps, cachedAt: readStart}
			c.mu.Unlock()
			return grouping, nil
		}
	}
	c.mu.Lock()
	c.links = nil
	c.mu.Unlock()
	return grouping, nil
}

func linkGroupingStamps(root, linksDir string) ([]fileStamp, bool) {
	stamps := make([]fileStamp, 0, 8)
	for _, p := range []string{root, filepath.Join(root, "recordings"), linksDir} {
		st, ok := stampPath(p)
		if !ok || st.absent {
			return nil, false
		}
		stamps = append(stamps, st)
	}
	entries, err := os.ReadDir(linksDir)
	if err != nil || len(entries) > links.ScanMax {
		return nil, false
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		st, ok := stampPath(filepath.Join(linksDir, e.Name()))
		if !ok {
			return nil, false
		}
		stamps = append(stamps, st)
	}
	return stamps, true
}

func sameListRecording(a, b listRecording) bool {
	if a.Reason != b.Reason || a.Key != b.Key || a.ID != b.ID || a.Metadata != b.Metadata || a.Status != b.Status || a.StatusSource != b.StatusSource || a.Suppression != b.Suppression || a.Holder != b.Holder || a.Diagnostic != b.Diagnostic || a.Storage != b.Storage || a.Role != b.Role || a.Parent != b.Parent {
		return false
	}
	if (a.Target == nil) != (b.Target == nil) {
		return false
	}
	return a.Target == nil || *a.Target == *b.Target
}

func sameListReport(a, b listReport) bool {
	if a.Snapshot != b.Snapshot || a.Coverage != b.Coverage || a.HolderChecks != b.HolderChecks || a.After != b.After || a.NextAfter != b.NextAfter || a.MoreObserved != b.MoreObserved || a.TargetsObserved != b.TargetsObserved || a.UnexpectedEntries != b.UnexpectedEntries || len(a.Items) != len(b.Items) {
		return false
	}
	for i := range a.Items {
		if !sameListRecording(a.Items[i], b.Items[i]) {
			return false
		}
	}
	return true
}

func (c *listCache) cachedOutputSize(report listReport) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastOutputSize > 0 && sameListReport(c.lastReport, report) {
		return c.lastOutputSize, true
	}
	return 0, false
}

func (c *listCache) rememberOutputSize(report listReport, size int) {
	items := make([]listRecording, len(report.Items))
	for i, r := range report.Items {
		items[i] = cloneListRecording(r)
	}
	report.Items = items
	c.mu.Lock()
	c.lastReport = report
	c.lastOutputSize = size
	c.mu.Unlock()
}
