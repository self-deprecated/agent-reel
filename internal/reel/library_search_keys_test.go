//go:build linux || darwin

package reel

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/self-deprecated/agent-reel/internal/activitystore"
	"github.com/self-deprecated/agent-reel/internal/seal"
	"github.com/self-deprecated/agent-reel/internal/textindex"
	"github.com/self-deprecated/agent-reel/internal/visualstore"
)

// searchKeysLibrary is a library of n indexed sealed recordings (without their
// source directories) named by template, its server handler, and another valid
// seal of the first recording. The key cache sees the files as older than the
// grace.
func searchKeysLibrary(t testing.TB, n int, template string) (h *libraryHandler, ids, paths []string, resealed []byte) {
	t.Helper()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	root, e := os.MkdirTemp("", "ar-sk-")
	must(e)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	store, e := OpenStore(root)
	must(e)
	ctx := withSealName(context.Background(), template)
	for i := range n {
		state, path := feedSealFixture(t, store, listTarget(fmt.Sprintf("search-%d", i)))
		source := filepath.Join(store.Root, "recordings", state.ID)
		if i == 0 {
			again := filepath.Join(store.Root, "again")
			opts := seal.Options{Limits: visualstore.DefaultLimits(), ActivityLimits: activitystore.DefaultLimits(), Sealer: "tset"}
			_, e = seal.Seal(ctx, seal.Source{RecordingDir: source}, seal.Destination{Path: again}, opts)
			must(e)
			resealed, e = os.ReadFile(again)
			must(errors.Join(e, os.Remove(again)))
		}
		must(os.RemoveAll(source))
		name, e := renderSealName(template, state)
		must(e)
		named := filepath.Join(store.Root, name+".areel")
		must(os.Rename(path, named))
		if r := ensureRecordingIndex(ctx, store.Root, state.ID, false); r.Status != indexBuilt {
			t.Fatalf("index %+v", r)
		}
		ids, paths = append(ids, state.ID), append(paths, named)
	}
	h, e = newLibraryHandler(store.Root, "127.0.0.1:43210", template)
	must(e)
	t.Cleanup(h.close)
	keys := h.libraryIndexerFor().keys
	wallNow := keys.wallNow
	keys.wallNow = func() time.Time { return wallNow().Add(10 * time.Second) }
	return h, ids, paths, resealed
}

// neverBuild leaves a missing or stale index as it is, so two searches of one
// library see the same one.
func neverBuild(context.Context, sealedIndexSource) (string, error) { return indexQueued, nil }

