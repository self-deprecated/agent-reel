package visualstore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sync"
	"testing"

	"github.com/self-deprecated/agent-reel/internal/castexport"
	"github.com/self-deprecated/agent-reel/internal/visualtime"
)

// verifiedSource records screens as terminals change them: a line edited in
// place, a line scrolled in, a whole new page, a row shown twice, a resize.
func verifiedSource(t *testing.T, views int) string {
	t.Helper()
	s, dir := create(t)
	rng := rand.New(rand.NewSource(1))
	begin(t, s, 1)
	cols, lines := 24, make([]string, 8)
	fresh := func() string { return fmt.Sprintf("line %d", rng.Intn(1<<30)) }
	for i := 1; i <= views; i++ {
		switch n := rng.Intn(100); {
		case n < 60:
			lines[len(lines)-1] = fmt.Sprintf("spinner %d", rng.Intn(10))
		case n < 85:
			lines = append(append([]string(nil), lines[1:]...), fresh())
		case n < 92:
			for y := range lines {
				lines[y] = fresh()
			}
		case n < 97:
			lines[rng.Intn(len(lines))] = lines[rng.Intn(len(lines))]
		default:
			cols, lines = 20+rng.Intn(3)*4, append([]string(nil), lines[:4]...)
			for len(lines) < 6+rng.Intn(4) {
				lines = append(lines, fresh())
			}
		}
		scr := screen(cols, len(lines), lines...)
		scr.Cursor.Col = i % 16
		_, err := s.Record(View{Segment: 1, Point: at(int64(i), visualtime.Time(i*10)), Screen: scr})
		mustV11(t, err)
	}
	mustV11(t, s.Complete(visualtime.Cutoff{Segment: 1, Source: at(int64(views+1), visualtime.Time((views+1)*10)), Presentations: uint64(views), SourceComplete: true}))
	mustV11(t, s.Close())
	return dir
}

// verifiedOpen opens a sealed file with a row budget; limit 0 reads every row
// again for every screen.
func verifiedOpen(t *testing.T, path string, limit int) (*Reader, Selection) {
	t.Helper()
	r, err := OpenSealed(path)
	mustV11(t, err)
	t.Cleanup(func() { _ = r.Close() })
	r.verified = nil
	if limit > 0 {
		r.verified = newVerifiedRows(limit)
	}
	sel, err := r.Snapshot(context.Background())
	mustV11(t, err)
	return r, sel
}

func verifiedScreens(t *testing.T, r *Reader) int64 {
	t.Helper()
	var n int64
	mustV11(t, r.db.QueryRow("SELECT MAX(last_id) FROM screen_heads").Scan(&n))
	return n
}

// scribble overwrites every cell a caller was given.
func scribble(s castexport.Screen) {
	for _, cells := range s.Cells {
		for i := range cells {
			cells[i] = castexport.Cell{Char: 'X', Width: 1, Attrs: castexport.AttrBold}
		}
	}
}

// verifiedCharge recomputes what the kept rows cost, both generations.
func verifiedCharge(v *verifiedRows) int {
	n := 0
	for _, rows := range []map[int64]verifiedRow{v.young, v.old} {
		for _, row := range rows {
			n += cap(row.cells)*cellBytes + verifiedRowOverhead
		}
	}
	return n
}

// Random Screen, ViewAt and Views calls answer as a reader that keeps no rows,
// at budgets that evict never, often and always, while the caller overwrites
// every screen it is given.
func TestVerifiedRowsEqualUncached(t *testing.T) {
	path, _ := v11Seal(t, verifiedSource(t, 600))
	ctx := context.Background()
	for _, limit := range []int{verifiedRowBytes, 32 << 10, 1} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			want, sel := verifiedOpen(t, path, 0)
			got, _ := verifiedOpen(t, path, limit)
			screens := verifiedScreens(t, want)
			rng := rand.New(rand.NewSource(int64(limit)))
			id := int64(1)
			for i := 0; i < 1500; i++ {
				switch rng.Intn(6) {
				case 0:
					when := visualtime.Time(rng.Intn(6100))
					a, e1 := want.ViewAt(ctx, sel, 1, when)
					b, e2 := got.ViewAt(ctx, sel, 1, when)
					if !reflect.DeepEqual(a, b) || !errors.Is(e2, e1) {
						t.Fatalf("view at %d: %+v (%v), want %+v (%v)", when, b, e2, a, e1)
					}
					if e1 == nil {
						id = a.ScreenID
					}
				case 1:
					from, n := 1+rng.Int63n(sel.ViewSeq), 1+rng.Intn(300)
					a, e1 := want.Views(ctx, sel, 1, from, n)
					b, e2 := got.Views(ctx, sel, 1, from, n)
					mustV11(t, e1)
					mustV11(t, e2)
					if !reflect.DeepEqual(a, b) {
						t.Fatalf("views from %d differ", from)
					}
				case 2:
					id = 1 + rng.Int63n(screens)
				default: // the next screen of a walk
					id = id%screens + 1
				}
				a, e1 := want.Screen(ctx, sel, id)
				b, e2 := got.Screen(ctx, sel, id)
				mustV11(t, e1)
				mustV11(t, e2)
				if !reflect.DeepEqual(a, b) {
					t.Fatalf("screen %d differs", id)
				}
				scribble(b)
				if n := verifiedCharge(got.verified); limit > 1 && n > limit {
					t.Fatalf("%d bytes kept, budget %d", n, limit)
				}
			}
		})
	}
}

