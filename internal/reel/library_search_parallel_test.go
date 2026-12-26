//go:build linux || darwin

package reel

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/self-deprecated/agent-reel/internal/activitystore"
	"github.com/self-deprecated/agent-reel/internal/seal"
	"github.com/self-deprecated/agent-reel/internal/textindex"
	"github.com/self-deprecated/agent-reel/internal/visualstore"
)

// withSearchWorkers makes searches read n recordings at once.
func withSearchWorkers(t *testing.T, n int) {
	t.Helper()
	old := searchWorkers
	searchWorkers = func() int { return n }
	t.Cleanup(func() { searchWorkers = old })
}

// parallelLibrary is a library of indexed sealed recordings, oldest first, each
// with that many rows "needle K of I".
func parallelLibrary(t *testing.T, random *rand.Rand, rows ...int) (root string, ids []string) {
	t.Helper()
	root = shortTestDir(t)
	if e := os.Chmod(root, 0700); e != nil {
		t.Fatal(e)
	}
	opts := seal.Options{Limits: visualstore.DefaultLimits(), ActivityLimits: activitystore.DefaultLimits(), Sealer: "test"}
	for i, n := range rows {
		id := fmt.Sprintf("%016x%016x", random.Uint64(), random.Uint64())
		g := addVisualGUI(t, root, State{ID: id, Target: fakeTarget("parallel-" + id[:8]), Status: "stopped", Suppressed: true})
		g.begin(1, 80, 24)
		lines := []string{fmt.Sprintf("recording %d", i)}
		for k := range n {
			lines = append(lines, fmt.Sprintf("needle %d of %d", k, i))
		}
		g.view(0, visualGUIText("$ start"))
		g.view(float64(1+random.Intn(5)), visualGUIText(lines...))
		g.completeAt(10)
		g.acknowledge()
		g.saveState()
		g.closeWriter()
		if _, e := seal.Seal(context.Background(), seal.Source{RecordingDir: g.dir}, seal.Destination{Path: filepath.Join(root, id+".areel")}, opts); e != nil {
			t.Fatal(e)
		}
		if e := os.RemoveAll(g.dir); e != nil {
			t.Fatal(e)
		}
		if r := ensureRecordingIndex(context.Background(), root, id, false); r.Status != indexBuilt {
			t.Fatalf("index %+v", r)
		}
		ids = append(ids, id)
	}
	return root, ids
}

func parallelSQL(t *testing.T, path, query string) {
	t.Helper()
	db, e := sql.Open("sqlite", path)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(query); e != nil {
		t.Fatal(e)
	}
	if e = db.Close(); e != nil {
		t.Fatal(e)
	}
}

