package reel

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/self-deprecated/agent-reel/internal/seal"
)

// slowLatest is the rule latestRecording must keep: the full reader's latest
// start, the first of ids among equals.
func slowLatest(root string, ids []string, tpl string) string {
	store := &Store{Root: root, SealName: tpl}
	best, bestAt := "", time.Time{}
	for _, id := range ids {
		v, e := store.read(id)
		if e != nil {
			continue
		}
		if at := recordingStarted(v); best == "" || at.After(bestAt) {
			best, bestAt = id, at
		}
	}
	return best
}

// latestAgrees checks `latest` against slowLatest and returns the answer.
func latestAgrees(t *testing.T, root, tpl string) string {
	t.Helper()
	ids, e := recordingIDs(root, tpl)
	if e != nil {
		t.Fatal(e)
	}
	want := slowLatest(root, ids, tpl)
	got, e := resolveREC(root, recLatest, nil, tpl)
	if got != want || (e == nil) != (want != "") || (e != nil && e.Error() != "no recordings in "+root) {
		t.Fatalf("latest %q (%v), full reads %q", got, e, want)
	}
	return got
}

// sealedTemplate seals one recording that latestClone copies.
func sealedTemplate(t *testing.T) (State, string) {
	t.Helper()
	store := testStore(t)
	t.Cleanup(func() { _ = os.RemoveAll(store.Root) })
	return feedSealFixture(t, store, listTarget("template"))
}

// latestClone writes a sealed copy of the template as recording id, started at
// start, that the full reader accepts.
func latestClone(t *testing.T, template State, from, to, id string, start time.Time) {
	t.Helper()
	b, e := os.ReadFile(from)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(to, b, 0600); e != nil {
		t.Fatal(e)
	}
	state := template
	state.ID = id
	end := start.Add(time.Second)
	state.Segments = []Segment{template.Segments[0]}
	state.Segments[0].Started, state.Segments[0].Ended = start, &end
	state.Events = []Event{{ID: id + ":1", Kind: "start", At: start, Segment: 1}}
	raw, e := json.Marshal(state)
	if e != nil {
		t.Fatal(e)
	}
	latestEdit(t, to, func(db *sql.DB) error {
		var old []byte
		var manifest string
		if e := db.QueryRow("SELECT data FROM source_files WHERE name='state.json'").Scan(&old); e != nil {
			return e
		}
		if e := db.QueryRow("SELECT manifest FROM seal").Scan(&manifest); e != nil {
			return e
		}
		sum := func(b []byte) string { s := sha256.Sum256(b); return base64.StdEncoding.EncodeToString(s[:]) }
		manifest = strings.ReplaceAll(strings.Replace(manifest, sum(old), sum(raw), 1), template.ID, id)
		digest := sha256.Sum256([]byte(manifest))
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{"UPDATE source_files SET data=? WHERE name='state.json'", []any{raw}},
			{"UPDATE meta SET value=? WHERE key='recording'", []any{id}},
			{"UPDATE seal SET manifest=?,digest=?", []any{manifest, digest[:]}},
		} {
			if _, e := db.Exec(q.sql, q.args...); e != nil {
				return e
			}
		}
		return nil
	})
}

func latestEdit(t *testing.T, path string, edit func(*sql.DB) error) {
	t.Helper()
	db, e := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(OFF)&_pragma=synchronous(OFF)")
	if e != nil {
		t.Fatal(e)
	}
	db.SetMaxOpenConns(1)
	if e = edit(db); e != nil {
		t.Fatal(e)
	}
	if e = db.Close(); e != nil {
		t.Fatal(e)
	}
}

