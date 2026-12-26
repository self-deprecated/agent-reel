package visualstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/self-deprecated/agent-reel/internal/viewblock"
	"github.com/self-deprecated/agent-reel/internal/visualtime"
)

// authenticPair opens a sealed copy twice over writable connections, so a test
// can damage it under an open reader: the second one recomputes every chain.
func authenticPair(t *testing.T, path string) (got, want *Reader, sel Selection) {
	t.Helper()
	open := func() *Reader {
		copied := v11Copy(t, path)
		r, err := OpenSealed(copied)
		mustV11(t, err)
		mustV11(t, r.db.Close())
		r.db, err = sealedDB(copied, true)
		mustV11(t, err)
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	got, want = open(), open()
	want.sealed = false // keeps no block
	sel, err := got.Snapshot(context.Background())
	mustV11(t, err)
	return got, want, sel
}

func authenticFirsts(r *Reader) (firsts []int64) {
	for _, a := range r.authentic {
		firsts = append(firsts, a.block.first)
	}
	return firsts
}

// Random ViewAt and Views calls answer as a reader that recomputes every chain,
// while the caller overwrites the hashes it is given.
func TestAuthenticBlockEqualsRecomputed(t *testing.T) {
	path, _ := v11Seal(t, v11Source(t, []int{700, 500, 900, 300}, 90))
	got, want, sel := authenticPair(t, path)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(5))
	for i := 0; i < 600; i++ {
		segment := 1 + rng.Intn(5)
		var a, b []ViewRecord
		var e1, e2 error
		if rng.Intn(2) == 0 {
			when := visualtime.Time(rng.Intn(9500))
			x, err := want.ViewAt(ctx, sel, segment, when)
			y, err2 := got.ViewAt(ctx, sel, segment, when)
			a, b, e1, e2 = []ViewRecord{x}, []ViewRecord{y}, err, err2
		} else {
			from, n := rng.Int63n(sel.ViewSeq+2), 1+rng.Intn(1200)
			a, e1 = want.Views(ctx, sel, segment, from, n)
			b, e2 = got.Views(ctx, sel, segment, from, n)
		}
		if !errors.Is(e2, e1) || !reflect.DeepEqual(a, b) {
			t.Fatalf("call %d in segment %d differs: %v, want %v", i, segment, e2, e1)
		}
		for _, v := range b {
			clear(v.ScreenHash)
		}
		if len(got.authentic) > authenticBlocks || len(want.authentic) != 0 {
			t.Fatalf("%d and %d blocks kept", len(got.authentic), len(want.authentic))
		}
	}
}

// The win itself: a history request checks its first block, then reads its
// window's. Neither is computed again while both are kept, and a live store
// keeps none. A block larger than the sealer writes is not kept.
func TestAuthenticBlockReuse(t *testing.T) {
	dir := v11Source(t, []int{300, 300, 300}, 30)
	path, _ := v11Seal(t, dir)
	r, err := OpenSealed(path)
	mustV11(t, err)
	defer r.Close()
	ctx := context.Background()
	sel, err := r.Snapshot(ctx)
	mustV11(t, err)
	request := func(r *Reader, segment int) {
		t.Helper()
		_, err := r.Views(ctx, sel, 1, 1, 1)
		mustV11(t, err)
		_, err = r.Views(ctx, sel, segment, int64(segment-1)*300+20, 50)
		mustV11(t, err)
	}
	request(r, 3)
	kept := slices.Clone(r.authentic)
	for range 5 {
		request(r, 3)
	}
	if len(kept) != 2 || !slices.Contains(kept, r.authentic[0]) || !slices.Contains(kept, r.authentic[1]) {
		t.Fatalf("blocks %v were computed again", authenticFirsts(r))
	}
	request(r, 2)
	if firsts := authenticFirsts(r); !slices.Equal(firsts, []int64{301, 1}) {
		t.Fatalf("kept %v", firsts)
	}
	if r.cachedViews != nil {
		t.Fatal("the payload expansion is kept beside the records")
	}
	r.keepAuthentic(storedViewBlock{first: 5}, nil, nil, make([]ViewRecord, SealBlockViews+1))
	if firsts := authenticFirsts(r); !slices.Equal(firsts, []int64{301, 1}) {
		t.Fatalf("an oversized block was kept: %v", firsts)
	}
	live, _ := reader(t, dir)
	request(live, 3)
	if live.authentic != nil {
		t.Fatal("a live store keeps blocks")
	}
}