// The win itself, as a count: a walk reads each row at most twice (once to note
// it, once to keep it), and a live store never keeps one.
func TestVerifiedRowsReadCounts(t *testing.T) {
	dir := verifiedSource(t, 600)
	path, sum := v11Seal(t, dir)
	walk := func(r *Reader, sel Selection) (reads int64) {
		r.onRowRead = func(int64) { reads++ }
		for id := int64(1); id <= sum.Counts.Screens; id++ {
			_, err := r.Screen(context.Background(), sel, id)
			mustV11(t, err)
		}
		return reads
	}
	sealed, sel := verifiedOpen(t, path, verifiedRowBytes)
	plain, _ := verifiedOpen(t, path, 0)
	kept, all := walk(sealed, sel), walk(plain, sel)
	if kept > 2*sum.Counts.Rows || kept >= all/2 {
		t.Fatalf("walk read %d rows, %d without the cache, %d distinct", kept, all, sum.Counts.Rows)
	}
	live, lsel := reader(t, dir)
	if live.verified != nil {
		t.Fatal("a live store keeps rows")
	}
	if first, second := walk(live, lsel), walk(live, lsel); first != all || second != all {
		t.Fatalf("live store read %d then %d rows, want %d", first, second, all)
	}
	opened, err := OpenSealed(path)
	mustV11(t, err)
	defer opened.Close()
	if opened.verified == nil || opened.verified.limit != verifiedRowBytes {
		t.Fatal("OpenSealed keeps no verified rows")
	}
}