// latestDamage are the ways a sealed file can disagree with its ranking. Each
// leaves a file the full reader refuses.
var latestDamage = map[string]func(t *testing.T, path string){
	"wal header":   latestBytes(func(b []byte) []byte { b[18], b[19] = 2, 2; return b }),
	"user version": latestBytes(func(b []byte) []byte { b[60]++; return b }),
	"application":  latestBytes(func(b []byte) []byte { b[68]++; return b }),
	"truncated":    latestBytes(func(b []byte) []byte { return b[:len(b)/2] }),
	"schema page":  latestBytes(func(b []byte) []byte { clear(b[100:4096]); return b }),
	"meta page":    latestBytes(func(b []byte) []byte { clear(b[4096:8192]); return b }),
	"empty":        latestBytes(func([]byte) []byte { return nil }),
	"text":         latestBytes(func([]byte) []byte { return []byte("not a database") }),
	"mode": func(t *testing.T, path string) {
		if e := os.Chmod(path, 0644); e != nil {
			t.Fatal(e)
		}
	},
	"wal sibling": func(t *testing.T, path string) {
		if e := os.WriteFile(path+"-wal", nil, 0600); e != nil {
			t.Fatal(e)
		}
	},
	"stale digest": latestSQL("UPDATE source_files SET data=CAST(replace(CAST(data AS TEXT),'\"20','\"29') AS BLOB) WHERE name='state.json'"),
	"identity":     latestSQL("UPDATE meta SET value='" + strings.Repeat("0", 32) + "' WHERE key='recording'"),
	"launch":       latestSQL("UPDATE source_files SET data=CAST('{}' AS BLOB) WHERE name='launch.json'"),
	"extra table":  latestSQL("CREATE TABLE other(x)"),
	// A view must not be queried: this one never ends.
	"endless view": latestSQL("DROP TABLE seal; CREATE VIEW seal AS WITH RECURSIVE r(id) AS (SELECT 2 UNION ALL SELECT id+1 FROM r) SELECT id,'' AS manifest,x'' AS digest FROM r"),
}

func latestBytes(edit func([]byte) []byte) func(*testing.T, string) {
	return func(t *testing.T, path string) {
		b, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(path, edit(b), 0600); e != nil {
			t.Fatal(e)
		}
	}
}
func latestSQL(query string) func(*testing.T, string) {
	return func(t *testing.T, path string) {
		latestEdit(t, path, func(db *sql.DB) error { _, e := db.Exec(query); return e })
	}
}

func latestName(root, tpl, id string) string {
	return filepath.Join(root, strings.NewReplacer("{target}", "work", "{id}", id).Replace(tpl)+".areel")
}

// Every kind of damage to the newest file moves `latest` to the next one, as
// full reads would, although its mtime claims it is newest.
func TestLatestSkipsDamagedNewest(t *testing.T) {
	template, from := sealedTemplate(t)
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for name, hurt := range latestDamage {
		t.Run(name, func(t *testing.T) {
			root := latestLibrary(t)
			for i := range 3 {
				latestClone(t, template, from, latestName(root, "{id}", fmt.Sprintf("%032x", i)), fmt.Sprintf("%032x", i), base.Add(time.Duration(i)*time.Hour))
			}
			newest := fmt.Sprintf("%032x", 2)
			if got := latestAgrees(t, root, "{id}"); got != newest {
				t.Fatalf("latest %s before damage", got)
			}
			path := latestName(root, "{id}", newest)
			hurt(t, path)
			future := time.Now().Add(time.Hour)
			if e := os.Chtimes(path, future, future); e != nil {
				t.Fatal(e)
			}
			if got := latestAgrees(t, root, "{id}"); got != fmt.Sprintf("%032x", 1) {
				t.Fatalf("latest %s after damage", got)
			}
		})
	}
}

func latestLibrary(t *testing.T) string {
	t.Helper()
	root := shortTestDir(t)
	if e := os.Chmod(root, 0700); e != nil {
		t.Fatal(e)
	}
	if _, e := OpenStore(root); e != nil {
		t.Fatal(e)
	}
	return root
}

// Randomised libraries: sealed files, damaged ones, directories in every state,
// both at once, equal and missing starts, random mtimes and seal names.
func TestLatestAgreesWithFullReads(t *testing.T) {
	template, from := sealedTemplate(t)
	kinds := make([]string, 0, len(latestDamage))
	for name := range latestDamage {
		kinds = append(kinds, name)
	}
	sort.Strings(kinds) // a seed always makes the same library
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	answers := map[string]int{}
	for seed := range 40 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rnd := rand.New(rand.NewSource(int64(seed)))
			tpl := []string{"{id}", "{target}-{id}"}[seed%2]
			root := latestLibrary(t)
			store := &Store{Root: root, SealName: tpl}
			for range rnd.Intn(12) {
				id := fmt.Sprintf("%016x%016x", rnd.Uint64(), rnd.Uint64())
				start := base.Add(time.Duration(rnd.Intn(4)) * time.Hour) // often equal
				shape := rnd.Intn(5)
				if shape > 0 {
					path := latestName(root, tpl, id)
					latestClone(t, template, from, path, id, start)
					if shape == 1 {
						latestDamage[kinds[rnd.Intn(len(kinds))]](t, path)
					}
					at := base.Add(time.Duration(rnd.Intn(1000)) * time.Hour)
					if e := os.Chtimes(path, at, at); e != nil {
						t.Fatal(e)
					}
				}
				if shape == 0 || shape == 2 { // 2: beside its sealed file
					recordingFixture(t, store, id, start.Add(time.Duration(rnd.Intn(3)-1)*time.Hour))
					v := State{ID: id, Target: fakeTarget("i"), Status: []string{"recording", "paused", "interrupted", "failed", "stopped"}[rnd.Intn(5)], Segments: []Segment{}, Events: []Event{}}
					if rnd.Intn(2) == 0 { // never started, or only an event tells when
						if rnd.Intn(2) == 0 {
							v.Events = []Event{{ID: id + ":1", Kind: "start", At: start}}
						}
						if e := store.save(v); e != nil {
							t.Fatal(e)
						}
					}
				}
			}
			if latestAgrees(t, root, tpl) != "" {
				answers["found"]++
			} else {
				answers["none"]++
			}
		})
	}
	if answers["found"] < 20 {
		t.Fatalf("too few libraries with an answer: %v", answers)
	}
}