// Whatever happens to a sealed file between two searches, a search with
// retained keys answers what one that opens every file answers, and opens only
// the files that changed. With alone, the first search after a change is of the
// changed recording only.
func TestSearchRetainsSealedKeys(t *testing.T) {
	for _, tt := range []struct {
		name, template string
		alone          bool
	}{
		{"library", "{id}", false},
		{"custom name", "work-{id}-reel", false},
		{"one recording", "{id}", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const n = 4
			h, ids, paths, resealed := searchKeysLibrary(t, n, tt.template)
			ctx := withSealName(context.Background(), tt.template)
			keys := h.indexer.keys
			random := rand.New(rand.NewSource(1))
			texts := []string{"sealed", "SEAL", "e", "le", "zq", "seeled", "nothing like this"}
			// search compares random queries and returns the status of the
			// first recording ("" when absent). The first one opens reads files.
			search := func(step string, alone bool, reads int64) string {
				t.Helper()
				before, status := keys.misses.Load(), ""
				for i := range 6 {
					q := textindex.Query{Text: texts[random.Intn(len(texts))], Fuzzy: random.Intn(3) == 0, Limit: 1 + random.Intn(2*n)}
					id := ""
					if i == 0 && alone {
						id = ids[0]
					} else if i > 1 && random.Intn(3) == 0 {
						id = ids[random.Intn(n)]
					}
					got, ge := searchLibraryCached(ctx, h.root, id, q, neverBuild, keys)
					want, we := searchLibrary(ctx, h.root, id, q, neverBuild)
					if fmt.Sprint(ge) != fmt.Sprint(we) || !reflect.DeepEqual(got, want) {
						t.Fatalf("%s: %+v in %q differs:\n%+v %v\n%+v %v", step, q, id, got, ge, want, we)
					}
					if i == 0 {
						if opened := keys.misses.Load() - before; opened != reads {
							t.Fatalf("%s: opened %d sealed files, want %d", step, opened, reads)
						}
					}
					if i == 1 {
						for _, r := range got.Recordings {
							if r.Recording == ids[0] {
								status = r.Status
							}
						}
					}
				}
				return status
			}
			if status := search("first", false, n); status != indexFresh {
				t.Fatal("fixture", status)
			}
			before := keys.misses.Load()
			search("unchanged", tt.alone, 0)
			if keys.misses.Load() != before {
				t.Fatal("an unchanged library was opened again")
			}

			raw, e := os.ReadFile(paths[0])
			if e != nil {
				t.Fatal(e)
			}
			if len(raw) != len(resealed) {
				t.Fatalf("fixture: %d and %d bytes", len(raw), len(resealed))
			}
			aside := filepath.Join(h.root, "aside")
			replace := func(raw []byte) error {
				return errors.Join(os.WriteFile(aside, raw, 0600), os.Rename(aside, paths[0]))
			}
			for _, step := range []struct {
				name, status string
				reads        int64
				change       func() error
			}{
				{"replaced by a new seal", indexQueued, 1, func() error { return replace(resealed) }},
				{"replaced by the old seal", indexFresh, 1, func() error { return replace(raw) }},
				{"rewritten in place with its size and mtime kept", indexQueued, 1, func() error {
					st, e := os.Lstat(paths[0])
					if e != nil {
						return e
					}
					return errors.Join(os.WriteFile(paths[0], resealed, 0600), os.Chtimes(paths[0], st.ModTime(), st.ModTime()))
				}},
				{"rewritten back", indexFresh, 1, func() error { return os.WriteFile(paths[0], raw, 0600) }},
				{"unsafe mode", indexUnavailable, 1, func() error { return os.Chmod(paths[0], 0644) }},
				{"mode restored", indexFresh, 1, func() error { return os.Chmod(paths[0], 0600) }},
				{"-journal sibling", indexUnavailable, 1, func() error { return os.WriteFile(paths[0]+"-journal", nil, 0600) }},
				{"-journal sibling removed", indexFresh, 1, func() error { return os.Remove(paths[0] + "-journal") }},
				{"-wal sibling", indexUnavailable, 1, func() error { return os.WriteFile(paths[0]+"-wal", nil, 0600) }},
				{"-wal sibling removed", indexFresh, 1, func() error { return os.Remove(paths[0] + "-wal") }},
				{"-shm sibling", indexUnavailable, 1, func() error { return os.WriteFile(paths[0]+"-shm", nil, 0600) }},
				{"-shm sibling removed", indexFresh, 1, func() error { return os.Remove(paths[0] + "-shm") }},
				{"another recording's file", indexUnavailable, 1, func() error {
					other, e := os.ReadFile(paths[1])
					return errors.Join(e, replace(other))
				}},
				{"truncated", indexUnavailable, 1, func() error { return os.Truncate(paths[0], int64(len(raw)/2)) }},
				{"deleted", "", 0, func() error { return os.Remove(paths[0]) }},
				{"source only", indexLive, 0, func() error { return os.Mkdir(filepath.Join(h.root, "recordings", ids[0]), 0700) }},
				{"sealed between two searches", indexFresh, 1, func() error { return replace(raw) }},
				{"source removed", indexFresh, 0, func() error { return os.Remove(filepath.Join(h.root, "recordings", ids[0])) }},
				{"index corrupt", indexQueued, 0, func() error { return os.WriteFile(libraryIndexPath(h.root, ids[0]), []byte("not SQLite"), 0600) }},
				{"index missing", indexQueued, 0, func() error { return os.Remove(libraryIndexPath(h.root, ids[0])) }},
			} {
				// The change must land on a later clock tick than the last one.
				time.Sleep(20 * time.Millisecond)
				if e := step.change(); e != nil {
					t.Fatal(step.name, e)
				}
				if status := search(step.name, tt.alone, step.reads); status != step.status {
					t.Fatalf("%s: status %q, want %q", step.name, status, step.status)
				}
			}
		})
	}
}