// A damaged file fails the same screens with the same errors as without the
// cache, in order and again after every good row was kept.
func TestVerifiedRowsCorruptFile(t *testing.T) {
	original, sum := v11Seal(t, verifiedSource(t, 300))
	rewrite := func(t *testing.T, db *sql.DB, table string, fn func([]byte) []byte) {
		t.Helper()
		var raw int64
		var payload []byte
		mustV11(t, db.QueryRow("SELECT raw_bytes,payload FROM "+table+" WHERE first_id=1").Scan(&raw, &payload))
		d, err := newChunkDecoder()
		mustV11(t, err)
		defer d.Close()
		b, err := chunkInflate(d, payload, raw)
		mustV11(t, err)
		b = fn(b)
		_, err = db.Exec("UPDATE "+table+" SET payload=?,raw_bytes=? WHERE first_id=1", append([]byte{0}, b...), len(b))
		mustV11(t, err)
	}
	rows := func(fn func([]contentRow)) func(*testing.T, *sql.DB) {
		return func(t *testing.T, db *sql.DB) {
			rewrite(t, db, "row_chunks", func(raw []byte) []byte {
				rs, err := decodeChunkRows(raw, int(sum.Counts.Rows))
				mustV11(t, err)
				fn(rs)
				var b []byte
				for _, r := range rs {
					b = appendChunkRow(b, r.cols, r.payload)
				}
				return b
			})
		}
	}
	mid := sum.Counts.Rows / 2
	for name, damage := range map[string]func(*testing.T, *sql.DB){
		"substituted": rows(func(rs []contentRow) { rs[mid].payload = rs[0].payload }),
		"undecodable": rows(func(rs []contentRow) { rs[mid].payload = rs[mid].payload[:9] }),
		"width":       rows(func(rs []contentRow) { rs[mid].cols++ }),
		// Rows that are all kept and good, under the wrong screen.
		"screen rows": func(t *testing.T, db *sql.DB) {
			rewrite(t, db, "screen_chunks", func(raw []byte) []byte {
				rs, err := decodeChunkScreens(raw, int(sum.Counts.Screens))
				mustV11(t, err)
				var b []byte
				for i, r := range rs {
					ids, err := decodeRowIDs(r.packed, r.rows)
					mustV11(t, err)
					if i == len(rs)/2 {
						ids[0], ids[1] = ids[1], ids[0]
					}
					b = appendChunkScreen(b, r.cols, r.rows, ids)
				}
				return b
			})
		},
		// A kept row that is good, but not of this screen's width.
		"screen width": func(t *testing.T, db *sql.DB) {
			rewrite(t, db, "screen_chunks", func(raw []byte) []byte {
				rs, err := decodeChunkScreens(raw, int(sum.Counts.Screens))
				mustV11(t, err)
				first, err := decodeRowIDs(rs[0].packed, rs[0].rows)
				mustV11(t, err)
				var b []byte
				done := false
				for _, r := range rs {
					ids, err := decodeRowIDs(r.packed, r.rows)
					mustV11(t, err)
					if !done && r.cols != rs[0].cols {
						ids[0], done = first[0], true
					}
					b = appendChunkScreen(b, r.cols, r.rows, ids)
				}
				return b
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := v11Copy(t, original)
			db := v11Raw(t, path)
			damage(t, db)
			mustV11(t, db.Close())
			want, sel := verifiedOpen(t, path, 0)
			got, _ := verifiedOpen(t, path, verifiedRowBytes)
			failed := 0
			for pass := 0; pass < 3; pass++ {
				for id := int64(1); id <= sum.Counts.Screens; id++ {
					a, e1 := want.Screen(context.Background(), sel, id)
					b, e2 := got.Screen(context.Background(), sel, id)
					if fmt.Sprint(e1) != fmt.Sprint(e2) || !reflect.DeepEqual(a, b) {
						t.Fatalf("pass %d screen %d: %v, want %v", pass, id, e2, e1)
					}
					if e1 != nil {
						failed++
					}
				}
			}
			if failed == 0 {
				t.Fatal("no screen shows the damage")
			}
		})
	}
}

// A row is checked when it enters and again after it was evicted: bytes that go
// bad in between are refused, and never kept.
func TestVerifiedRowsRecheckAfterEviction(t *testing.T) {
	path, _ := v11Seal(t, verifiedSource(t, 100))
	r, sel := verifiedOpen(t, path, verifiedRowBytes)
	ctx := context.Background()
	var good castexport.Screen
	for range 3 {
		var err error
		good, err = r.Screen(ctx, sel, 1)
		mustV11(t, err)
	}
	chunk := r.content.(*chunkContent).cache[0][0]
	ids, err := r.ScreenRowIDs(ctx, sel, []int64{1})
	mustV11(t, err)
	bad := ids[1][0]
	payload := bytes.Clone(chunk.rows[bad-chunk.first].payload)
	payload[3] ^= 1
	chunk.rows[bad-chunk.first].payload = payload
	again, err := r.Screen(ctx, sel, 1)
	mustV11(t, err)
	if !reflect.DeepEqual(good, again) {
		t.Fatal("a kept row changed")
	}
	r.verified = newVerifiedRows(verifiedRowBytes)
	want := fmt.Sprintf("visual store row %d does not match its recorded hash", bad)
	for range 3 {
		if _, err := r.Screen(ctx, sel, 1); err == nil || err.Error() != want {
			t.Fatalf("after eviction: %v, want %s", err, want)
		}
		if _, ok := r.verified.get(bad); ok {
			t.Fatal("a damaged row was kept")
		}
	}
}

// Concurrent callers of one reader overwrite their screens without disturbing
// each other (run with -race).
func TestVerifiedRowsConcurrent(t *testing.T) {
	path, sum := v11Seal(t, verifiedSource(t, 200))
	ctx := context.Background()
	plain, sel := verifiedOpen(t, path, 0)
	want := make([]castexport.Screen, sum.Counts.Screens+1)
	for id := int64(1); id <= sum.Counts.Screens; id++ {
		var err error
		want[id], err = plain.Screen(ctx, sel, id)
		mustV11(t, err)
	}
	r, _ := verifiedOpen(t, path, 32<<10)
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(worker)))
			for range 150 {
				id := 1 + rng.Int63n(sum.Counts.Screens)
				got, err := r.Screen(ctx, sel, id)
				if err != nil || !reflect.DeepEqual(got, want[id]) {
					t.Errorf("screen %d differs (%v)", id, err)
					return
				}
				scribble(got)
			}
		}()
	}
	wg.Wait()
}
