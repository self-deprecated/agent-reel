package visualstore

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/self-deprecated/agent-reel/internal/castexport"
	"github.com/self-deprecated/agent-reel/internal/visualtime"
)

// withoutRowTable runs fn with every row reference resolved from the store.
func withoutRowTable(fn func()) {
	defer func(limit int64) { verifyRowHashLimit = limit }(verifyRowHashLimit)
	verifyRowHashLimit = 0
	fn()
}

// contents dumps every record of a store except the times and paths in meta.
func contents(t *testing.T, dir string) string {
	t.Helper()
	db := raw(t, dir)
	defer db.Close()
	var out strings.Builder
	for _, table := range []string{"segments", "rows", "screens", "view_blocks", "events", "fidelity", "progress", "completion"} {
		rows, err := db.Query(`SELECT * FROM "` + table + `" ORDER BY 1`)
		mustV11(t, err)
		columns, err := rows.Columns()
		mustV11(t, err)
		values := make([]any, len(columns))
		into := make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		for rows.Next() {
			mustV11(t, rows.Scan(into...))
			fmt.Fprintf(&out, "%s %x\n", table, values)
		}
		mustV11(t, errors.Join(rows.Err(), rows.Close()))
	}
	return out.String()
}

// salvageStore salvages src into dst, and requires a salvage without a row
// table to give the identical report and the identical destination.
func salvageStore(t *testing.T, src, dst string) (SalvageReport, error) {
	t.Helper()
	out, err := Salvage(context.Background(), src, dst, DefaultLimits())
	withoutRowTable(func() {
		plain := filepath.Join(t.TempDir(), "plain")
		slow, slowErr := Salvage(context.Background(), src, plain, DefaultLimits())
		slow.Destination = out.Destination
		if fmt.Sprint(err) != fmt.Sprint(slowErr) || !reflect.DeepEqual(out, slow) {
			t.Fatalf("row table changed the salvage of %s:\n with    %+v (%v)\n without %+v (%v)", src, out, err, slow, slowErr)
		}
		if out.Created && contents(t, dst) != contents(t, plain) {
			t.Fatalf("row table changed what the salvage of %s copied", src)
		}
	})
	return out, err
}

// tableProbe counts the row references a verifier resolves from the store, and
// runs beforeScreens between the row pass and the screen pass.
type tableProbe struct {
	contentStore
	lookups       int
	beforeScreens func()
}

func (p *tableProbe) rowHash(ctx context.Context, tx *sql.Tx, id int64) (int, []byte, error) {
	p.lookups++
	return p.contentStore.rowHash(ctx, tx, id)
}

func (p *tableProbe) screenPage(ctx context.Context, tx *sql.Tx, after int64, limit int) ([]contentScreen, error) {
	if p.beforeScreens != nil {
		p.beforeScreens()
		p.beforeScreens = nil
	}
	return p.contentStore.screenPage(ctx, tx, after, limit)
}

func probeVerify(t *testing.T, dir string, probe *tableProbe) Report {
	t.Helper()
	r, err := OpenReader(dir)
	mustV11(t, err)
	defer r.Close()
	report := Report{Status: StatusUnverified, Acknowledged: AcknowledgedUnknown, Limits: DefaultLimits()}
	b := &budget{ctx: context.Background(), limits: DefaultLimits()}
	mustV11(t, r.read(context.Background(), func(tx *sql.Tx) error {
		v := newVerifier(b, tx, r.codec, &report)
		probe.contentStore = v.content
		v.content = probe
		return v.run(nil)
	}))
	report.Work, report.DecodedBytes = b.work, b.decoded
	return report
}

// setRowRef points one line of a stored screen at another row id.
func setRowRef(t *testing.T, db *sql.DB, screen, line int, id int64) {
	t.Helper()
	var packed []byte
	mustV11(t, db.QueryRow(`SELECT row_ids FROM screens WHERE id = ?`, screen).Scan(&packed))
	binary.LittleEndian.PutUint64(packed[8*line:], uint64(id))
	damage(t, db, `UPDATE screens SET row_ids = ? WHERE id = ?`, packed, screen)
}