// Searches that read several recordings at once answer what one after another
// does: hits, order, counts, reasons and the first error, whatever is wrong
// with some of the files, and wherever the hit limit falls.
func TestSearchInParallelMatchesOneByOne(t *testing.T) {
	damage := []func(t *testing.T, sealed, index string){
		func(t *testing.T, sealed, _ string) { parallelDamage(t, os.Truncate(sealed, 5000)) },
		func(t *testing.T, sealed, _ string) { parallelDamage(t, os.Chmod(sealed, 0644)) },
		func(t *testing.T, sealed, _ string) { parallelDamage(t, os.WriteFile(sealed+"-wal", nil, 0600)) },
		func(t *testing.T, sealed, _ string) {
			parallelSQL(t, sealed, "UPDATE source_files SET data=CAST('{}' AS BLOB) WHERE name='launch.json'")
		},
		func(t *testing.T, sealed, _ string) { parallelSQL(t, sealed, "DELETE FROM meta WHERE key='sealer'") },
		func(t *testing.T, sealed, _ string) { parallelDamage(t, os.Remove(sealed)) },
		func(t *testing.T, _, index string) { parallelDamage(t, os.Remove(index)) },
		func(t *testing.T, _, index string) { parallelDamage(t, os.WriteFile(index, []byte("no index"), 0600)) },
		func(t *testing.T, _, index string) {
			parallelSQL(t, index, "UPDATE meta SET value='00' WHERE key='digest'")
		},
		func(t *testing.T, _, index string) {
			parallelSQL(t, index, "UPDATE meta SET value='"+strings.Repeat("0", 32)+"' WHERE key='recording'")
		},
	}
	failed, limited := 0, 0
	for seed := range 6 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			random := rand.New(rand.NewSource(int64(seed)))
			rows := make([]int, 1+random.Intn(20))
			for i := range rows {
				rows[i] = random.Intn(9)
			}
			root, ids := parallelLibrary(t, random, rows...)
			for _, id := range ids {
				sealed, index := filepath.Join(root, id+".areel"), libraryIndexPath(root, id)
				switch n := random.Intn(6); {
				case n == 0:
					damage[random.Intn(len(damage))](t, sealed, index)
				case n == 1 && seed%3 == 0: // opens, but fails the search that reads it
					parallelSQL(t, index, fmt.Sprintf("UPDATE occ_block SET raw_bytes=%d", 1<<30+random.Intn(1000)))
				}
			}
			for range 12 {
				q := textindex.Query{Text: []string{"needle", "recording", "of", "of 1", "absent text", "neddle"}[random.Intn(6)], Fuzzy: random.Intn(4) == 0, Limit: 1 + random.Intn(30)}
				search := func(workers int) (searchReport, []string, error) {
					withSearchWorkers(t, workers)
					var asked []string
					report, e := searchLibrary(context.Background(), root, "", q, func(_ context.Context, src sealedIndexSource) (string, error) {
						asked = append(asked, src.id) // a race when called concurrently
						if src.id[0] < '8' {
							return "", errors.New("no index for " + src.id)
						}
						return indexQueued, nil
					})
					return report, asked, e
				}
				want, wantAsked, we := search(1)
				for _, workers := range []int{2, 4} {
					got, asked, e := search(workers)
					if fmt.Sprint(e) != fmt.Sprint(we) || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(asked, wantAsked) {
						t.Fatalf("%d workers, %+v:\n%+v %v %v\none by one:\n%+v %v %v", workers, q, got, asked, e, want, wantAsked, we)
					}
				}
				if we != nil {
					failed++
				}
				if want.More {
					limited++
				}
			}
		})
	}
	if failed == 0 || limited == 0 {
		t.Fatalf("%d searches failed, %d reached the limit", failed, limited)
	}
}

// A search that ran ahead with too high a limit is not believed when it fails:
// the right limit is reached before the broken block.
func TestSearchAheadKeepsTheLimit(t *testing.T) {
	root, ids := parallelLibrary(t, rand.New(rand.NewSource(3)), 4, 3)
	parallelSQL(t, libraryIndexPath(root, ids[0]), "INSERT INTO text_block SELECT id+1000,kind,first_doc+1000,count,raw_bytes,payload FROM text_block; INSERT INTO occ_block SELECT id+1000,1<<40,payload FROM occ_block")
	for _, workers := range []int{1, 4} {
		withSearchWorkers(t, workers)
		// Two letters have no trigram, so the search reads block after block.
		report, e := searchLibrary(context.Background(), root, "", textindex.Query{Text: "of", Limit: 5}, neverBuild)
		if e != nil || len(report.Hits) != 5 || !report.More || report.Recordings[0].Hits != 3 || report.Recordings[1].Hits != 2 {
			t.Fatalf("%d workers: %+v %v", workers, report, e)
		}
		if _, e = searchLibrary(context.Background(), root, "", textindex.Query{Text: "of", Limit: 9}, neverBuild); e == nil {
			t.Fatalf("%d workers: the broken block was not read", workers)
		}
	}
}

func parallelDamage(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}

