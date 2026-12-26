package reel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/self-deprecated/agent-reel/internal/activitystore"
	"github.com/self-deprecated/agent-reel/internal/seal"
	"github.com/self-deprecated/agent-reel/internal/textindex"
	"github.com/self-deprecated/agent-reel/internal/visualstore"
)

// The text index of a library (course-design memo §1.2, §4): one derived
// SQLite file per sealed recording at <library>/index/<id>.sqlite, keyed by
// the sealed manifest digest. It is a deletable cache: a missing or stale
// file is rebuilt (after a seal, by `areel index`, by `areel search`, or in
// the library UI's background indexer), and nothing reads it as a source of
// truth. Live recordings are not indexed yet (user decision, phase 2).

const libraryIndexDirName = "index"

// Recording index states as reports show them.
const (
	indexFresh       = "fresh"       // an index for the current digest exists
	indexBuilt       = "built"       // built by this request
	indexQueued      = "indexing"    // queued for the background indexer
	indexLive        = "live"        // not sealed: not indexed yet
	indexUnavailable = "unavailable" // the recording or its index could not be read
)

// libraryIndexPath is the index file of recording id.
func libraryIndexPath(root, id string) string {
	return filepath.Join(root, libraryIndexDirName, id+".sqlite")
}

// libraryIndexDir returns <root>/index, creating it 0700 when absent. An
// existing entry must be an owned private directory, never a symlink.
func libraryIndexDir(root string, create bool) (string, error) {
	dir := filepath.Join(root, libraryIndexDirName)
	st, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) && create {
		if err = os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		st, err = os.Lstat(dir)
	}
	if err != nil {
		return "", err
	}
	if !st.IsDir() || st.Mode().Perm() != 0700 || !privateOwner(st) {
		return "", fmt.Errorf("index directory must be an owned 0700 directory: %s", dir)
	}
	if create {
		sweepIndexLeftovers(dir, time.Now().Add(-indexLeftoverAge))
	}
	return dir, nil
}

// indexLeftoverAge is how old an interrupted build's temporary file must be
// before it is swept: far longer than any build, so a running one is safe.
const indexLeftoverAge = time.Hour