// Whatever a chain is computed from goes bad under a warm reader, it answers
// at once with the error of a reader that recomputes every chain.
func TestAuthenticBlockDamage(t *testing.T) {
	path, _ := v11Seal(t, v11Source(t, []int{300, 300, 300}, 30))
	exec := func(query string) func(*testing.T, *sql.DB) {
		return func(t *testing.T, db *sql.DB) {
			_, err := db.Exec(query)
			mustV11(t, err)
		}
	}
	head := func(offset int, value byte) func(*testing.T, *sql.DB) {
		return func(t *testing.T, db *sql.DB) {
			var b []byte
			mustV11(t, db.QueryRow("SELECT heads FROM screen_heads WHERE first_id=1").Scan(&b))
			b[len(b)-36+offset] ^= value // the last screen
			_, err := db.Exec("UPDATE screen_heads SET heads=? WHERE first_id=1", b)
			mustV11(t, err)
		}
	}
	for name, damage := range map[string]func(*testing.T, *sql.DB){
		"payload": func(t *testing.T, db *sql.DB) {
			damageView(t, db, 400, func(v *viewblock.View) { v.CursorCol = (v.CursorCol + 1) % 16 })
		},
		"undecodable":      exec("UPDATE view_blocks SET payload=x'00' WHERE first_seq=301"),
		"first line":       exec("UPDATE view_blocks SET first_line=first_line+1 WHERE first_seq=301"),
		"first time":       exec("UPDATE view_blocks SET first_at_ns=first_at_ns+1 WHERE first_seq=301"),
		"own chain":        exec("UPDATE view_blocks SET last_chain=zeroblob(32) WHERE first_seq=301"),
		"short chain":      exec("UPDATE view_blocks SET last_chain=x'01' WHERE first_seq=301"),
		"preceding chain":  exec("UPDATE view_blocks SET last_chain=zeroblob(32) WHERE first_seq=1"),
		"preceding gone":   exec("DELETE FROM view_blocks WHERE first_seq=1"),
		"head hash":        head(0, 1),
		"head width":       head(32, 1),
		"head bad":         head(33, 0x80),
		"heads gone":       exec("DELETE FROM screen_heads"),
		"payload and head": func(t *testing.T, db *sql.DB) { exec("UPDATE view_blocks SET payload=x'00'")(t, db); head(0, 1)(t, db) },
	} {
		t.Run(name, func(t *testing.T) {
			// The chain covers a screen's hash; Screen checks a plausible width.
			accepted := name == "head width"
			got, want, sel := authenticPair(t, path)
			ctx := context.Background()
			for range 2 {
				for _, r := range []*Reader{got, want} {
					_, err := r.Views(ctx, sel, 2, 301, 300)
					mustV11(t, err)
				}
			}
			if len(got.authentic) == 0 {
				t.Fatal("no block is warm")
			}
			for _, r := range []*Reader{got, want} {
				damage(t, r.db)
				r.content.(*chunkContent).cache[2] = nil // as after eviction
			}
			for range 2 {
				a, e1 := want.Views(ctx, sel, 2, 301, 300)
				b, e2 := got.Views(ctx, sel, 2, 301, 300)
				if (e1 == nil) != accepted || fmt.Sprint(e1) != fmt.Sprint(e2) || !reflect.DeepEqual(a, b) {
					t.Fatalf("Views: %v, want %v", e2, e1)
				}
				x, e1 := want.ViewAt(ctx, sel, 2, 2000)
				y, e2 := got.ViewAt(ctx, sel, 2, 2000)
				if (e1 == nil) != accepted || fmt.Sprint(e1) != fmt.Sprint(e2) || !reflect.DeepEqual(x, y) {
					t.Fatalf("ViewAt: %v, want %v", e2, e1)
				}
			}
		})
	}
}

// Concurrent callers share kept blocks but not the hashes they are given (run
// with -race).
func TestAuthenticBlockConcurrent(t *testing.T) {
	path, _ := v11Seal(t, v11Source(t, []int{200, 200, 200, 200}, 30))
	got, want, sel := authenticPair(t, path)
	ctx := context.Background()
	all := map[int][]ViewRecord{}
	for segment := 1; segment <= 4; segment++ {
		views, err := want.Views(ctx, sel, segment, 1, MaxPage)
		mustV11(t, err)
		all[segment] = views
	}
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(worker)))
			for range 60 {
				segment := 1 + rng.Intn(4)
				views, err := got.Views(ctx, sel, segment, 1, MaxPage)
				if err != nil || !reflect.DeepEqual(views, all[segment]) {
					t.Errorf("segment %d differs (%v)", segment, err)
					return
				}
				for _, v := range views {
					clear(v.ScreenHash)
				}
			}
		}()
	}
	wg.Wait()
}