// TestVerifyRowTableDamage covers what can be wrong between rows and the
// screens that reference them. verifyStore and salvageStore compare each
// outcome with the per-reference lookup; the item and reason pinned here are
// what that lookup has always reported. The populated store holds rows 1..5
// and screens 1..4; screen 4 is rows 5, 2, 2, 2.
func TestVerifyRowTableDamage(t *testing.T) {
	for _, c := range []struct {
		name         string
		corrupt      func(t *testing.T, dir string)
		item, reason string
		lookups      bool // some reference must still go to the store
	}{
		{"row missing in the middle", func(t *testing.T, dir string) {
			damage(t, raw(t, dir), `DELETE FROM "rows" WHERE id = 3`)
		}, "screen 2", "screen 2 references missing row 3", true},
		{"row table truncated", func(t *testing.T, dir string) {
			damage(t, raw(t, dir), `DELETE FROM "rows" WHERE id > 3`)
		}, "screen 3", "screen 3 references missing row 4", true},
		{"row table empty", func(t *testing.T, dir string) {
			damage(t, raw(t, dir), `DELETE FROM "rows"`)
		}, "screen 1", "screen 1 references missing row 1", true},
		{"screen table truncated", func(t *testing.T, dir string) {
			damage(t, raw(t, dir), `DELETE FROM screens WHERE id > 2`)
		}, "view block 1", "view 3 references missing screen 3", false},
		{"wrong row hash", func(t *testing.T, dir string) {
			damage(t, raw(t, dir), `UPDATE "rows" SET hash = zeroblob(32) WHERE id = 3`)
		}, "row 3", "row 3 does not match its recorded hash", true},
		{"wrong row width", func(t *testing.T, dir string) {
			damage(t, raw(t, dir), `UPDATE "rows" SET cols = 15 WHERE id = 5`)
		}, "row 5", "", true},
		{"valid row replaced by another valid row", func(t *testing.T, dir string) {
			c, err := newCodec()
			mustV11(t, err)
			defer c.close()
			canonical := castexport.EncodeCells(row(16, "forged"))
			damage(t, raw(t, dir), `UPDATE "rows" SET hash = ?, raw_bytes = ?, payload = ? WHERE id = 5`, rowHash(canonical), len(canonical), c.compress(canonical))
		}, "screen 4", "screen 4 does not match its recorded hash", false},
		{"valid row of another width", func(t *testing.T, dir string) {
			c, err := newCodec()
			mustV11(t, err)
			defer c.close()
			canonical := castexport.EncodeCells(row(17, "four"))
			damage(t, raw(t, dir), `UPDATE "rows" SET hash = ?, cols = 17, raw_bytes = ?, payload = ? WHERE id = 5`, rowHash(canonical), len(canonical), c.compress(canonical))
		}, "screen 4", "screen 4 row 5 holds 17 columns, not 16", false},
		{"two rows exchanged", func(t *testing.T, dir string) {
			db := raw(t, dir)
			_, err := db.Exec(`UPDATE "rows" SET id = 99 WHERE id = 3; UPDATE "rows" SET id = 3 WHERE id = 5; UPDATE "rows" SET id = 5 WHERE id = 99`)
			mustV11(t, err)
			mustV11(t, db.Close())
		}, "screen 2", "screen 2 does not match its recorded hash", false},
		{"reference past the last row", func(t *testing.T, dir string) {
			setRowRef(t, raw(t, dir), 2, 1, 6)
		}, "screen 2", "screen 2 references missing row 6", true},
		{"reference to the largest id", func(t *testing.T, dir string) {
			setRowRef(t, raw(t, dir), 2, 1, math.MaxInt64)
		}, "screen 2", "screen 2 references missing row 9223372036854775807", true},
		{"reference to row zero", func(t *testing.T, dir string) {
			setRowRef(t, raw(t, dir), 2, 1, 0)
		}, "screen 2", "screen 2 references missing row 0", true},
		{"negative reference", func(t *testing.T, dir string) {
			setRowRef(t, raw(t, dir), 2, 1, math.MinInt64)
		}, "screen 2", "screen 2 references missing row -9223372036854775808", true},
		{"sparse ids, every reference valid", func(t *testing.T, dir string) {
			// A sparse store is not damaged while its references resolve.
			db := raw(t, dir)
			_, err := db.Exec(`UPDATE "rows" SET id = 1000000 WHERE id = 5`)
			mustV11(t, err)
			setRowRef(t, db, 4, 0, 1000000)
		}, "", "", true},
		{"sparse ids, stale reference", func(t *testing.T, dir string) {
			damage(t, raw(t, dir), `UPDATE "rows" SET id = 1000000 WHERE id = 5`)
		}, "screen 4", "screen 4 references missing row 5", true},
		{"id below one hides a gap", func(t *testing.T, dir string) {
			// The count still equals the last id, yet row 3 does not exist.
			damage(t, raw(t, dir), `UPDATE "rows" SET id = -7 WHERE id = 3`)
		}, "screen 2", "screen 2 references missing row 3", true},
		{"id below one, referenced", func(t *testing.T, dir string) {
			db := raw(t, dir)
			_, err := db.Exec(`UPDATE "rows" SET id = -7 WHERE id = 5`)
			mustV11(t, err)
			setRowRef(t, db, 4, 0, -7)
		}, "", "", true},
		{"duplicate row id", duplicateRowID, "database", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, _ := populated(t)
			c.corrupt(t, dir)
			rep := verifyStore(t, dir, nil)
			t.Logf("%s at %q: %s", rep.Status, rep.FailedItem, rep.Reason)
			if rep.FailedItem != c.item || (c.reason != "" && rep.Reason != c.reason) || (c.item == "") != (rep.Status == StatusIncomplete) {
				t.Fatalf("status %q item %q reason %q, want item %q reason %q", rep.Status, rep.FailedItem, rep.Reason, c.item, c.reason)
			}
			probe := &tableProbe{}
			probed := probeVerify(t, dir, probe)
			probed.AllocatedBytes = rep.AllocatedBytes
			if !reflect.DeepEqual(probed, rep) {
				t.Fatalf("probed verification differs: %+v, want %+v", probed, rep)
			}
			if c.lookups != (probe.lookups > 0) {
				t.Fatalf("%d row references went to the store, want some: %v", probe.lookups, c.lookups)
			}
			out, err := salvageStore(t, dir, filepath.Join(t.TempDir(), "salvaged"))
			t.Logf("salvage: %s, %d views, %v", out.Status, out.Copied.Views, err)
			if err == nil && out.Copied.Views != rep.Prefix.Views {
				t.Fatalf("salvage copied %d views of a %d-view prefix", out.Copied.Views, rep.Prefix.Views)
			}
		})
	}
}

