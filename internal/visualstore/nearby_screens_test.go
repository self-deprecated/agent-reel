package visualstore

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	"github.com/self-deprecated/agent-reel/internal/visualtime"
)

// While a live store grows, NearbyScreens answers as Screen does, whatever the
// caller does to the cells, and reads fewer rows; the Reader keeps none.
func TestNearbyScreensLiveStore(t *testing.T) {
	s, dir := create(t)
	begin(t, s, 1)
	rng := rand.New(rand.NewSource(3))
	lines, line := make([]string, 4), 0
	var r *Reader
	reads := 0
	ctx := context.Background()
	for round := 0; round < 20; round++ {
		for range 40 {
			line++
			if rng.Intn(4) == 0 {
				lines = append(append([]string(nil), lines[1:]...), fmt.Sprint("line ", rng.Intn(1<<30)))
			} else {
				lines[3] = fmt.Sprint("spin ", rng.Intn(10))
			}
			scr := screen(16, 4, lines...)
			scr.Cursor.Col = line % 16
			_, err := s.Record(View{Segment: 1, Point: at(int64(line), visualtime.Time(line*10)), Screen: scr})
			mustV11(t, err)
		}
		mustV11(t, s.Commit(visualtime.Cutoff{Segment: 1, Source: at(int64(line), visualtime.Time(line*10)), Presentations: uint64(line)}))
		if r == nil {
			r, _ = reader(t, dir)
			r.onRowRead = func(int64) { reads++ }
		}
		sel, err := r.Snapshot(ctx)
		mustV11(t, err)
		views, err := r.Views(ctx, sel, 1, 1+rng.Int63n(sel.ViewSeq), 100)
		mustV11(t, err)
		near := r.NearbyScreens()
		nearby, plain := 0, 0
		for _, v := range views {
			reads = 0
			want, err := r.Screen(ctx, sel, v.ScreenID)
			mustV11(t, err)
			plain += reads
			reads = 0
			got, err := near(ctx, sel, v.ScreenID)
			mustV11(t, err)
			nearby += reads
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("screen %d differs", v.ScreenID)
			}
			scribble(got)
		}
		if len(views) == 100 && nearby > plain/2 {
			t.Fatalf("read %d rows, %d without the cache", nearby, plain)
		}
		if r.verified != nil {
			t.Fatal("the reader of a live store keeps rows")
		}
	}
	mustV11(t, s.Close())
}

// Damage a live store had before the work started is refused exactly as Screen
// refuses it. Damage done to a row during the work is refused by the next one,
// and what the first still shows is the row that was checked.
func TestNearbyScreensDamage(t *testing.T) {
	dir := verifiedSource(t, 200)
	r, sel := reader(t, dir)
	db := raw(t, dir)
	ctx := context.Background()
	near := r.NearbyScreens()
	good, err := r.Screen(ctx, sel, 1)
	mustV11(t, err)
	for range 2 {
		_, err = near(ctx, sel, 1)
		mustV11(t, err)
	}
	ids, err := r.ScreenRowIDs(ctx, sel, []int64{1})
	mustV11(t, err)
	bad := ids[1][len(ids[1])-1]
	var payload []byte
	mustV11(t, db.QueryRow(`SELECT payload FROM "rows" WHERE id=(SELECT MAX(id) FROM "rows")`).Scan(&payload))
	_, err = db.Exec(`UPDATE "rows" SET payload=? WHERE id=?`, payload, bad)
	mustV11(t, err)
	got, err := near(ctx, sel, 1)
	mustV11(t, err)
	if !reflect.DeepEqual(got, good) {
		t.Fatal("a checked row changed")
	}
	failed := 0
	near = r.NearbyScreens()
	for pass := 0; pass < 3; pass++ {
		for id := int64(1); id <= 60; id++ {
			a, e1 := r.Screen(ctx, sel, id)
			b, e2 := near(ctx, sel, id)
			if fmt.Sprint(e1) != fmt.Sprint(e2) || !reflect.DeepEqual(a, b) {
				t.Fatalf("screen %d: %v, want %v", id, e2, e1)
			}
			if e1 != nil {
				failed++
			}
		}
	}
	if failed == 0 {
		t.Fatal("no screen shows the damage")
	}
	// Good rows in the wrong order are refused by the screen's own hash.
	near = r.NearbyScreens()
	last := sel.ViewSeq
	views, err := r.Views(ctx, sel, 1, last, 1)
	mustV11(t, err)
	id := views[0].ScreenID
	for range 2 {
		_, err = near(ctx, sel, id)
		mustV11(t, err)
	}
	var packed []byte
	var rows int
	mustV11(t, db.QueryRow(`SELECT rows, row_ids FROM screens WHERE id=?`, id).Scan(&rows, &packed))
	order, err := decodeRowIDs(packed, rows)
	mustV11(t, err)
	for i := range order {
		if order[i] != order[0] {
			order[0], order[i] = order[i], order[0]
			break
		}
	}
	if swapped := encodeRowIDs(order); bytes.Equal(swapped, packed) {
		t.Fatal("fixture screen has one row")
	} else if _, err = db.Exec(`UPDATE screens SET row_ids=? WHERE id=?`, swapped, id); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("visual store screen %d does not match its recorded hash", id)
	if _, err = near(ctx, sel, id); err == nil || err.Error() != want {
		t.Fatalf("reordered rows: %v, want %s", err, want)
	}
}