// A file replaced or removed between its ranking and its full read is never
// selected on the ranking.
func TestLatestFileChangedAfterRanking(t *testing.T) {
	template, from := sealedTemplate(t)
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	old, newest := strings.Repeat("a", 32), strings.Repeat("b", 32)
	for name, tc := range map[string]struct {
		change func(t *testing.T, path string)
		want   string
	}{
		"removed": {func(t *testing.T, path string) {
			if e := os.Remove(path); e != nil {
				t.Fatal(e)
			}
		}, old},
		"replaced by an earlier start": {func(t *testing.T, path string) {
			latestClone(t, template, from, path+".new", newest, base.Add(-time.Hour))
			if e := os.Rename(path+".new", path); e != nil {
				t.Fatal(e)
			}
		}, old},
		"replaced by a later start": {func(t *testing.T, path string) {
			latestClone(t, template, from, path+".new", newest, base.Add(9*time.Hour))
			if e := os.Rename(path+".new", path); e != nil {
				t.Fatal(e)
			}
		}, newest},
		"damaged": {latestDamage["truncated"], old},
	} {
		t.Run(name, func(t *testing.T) {
			root := latestLibrary(t)
			latestClone(t, template, from, latestName(root, "{id}", old), old, base)
			path := latestName(root, "{id}", newest)
			latestClone(t, template, from, path, newest, base.Add(time.Hour))
			store := &Store{Root: root, SealName: "{id}"}
			rows := store.rank([]string{old, newest})
			if len(rows) != 2 || rows[0].read || rows[1].read {
				t.Fatalf("ranked %+v", rows)
			}
			tc.change(t, path)
			got, e := store.newest(rows)
			if e != nil || got != tc.want {
				t.Fatalf("latest %s %v, want %s", got, e, tc.want)
			}
			if again := latestAgrees(t, root, "{id}"); again != tc.want {
				t.Fatalf("settled latest %s, want %s", again, tc.want)
			}
		})
	}
}

// Losing the light read shows as full reads, not as a wrong answer.
func TestLatestRanksWithoutFullReads(t *testing.T) {
	template, from := sealedTemplate(t)
	root := latestLibrary(t)
	var ids []string
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for i := range 8 {
		id := fmt.Sprintf("%032x", i)
		ids = append(ids, id)
		latestClone(t, template, from, latestName(root, "{id}", id), id, base.Add(time.Duration(i)*time.Hour))
		raw, e := seal.PeekState(latestName(root, "{id}", id))
		if e != nil {
			t.Fatal(e)
		}
		f, e := seal.Open(latestName(root, "{id}", id))
		if e != nil {
			t.Fatal(e)
		}
		if !bytes.Equal(raw, f.SourceFiles["state.json"]) {
			t.Fatal("ranking read other bytes than Open")
		}
		_ = f.Close()
	}
	rows := (&Store{Root: root, SealName: "{id}"}).rank(ids)
	if len(rows) != len(ids) {
		t.Fatalf("ranked %d of %d", len(rows), len(ids))
	}
	for i, row := range rows {
		if row.read || row.id != ids[i] || !row.at.Equal(base.Add(time.Duration(i)*time.Hour)) {
			t.Fatalf("ranked %+v", row)
		}
	}
	latestAgrees(t, root, "{id}")
}