// TestVerifyRowTableCutDatabase cuts the database file at every page. No
// cut may pass, and the row table must not change the error, the report or the
// salvage.
func TestVerifyRowTableCutDatabase(t *testing.T) {
	whole, _ := populated(t)
	mustV11(t, raw(t, whole).Close()) // Folds the WAL into the database file.
	data, err := os.ReadFile(filepath.Join(whole, DatabaseName))
	mustV11(t, err)
	for size := len(data) - 4096; size >= 0; size -= 4096 {
		dir, _ := populated(t)
		mustV11(t, raw(t, dir).Close())
		mustV11(t, os.Truncate(filepath.Join(dir, DatabaseName), int64(size)))
		rep, err := Verify(context.Background(), dir, nil, DefaultLimits())
		withoutRowTable(func() {
			slow, slowErr := Verify(context.Background(), dir, nil, DefaultLimits())
			if fmt.Sprint(err) != fmt.Sprint(slowErr) || !reflect.DeepEqual(rep, slow) {
				t.Fatalf("cut to %d bytes:\n with    %+v (%v)\n without %+v (%v)", size, rep, err, slow, slowErr)
			}
		})
		if err == nil && rep.Status != StatusDamaged {
			t.Fatalf("cut to %d bytes passed: %+v", size, rep)
		}
		_, _ = salvageStore(t, dir, filepath.Join(t.TempDir(), "salvaged"))
	}
}