// Files younger than the grace are opened by every search: a write in the same
// clock tick could leave their stamps unchanged.
func TestSearchOpensYoungSealedFiles(t *testing.T) {
	h, ids, _, _ := searchKeysLibrary(t, 1, "{id}")
	keys := h.indexer.keys
	st, e := os.Lstat(filepath.Join(h.root, ids[0]+".areel"))
	if e != nil {
		t.Fatal(e)
	}
	ctime, ok := fileCtime(st)
	if !ok {
		t.Fatal("no ctime")
	}
	keys.wallNow = func() time.Time { return ctime.Add(time.Second) }
	for want := int64(1); want <= 3; want++ {
		if _, e := searchLibraryCached(context.Background(), h.root, "", textindex.Query{Text: "sealed"}, neverBuild, keys); e != nil || keys.misses.Load() != want {
			t.Fatalf("search %d opened %d files: %v", want, keys.misses.Load(), e)
		}
	}
}

// A sealed file renamed to another name its template matches is located, and
// opened, there.
func TestSearchFollowsRenamedSealedFile(t *testing.T) {
	const template = "{date}-{id}"
	h, ids, paths, _ := searchKeysLibrary(t, 2, template)
	keys := h.indexer.keys
	ctx := withSealName(context.Background(), template)
	path := func() string {
		t.Helper()
		sealed, _, failed, e := librarySealedIDs(ctx, h.root, newLibraryGuard(ctx), keys)
		if e != nil || len(sealed) != 2 || len(failed) != 0 {
			t.Fatalf("%+v %+v %v", sealed, failed, e)
		}
		if sealed[0].id == ids[0] {
			return sealed[0].path
		}
		return sealed[1].path
	}
	if got := path(); got != paths[0] || path() != got || keys.misses.Load() != 2 {
		t.Fatalf("%s, %d files opened", got, keys.misses.Load())
	}
	renamed := filepath.Join(h.root, "2001-02-03-"+ids[0]+".areel")
	if e := os.Rename(paths[0], renamed); e != nil {
		t.Fatal(e)
	}
	if got := path(); got != renamed || keys.misses.Load() != 3 {
		t.Fatalf("%s, %d files opened", got, keys.misses.Load())
	}
}

// The cache must see the wall clock step back, as file times do. Times with a
// monotonic reading would compare by that one and hide the step. A clock set
// back does not prolong a key's life either.
func TestSearchKeysFollowTheWallClock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.areel")
	if e := os.WriteFile(path, nil, 0600); e != nil {
		t.Fatal(e)
	}
	c := newSealedCache[string](1, 1<<20) // with the production clocks
	c.grace = 0
	load := func(reads int64) {
		t.Helper()
		if _, e := c.load("a", path, func() (string, int, error) { return "", 0, nil }); e != nil || c.misses.Load() != reads {
			t.Fatalf("%d reads, want %d: %v", c.misses.Load(), reads, e)
		}
	}
	load(1)
	load(1)
	entry, ok := c.entries["a"]
	if !ok {
		t.Fatal("not retained")
	}
	// Round(0) strips a monotonic reading, which == compares.
	for name, at := range map[string]time.Time{"clock": c.wallNow(), "cachedAt": entry.cachedAt, "expires": entry.expires} {
		if at != at.Round(0) {
			t.Errorf("%s carries a monotonic reading: %v", name, at)
		}
	}
	running := c.running
	c.wallNow = func() time.Time { return entry.cachedAt }
	c.running = func() time.Duration { return running() + sealedAgeMax }
	load(2)
}