// sweepIndexLeftovers removes temporary build files (".ID.sqlite.tmp-*" and
// their journals) older than before, left by an interrupted build. Only
// regular files of that shape are touched; failures are ignored.
func sweepIndexLeftovers(dir string, before time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, ".") || !strings.Contains(name, ".sqlite.tmp-") || !e.Type().IsRegular() {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(before) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// sealedIndexSource is what an index of one sealed recording is keyed to.
type sealedIndexSource struct {
	id       string
	path     string
	digest   string
	sealedAt string
	activity bool
}

// errIndexNotSealed refuses a recording that has no sealed file yet.
var errIndexNotSealed = errors.New("not sealed yet: only sealed recordings are indexed")

// sealedIndexKey locates recording id and reads its sealed envelope (bounded
// metadata only) for the digest.
func sealedIndexKey(ctx context.Context, root, id string) (sealedIndexSource, error) {
	return sealedIndexKeyCached(root, id, newLibraryGuard(ctx), nil)
}

// sealedIndexKeyCached is sealedIndexKey under the caller's guard. keys, when
// set, retains the keys of unchanged sealed files; the recording is located
// again on every call.
func sealedIndexKeyCached(root, id string, g *libraryGuard, keys *sealedCache[sealedIndexSource]) (sealedIndexSource, error) {
	loc, err := libraryLocate(root, id, g)
	if err != nil {
		return sealedIndexSource{}, err
	}
	return locatedIndexKey(id, loc, keys)
}

// locatedIndexKey needs no guard, so several may run at once.
func locatedIndexKey(id string, loc recordingLocation, keys *sealedCache[sealedIndexSource]) (sealedIndexSource, error) {
	if loc.Kind != "sealed" {
		return sealedIndexSource{}, errIndexNotSealed
	}
	return keys.load(id, loc.Path, func() (sealedIndexSource, int, error) {
		src, err := readSealedIndexKey(loc.Path, id)
		return src, len(src.id) + len(src.path) + len(src.digest) + len(src.sealedAt), err
	})
}

func readSealedIndexKey(path, id string) (sealedIndexSource, error) {
	f, err := seal.Open(path)
	if err != nil {
		return sealedIndexSource{}, err
	}
	defer f.Close()
	if f.Manifest.Recording != id {
		return sealedIndexSource{}, fmt.Errorf("sealed recording identity mismatch")
	}
	return sealedIndexSource{id: id, path: path, digest: textindex.DigestHex(f.Digest), sealedAt: f.Manifest.SealedAt, activity: !f.Manifest.Activity.Absent}, nil
}

// buildSealedIndex (re)builds the index of one sealed recording.
func buildSealedIndex(ctx context.Context, root string, src sealedIndexSource) (textindex.Stats, error) {
	if _, err := libraryIndexDir(root, true); err != nil {
		return textindex.Stats{}, err
	}
	visual, err := visualstore.OpenSealed(src.path)
	if err != nil {
		return textindex.Stats{}, err
	}
	defer visual.Close()
	if visual.Identity().Recording != src.id {
		return textindex.Stats{}, fmt.Errorf("sealed visual identity mismatch")
	}
	in := textindex.Source{Recording: src.id, Digest: src.digest, Visual: visual}
	if src.activity {
		activity, err := activitystore.OpenSealed(src.path)
		if err != nil {
			return textindex.Stats{}, err
		}
		defer activity.Close()
		if activity.Identity().Recording != src.id {
			return textindex.Stats{}, fmt.Errorf("sealed activity identity mismatch")
		}
		in.Activity = activity
	}
	return textindex.Build(ctx, in, libraryIndexPath(root, src.id))
}

// indexReport is one recording's index outcome.
type indexReport struct {
	Recording string `json:"recording"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	Views     int64  `json:"views,omitempty"`
	Rows      int64  `json:"rows,omitempty"`
	Activity  int64  `json:"activity,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"`
	// SealedBytes is the size of the sealed file, for comparison.
	SealedBytes int64   `json:"sealedBytes,omitempty"`
	Seconds     float64 `json:"seconds,omitempty"`
}

// ensureRecordingIndex builds recording id's index when it is missing or
// stale (always with force) and reports the outcome.
func ensureRecordingIndex(ctx context.Context, root, id string, force bool) indexReport {
	report := indexReport{Recording: id}
	src, err := sealedIndexKey(ctx, root, id)
	if errors.Is(err, errIndexNotSealed) {
		report.Status, report.Reason = indexLive, err.Error()
		return report
	}
	if err != nil {
		report.Status, report.Reason = indexUnavailable, sealDiagnostic(err)
		return report
	}
	if st, e := os.Stat(src.path); e == nil {
		report.SealedBytes = st.Size()
	}
	status, meta := textindex.Check(libraryIndexPath(root, id), src.digest)
	if status == textindex.StatusFresh && !force {
		report.Status, report.Views, report.Rows, report.Activity = indexFresh, meta.Views, meta.Rows, meta.Activity
		if st, e := os.Stat(libraryIndexPath(root, id)); e == nil {
			report.Bytes = st.Size()
		}
		return report
	}
	stats, err := buildSealedIndex(ctx, root, src)
	if err != nil {
		report.Status, report.Reason = indexUnavailable, sealDiagnostic(err)
		return report
	}
	report.Status, report.Views, report.Rows, report.Activity, report.Bytes, report.Seconds = indexBuilt, stats.Meta.Views, stats.Meta.Rows, stats.Meta.Activity, stats.Bytes, stats.Elapsed.Seconds()
	return report
}

// librarySealedIDs lists the library's sealed recordings, newest seal first
// (ties by ID), each with its index key. Unreadable ones are reported. One
// listing of the root serves every lookup: with a custom seal name each would
// otherwise read the whole directory again.
func librarySealedIDs(ctx context.Context, root string, g *libraryGuard, keys *sealedCache[sealedIndexSource]) (sealed []sealedIndexSource, live []string, failed []indexReport, err error) {
	names, _, _, err := libraryNames(root, g)
	if err != nil {
		return nil, nil, nil, err
	}
	ids := make([]string, 0, len(names))
	for id := range names {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// The guard is not for concurrent use: locate first, then open in parallel.
	locs, srcs, errs := make([]recordingLocation, len(ids)), make([]sealedIndexSource, len(ids)), make([]error, len(ids))
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		locs[i], errs[i] = libraryLocate(root, id, g)
	}
	inParallel(ctx, len(ids), searchWorkers(), func(i int) {
		if errs[i] == nil {
			srcs[i], errs[i] = locatedIndexKey(ids[i], locs[i], keys)
		}
	})
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	for i, id := range ids {
		src, e := srcs[i], errs[i]
		switch {
		case errors.Is(e, errIndexNotSealed):
			live = append(live, id)
		case e != nil:
			failed = append(failed, indexReport{Recording: id, Status: indexUnavailable, Reason: sealDiagnostic(e)})
		default:
			sealed = append(sealed, src)
		}
	}
	sort.SliceStable(sealed, func(i, j int) bool { return sealed[i].sealedAt > sealed[j].sealedAt })
	return sealed, live, failed, nil
}

// searchRecording is one recording's part of a search report.
type searchRecording struct {
	Recording string `json:"recording"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	Hits      int    `json:"hits"`
	// Display labels (never paths) of recordings with hits.
	Session    string     `json:"session,omitempty"`
	Repository string     `json:"repository,omitempty"`
	Workspace  string     `json:"workspace,omitempty"`
	RecordedAt *time.Time `json:"recordedAt,omitempty"`
}

// searchReport is the answer of `areel search --json` and GET /api/search.
// Hits are grouped per recording (newest seal first), each group in first
// appearance order (or by score for a fuzzy query).
type searchReport struct {
	Query      string            `json:"query"`
	Fuzzy      bool              `json:"fuzzy"`
	Limit      int               `json:"limit"`
	Hits       []textindex.Hit   `json:"hits"`
	More       bool              `json:"more"`
	Recordings []searchRecording `json:"recordings"`
	// Pending counts recordings not searched because their index is being
	// built (library UI); search again shortly.
	Pending int `json:"pending"`
}

// indexPolicy decides what a search does with a recording whose index is
// missing or stale: build it now (CLI) or queue it and skip it (library UI).
type indexPolicy func(ctx context.Context, src sealedIndexSource) (status string, err error)

// searchWorkers is how many recordings one search reads at once: few, because a
// library server answers other requests meanwhile and SQLite's allocator is
// shared.
var searchWorkers = func() int { return min(4, runtime.GOMAXPROCS(0)) }

// inParallel calls work for 0..n-1, each once, on up to workers goroutines and
// returns when all are done. Once ctx ends it starts no more.
func inParallel(ctx context.Context, n, workers int, work func(int)) {
	var next atomic.Int64
	var panicked atomic.Pointer[string]
	var wg sync.WaitGroup
	for range min(n, workers) {
		wg.Go(func() {
			defer func() {
				if p := recover(); p != nil {
					text := fmt.Sprintf("%v\n%s", p, debug.Stack())
					panicked.Store(&text)
				}
			}()
			for i := int(next.Add(1)) - 1; i < n && ctx.Err() == nil; i = int(next.Add(1)) - 1 {
				work(i)
			}
		})
	}
	wg.Wait()
	if text := panicked.Load(); text != nil {
		panic(*text) // on the caller's goroutine, where a server recovers it
	}
}

// indexAnswer is what one recording's index answers when limit hits remain.
type indexAnswer struct {
	limit   int
	openErr error // missing, stale or unreadable
	other   bool  // names another recording
	hits    []textindex.Hit
	err     error
}

// askIndex searches for one hit more than limit, to tell whether there are
// more; for none it only opens the index.
func askIndex(ctx context.Context, root string, src sealedIndexSource, q textindex.Query, limit int) indexAnswer {
	a := indexAnswer{limit: limit}
	ix, err := textindex.OpenFresh(libraryIndexPath(root, src.id), src.digest)
	if err != nil {
		a.openErr = err
		return a
	}
	defer ix.Close()
	if a.other = ix.Meta().Recording != src.id; !a.other && limit > 0 {
		q.Limit = min(limit+1, textindex.LimitMax)
		a.hits, a.err = ix.Search(ctx, q)
	}
	return a
}

// searchLibrary searches recording id, or every sealed recording when id is
// empty, under a total hit limit.
func searchLibrary(ctx context.Context, root, id string, q textindex.Query, policy indexPolicy) (searchReport, error) {
	return searchLibraryCached(ctx, root, id, q, policy, nil)
}

// searchLibraryCached is searchLibrary with the index keys a library server
// retains between searches.
func searchLibraryCached(ctx context.Context, root, id string, q textindex.Query, policy indexPolicy, keys *sealedCache[sealedIndexSource]) (searchReport, error) {
	text, err := textindex.NormalizeQuery(q.Text)
	if err != nil {
		return searchReport{}, err
	}
	q.Text = text
	if q.Limit == 0 {
		q.Limit = textindex.LimitDefault
	}
	if q.Limit < 1 || q.Limit > textindex.LimitMax {
		return searchReport{}, fmt.Errorf("search limit must be 1..%d", textindex.LimitMax)
	}
	report := searchReport{Query: text, Fuzzy: q.Fuzzy, Limit: q.Limit, Hits: []textindex.Hit{}, Recordings: []searchRecording{}}
	listing := newLibraryGuard(ctx)
	var sources []sealedIndexSource
	if id != "" {
		src, e := sealedIndexKeyCached(root, id, listing, keys)
		if errors.Is(e, errIndexNotSealed) {
			report.Recordings = append(report.Recordings, searchRecording{Recording: id, Status: indexLive, Reason: e.Error()})
			return report, nil
		}
		if e != nil {
			return searchReport{}, e
		}
		sources = []sealedIndexSource{src}
	} else {
		sealed, live, failed, e := librarySealedIDs(ctx, root, listing, keys)
		if e != nil {
			return searchReport{}, e
		}
		sources = sealed
		for _, l := range live {
			report.Recordings = append(report.Recordings, searchRecording{Recording: l, Status: indexLive})
		}
		for _, f := range failed {
			report.Recordings = append(report.Recordings, searchRecording{Recording: f.Recording, Status: f.Status, Reason: f.Reason})
		}
	}
	var searched []searchRecording
	workers := searchWorkers()
	ahead := make([]indexAnswer, workers*workers) // one worker reads nothing ahead
	for i, src := range sources {
		remaining := q.Limit - len(report.Hits)
		if i%len(ahead) == 0 {
			inParallel(ctx, min(len(ahead), len(sources)-i), workers, func(k int) {
				ahead[k] = askIndex(ctx, root, sources[i+k], q, remaining)
			})
		}
		if err := ctx.Err(); err != nil {
			return searchReport{}, err
		}
		row := searchRecording{Recording: src.id, Status: indexFresh}
		a := ahead[i%len(ahead)]
		// Hits since then lowered the limit. An answer within the new one read
		// the whole index, as a search with that limit does; ask again otherwise.
		if remaining > 0 && remaining < a.limit && (a.err != nil || len(a.hits) > remaining) {
			a = askIndex(ctx, root, src, q, remaining)
		}
		if a.openErr != nil {
			status, perr := policy(ctx, src)
			if perr != nil {
				row.Status, row.Reason = indexUnavailable, sealDiagnostic(perr)
				report.Recordings = append(report.Recordings, row)
				continue
			}
			row.Status = status
			if status != indexBuilt {
				if status == indexQueued {
					report.Pending++
				}
				report.Recordings = append(report.Recordings, row)
				continue
			}
			if a = askIndex(ctx, root, src, q, remaining); a.openErr != nil {
				row.Status, row.Reason = indexUnavailable, sealDiagnostic(a.openErr)
				report.Recordings = append(report.Recordings, row)
				continue
			}
		}
		if a.other {
			row.Status, row.Reason = indexUnavailable, "text index names another recording"
			report.Recordings = append(report.Recordings, row)
			continue
		}
		hits := a.hits
		if remaining <= 0 {
			hits, report.More = nil, true
		} else if a.err != nil {
			return searchReport{}, a.err
		} else if len(hits) > remaining {
			hits, report.More = hits[:remaining], true
		}
		row.Hits = len(hits)
		if len(hits) > 0 {
			g := newLibraryGuard(ctx)
			g.rootEntries, g.sealRegexps = listing.rootEntries, listing.sealRegexps
			if state, _, se := libraryState(root, src.id, g); se == nil {
				v := librarySummary(state)
				if v.Target != nil {
					row.Session = v.Target.Name
				}
				row.Repository, row.Workspace, row.RecordedAt = v.Repository, v.Workspace, v.RecordedAt
			}
		}
		report.Hits = append(report.Hits, hits...)
		searched = append(searched, row)
	}
	report.Recordings = append(searched, report.Recordings...)
	return report, nil
}

// buildNow is the CLI policy: build a missing or stale index synchronously.
func buildNow(root string, progress func(string)) indexPolicy {
	return func(ctx context.Context, src sealedIndexSource) (string, error) {
		if progress != nil {
			progress(src.id)
		}
		if _, err := buildSealedIndex(ctx, root, src); err != nil {
			return "", err
		}
		return indexBuilt, nil
	}
}

// libraryIndexer builds missing or stale indexes for the library UI in one
// background worker at lowered CPU and I/O priority, so a search request
// never waits for a build. At most indexerQueueMax recordings wait.
type libraryIndexer struct {
	root   string
	mu     sync.Mutex
	queued map[string]bool
	// failed remembers the digest whose build failed, so a broken recording
	// is not rebuilt on every search.
	failed map[string]string
	queue  chan sealedIndexSource
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	// keys outlives the searches: each one proves a sealed file unchanged
	// instead of authenticating it again.
	keys *sealedCache[sealedIndexSource]
	// onBuilt runs after each build attempt (tests only).
	onBuilt func(id string, err error)
}

const indexerQueueMax = 256

// Bounds of the index keys one library server retains.
const (
	sealedKeysMax     = libraryEntriesMax
	sealedKeysMaxSize = 8 << 20
)

func newLibraryIndexer(root string) *libraryIndexer {
	ctx, cancel := context.WithCancel(context.Background())
	x := &libraryIndexer{root: root, queued: map[string]bool{}, failed: map[string]string{}, queue: make(chan sealedIndexSource, indexerQueueMax), ctx: ctx, cancel: cancel, done: make(chan struct{}), keys: newSealedCache[sealedIndexSource](sealedKeysMax, sealedKeysMaxSize)}
	go x.run()
	return x
}

func (x *libraryIndexer) run() {
	defer close(x.done)
	// Keep the worker on its own OS thread so the lowered priority stays
	// with it; the thread exits with the goroutine.
	runtime.LockOSThread()
	_ = lowerSealPriority()
	for {
		select {
		case <-x.ctx.Done():
			return
		case src := <-x.queue:
			_, err := buildSealedIndex(x.ctx, x.root, src)
			x.mu.Lock()
			delete(x.queued, src.id)
			if err != nil && x.ctx.Err() == nil {
				x.failed[src.id] = src.digest
			}
			x.mu.Unlock()
			if x.onBuilt != nil {
				x.onBuilt(src.id, err)
			}
		}
	}
}

// policy queues a missing or stale index and reports it as indexing, or as
// unavailable when the queue is full.
func (x *libraryIndexer) policy(_ context.Context, src sealedIndexSource) (string, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.queued[src.id] {
		return indexQueued, nil
	}
	if x.failed[src.id] == src.digest {
		return "", fmt.Errorf("indexing this recording failed; run: areel index %s", src.id)
	}
	select {
	case x.queue <- src:
		x.queued[src.id] = true
		return indexQueued, nil
	default:
		return "", fmt.Errorf("index queue is full")
	}
}

func (x *libraryIndexer) close() {
	x.cancel()
	<-x.done
}