// duplicateRowID gives two cells of the rows b-tree the same id by editing the
// page, which no SQL statement can do.
func duplicateRowID(t *testing.T, dir string) {
	t.Helper()
	db := raw(t, dir)
	var root, pageSize int
	mustV11(t, db.QueryRow(`SELECT rootpage FROM sqlite_schema WHERE type = 'table' AND name = 'rows'`).Scan(&root))
	mustV11(t, db.QueryRow(`PRAGMA page_size`).Scan(&pageSize))
	mustV11(t, db.Close())
	f, err := os.OpenFile(filepath.Join(dir, DatabaseName), os.O_RDWR, 0)
	mustV11(t, err)
	defer f.Close()
	page := make([]byte, pageSize)
	offset := int64(root-1) * int64(pageSize)
	_, err = f.ReadAt(page, offset)
	mustV11(t, err)
	if page[0] != 13 || binary.BigEndian.Uint16(page[3:]) != 5 {
		t.Fatalf("rows root is not one leaf of five rows: type %d", page[0])
	}
	cell := page[binary.BigEndian.Uint16(page[8+2*3:]):] // The fourth row.
	_, n := binary.Uvarint([]byte{cell[0] & 0x7f})
	if cell[0]&0x80 != 0 {
		n = 2
	}
	if cell[n] != 4 {
		t.Fatalf("fourth cell holds row %d", cell[n])
	}
	cell[n] = 3
	_, err = f.WriteAt(page, offset)
	mustV11(t, err)
}

// TestVerifyRowTableResolvesReferences pins the point of the table by count: a
// healthy directory store resolves no reference with a query, and one past the
// table's limit resolves all of them that way, with the same report.
func TestVerifyRowTableResolvesReferences(t *testing.T) {
	const views, rows = 300, 8
	dir := manyViews(t, views)
	table := &tableProbe{}
	rep := probeVerify(t, dir, table)
	clean(t, rep, StatusIncomplete)
	if table.lookups != 0 {
		t.Fatalf("%d row references were looked up in the store", table.lookups)
	}
	defer func(limit int64) { verifyRowHashLimit = limit }(verifyRowHashLimit)
	verifyRowHashLimit = rep.Counts.Rows // Exactly at the limit still fits.
	if at := (&tableProbe{}); !reflect.DeepEqual(probeVerify(t, dir, at), rep) || at.lookups != 0 {
		t.Fatalf("a store at the limit made %d lookups", at.lookups)
	}
	verifyRowHashLimit = rep.Counts.Rows - 1
	over := &tableProbe{}
	if slow := probeVerify(t, dir, over); !reflect.DeepEqual(slow, rep) {
		t.Fatalf("the fallback changed the report: %+v, want %+v", slow, rep)
	}
	if over.lookups != views*rows {
		t.Fatalf("the fallback looked up %d of %d references", over.lookups, views*rows)
	}
}

// TestVerifyRowTableLiveWriter commits into the store, and then damages a row
// the table already holds, between the row pass and the screen pass. The
// verification sees the one version it started with; the next one sees the
// change. Both match the per-reference lookup.
func TestVerifyRowTableLiveWriter(t *testing.T) {
	run := func(t *testing.T) (during, after Report) {
		s, dir := create(t)
		begin(t, s, 1)
		record := func(n int64) {
			_, err := s.Record(View{Segment: 1, Point: at(n, visualtime.Time(n*10)), Screen: screen(16, 4, fmt.Sprint("live ", n))})
			mustV11(t, err)
			mustV11(t, s.Commit(visualtime.Cutoff{Segment: 1, Source: at(n, visualtime.Time(n*10)), Presentations: uint64(n)}))
		}
		for n := int64(1); n <= 5; n++ {
			record(n)
		}
		wrote := false
		during = probeVerify(t, dir, &tableProbe{beforeScreens: func() {
			record(6)
			damage(t, raw(t, dir), `UPDATE "rows" SET hash = zeroblob(32) WHERE id = 1`)
			wrote = true
		}})
		if !wrote {
			t.Fatal("the writer never ran")
		}
		return during, probeVerify(t, dir, &tableProbe{})
	}
	during, after := run(t)
	clean(t, during, StatusIncomplete)
	if during.Counts.Views != 5 || during.Prefix.Views != 5 {
		t.Fatalf("verification mixed two versions: %+v", during)
	}
	if after.FailedItem != "row 1" || after.Counts.Views != 6 {
		t.Fatalf("the next verification missed the change: %+v", after)
	}
	withoutRowTable(func() {
		slowDuring, slowAfter := run(t)
		if !reflect.DeepEqual(during, slowDuring) || !reflect.DeepEqual(after, slowAfter) {
			t.Fatalf("row table changed a live verification:\n with    %+v\n         %+v\n without %+v\n         %+v", during, after, slowDuring, slowAfter)
		}
	})
}