// Missing indexes are built one at a time, newest seal first, and found then.
func TestSearchBuildsOneAtATime(t *testing.T) {
	root, ids := parallelLibrary(t, rand.New(rand.NewSource(1)), 1, 2, 3, 4, 5, 6, 7, 8, 1)
	withSearchWorkers(t, 4)
	want, e := searchLibrary(context.Background(), root, "", textindex.Query{Text: "recording"}, neverBuild)
	if e != nil || len(want.Hits) != len(ids) {
		t.Fatalf("%+v %v", want, e)
	}
	for _, id := range ids {
		if e := os.Remove(libraryIndexPath(root, id)); e != nil {
			t.Fatal(e)
		}
	}
	var running atomic.Int32
	var built []string
	build := buildNow(root, nil)
	got, e := searchLibrary(context.Background(), root, "", textindex.Query{Text: "recording"}, func(ctx context.Context, src sealedIndexSource) (string, error) {
		if running.Add(1) != 1 {
			t.Error("two builds at once")
		}
		defer running.Add(-1)
		built = append(built, src.id)
		return build(ctx, src)
	})
	if e != nil || !reflect.DeepEqual(got.Hits, want.Hits) || len(built) != len(ids) {
		t.Fatalf("%+v %v, built %d", got, e, len(built))
	}
	for i, r := range got.Recordings {
		if r.Recording != built[i] || r.Status != indexBuilt {
			t.Fatalf("%d: %+v, built %s", i, r, built[i])
		}
	}
}

// A request that goes away ends its search: nothing more is built or read.
func TestSearchInParallelStops(t *testing.T) {
	root, ids := parallelLibrary(t, rand.New(rand.NewSource(2)), 1, 1, 1, 1, 1, 1)
	withSearchWorkers(t, 4)
	for _, id := range ids {
		if e := os.Remove(libraryIndexPath(root, id)); e != nil {
			t.Fatal(e)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	asked := 0
	report, e := searchLibrary(ctx, root, "", textindex.Query{Text: "recording"}, func(context.Context, sealedIndexSource) (string, error) {
		asked++
		cancel()
		return indexQueued, nil
	})
	if !errors.Is(e, context.Canceled) || asked != 1 || len(report.Recordings) != 0 {
		t.Fatalf("%+v %v after %d", report, e, asked)
	}
	if _, _, _, e = librarySealedIDs(ctx, root, newLibraryGuard(context.Background()), nil); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
}

func TestInParallel(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ n, workers int }{{0, 4}, {1, 4}, {3, 4}, {100, 1}, {100, 4}} {
		calls := make([]atomic.Int32, tc.n)
		var running, most atomic.Int32
		inParallel(ctx, tc.n, tc.workers, func(i int) {
			if now := running.Add(1); now > most.Load() {
				most.Store(now)
			}
			calls[i].Add(1)
			running.Add(-1)
		})
		for i := range calls {
			if calls[i].Load() != 1 {
				t.Fatalf("%+v: item %d ran %d times", tc, i, calls[i].Load())
			}
		}
		if int(most.Load()) > tc.workers || running.Load() != 0 {
			t.Fatalf("%+v: %d at once, %d left", tc, most.Load(), running.Load())
		}
	}
	// All four must meet, or this waits: the work really overlaps.
	var met atomic.Int32
	all := make(chan struct{})
	inParallel(ctx, 4, 4, func(int) {
		if met.Add(1) == 4 {
			close(all)
		}
		select {
		case <-all:
		case <-time.After(20 * time.Second):
			t.Error("work does not overlap")
		}
	})
	stopped, cancel := context.WithCancel(ctx)
	var ran atomic.Int32
	inParallel(stopped, 1000, 4, func(int) { ran.Add(1); cancel() })
	if ran.Load() > 4 {
		t.Fatalf("%d items ran after the end", ran.Load())
	}
	defer func() {
		if p := recover(); p == nil || !strings.Contains(fmt.Sprint(p), "broken item") {
			t.Fatalf("recovered %v", p)
		}
	}()
	inParallel(ctx, 9, 4, func(i int) {
		if i == 5 {
			panic("broken item")
		}
	})
	t.Fatal("the panic was lost")
}