// Neither a key read while its file changed nor one too large is retained, and
// a full cache evicts by bytes.
func TestSearchKeysRetention(t *testing.T) {
	dir := t.TempDir()
	c := newSealedCache[string](8, 3*sealedEntryBytes)
	c.wallNow = func() time.Time { return time.Now().Add(10 * time.Second) }
	load := func(id string, size int, during func(path string) error) {
		t.Helper()
		path := filepath.Join(dir, id)
		if e := os.WriteFile(path, nil, 0600); e != nil {
			t.Fatal(e)
		}
		if _, e := c.load(id, path, func() (string, int, error) { return id, size, during(path) }); e != nil {
			t.Fatal(e)
		}
	}
	still := func(string) error { return nil }
	load("changed", 0, func(path string) error { return os.Truncate(path, 1) })
	load("sibling", 0, func(path string) error { return os.WriteFile(path+"-wal", nil, 0600) })
	load("oversized", 3*sealedEntryBytes, still)
	if len(c.entries) != 0 || c.bytes != 0 {
		t.Fatalf("retained %d entries, %d bytes", len(c.entries), c.bytes)
	}
	for _, id := range []string{"a", "b", "c", "d"} {
		load(id, sealedEntryBytes/4, still)
		held := 0
		for _, entry := range c.entries {
			held += entry.size
		}
		if _, ok := c.entries[id]; !ok || c.bytes != held || held > c.maxBytes {
			t.Fatalf("%s: retained %t, %d bytes accounted, %d held", id, ok, c.bytes, held)
		}
	}
	if len(c.entries) != 2 {
		t.Fatalf("%d entries fit", len(c.entries))
	}
}

// Several clients typing at once share the keys, also when these do not all
// fit; once retained, no search opens a sealed file for its key.
func TestSearchAPIRetainsKeysAcrossClients(t *testing.T) {
	const n, clients, searches = 4, 4, 5
	h, _, _, _ := searchKeysLibrary(t, n, "work-{id}-reel")
	keys := h.indexer.keys
	target := "/api/search?" + url.Values{"q": {"sealed"}}.Encode()
	want := libraryRequest(h, target, nil)
	if want.Code != 200 || keys.misses.Load() != n {
		t.Fatalf("first search: %d, %d files opened", want.Code, keys.misses.Load())
	}
	typing := func() {
		t.Helper()
		var wg sync.WaitGroup
		for range clients {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range searches {
					if w := libraryRequest(h, target, nil); w.Code != 200 || w.Body.String() != want.Body.String() {
						t.Errorf("%d %s", w.Code, w.Body)
					}
				}
			}()
		}
		wg.Wait()
	}
	typing()
	if keys.misses.Load() != n || keys.hits.Load() != n*clients*searches {
		t.Fatalf("%d files opened, %d keys reused", keys.misses.Load(), keys.hits.Load())
	}
	clear(keys.entries)
	keys.bytes, keys.maxEntries = 0, n/2
	typing()
	held := 0
	for _, entry := range keys.entries {
		held += entry.size
	}
	if len(keys.entries) != n/2 || keys.bytes != held {
		t.Fatalf("%d keys, %d bytes accounted, %d held", len(keys.entries), keys.bytes, held)
	}
}

// With a custom seal name every lookup matches against the root's names; one
// listing serves them all.
func TestLibrarySealedIDsListsOnce(t *testing.T) {
	const n = 4
	h, _, _, _ := searchKeysLibrary(t, n, "work-{id}-reel")
	g := newLibraryGuard(withSealName(context.Background(), "work-{id}-reel"))
	sealed, live, failed, e := librarySealedIDs(context.Background(), h.root, g, nil)
	if e != nil || len(sealed) != n || len(live)+len(failed) != 0 {
		t.Fatalf("%+v %+v %+v %v", sealed, live, failed, e)
	}
	// The guard counts one step per directory listed: recordings and the root.
	if len(g.locations) != n || !g.usedRootScan || g.budget.work != 2 {
		t.Fatalf("%d lookups under the guard, %d directories listed", len(g.locations), g.budget.work)
	}
}

// BenchmarkLibrarySearch is one library-wide search without a hit.
func BenchmarkLibrarySearch(b *testing.B) {
	h, _, _, _ := searchKeysLibrary(b, 32, "{id}")
	b.ResetTimer()
	for range b.N {
		if w := libraryRequest(h, "/api/search?q=nothing", nil); w.Code != 200 {
			b.Fatal(w.Code)
		}
	}
}
