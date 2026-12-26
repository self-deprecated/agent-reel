package reel

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The table must read as if it opened every recording itself, whatever happened
// to a file before or after the listing read it.
func TestListTableAgreesWithFullReads(t *testing.T) {
	damage := func(t *testing.T, path string) {
		b, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(path, b[:len(b)/2], 0600); e != nil {
			t.Fatal(e)
		}
	}
	remove := func(t *testing.T, path string) {
		if e := os.Remove(path); e != nil {
			t.Fatal(e)
		}
	}
	// Same size and mtime, other bytes: only the ctime shows it.
	disguise := func(t *testing.T, path string) {
		st, e := os.Stat(path)
		if e != nil {
			t.Fatal(e)
		}
		b, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		time.Sleep(20 * time.Millisecond)
		if e = os.WriteFile(path, bytes.Repeat([]byte{'x'}, len(b)), 0600); e != nil {
			t.Fatal(e)
		}
		if e = os.Chtimes(path, st.ModTime(), st.ModTime()); e != nil {
			t.Fatal(e)
		}
	}
	for _, tpl := range []string{"{id}", "{target}-{id}"} {
		for _, tc := range []struct {
			name          string
			before, after func(*testing.T, string)
			reused        bool // the sealed row's state is still used by the table
		}{
			{name: "unchanged", reused: true},
			{name: "damaged before", before: damage},
			{name: "missing before", before: remove},
			{name: "damaged after", after: damage},
			{name: "missing after", after: remove},
			{name: "disguised after", after: disguise},
			{name: "duplicate after", after: func(t *testing.T, path string) {
				b, e := os.ReadFile(path)
				if e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(filepath.Join(filepath.Dir(path), "other-"+filepath.Base(path)), b, 0600); e != nil {
					t.Fatal(e)
				}
			}, reused: tpl == "{id}"}, // {id} never looks at another name
		} {
			t.Run(tpl+"/"+tc.name, func(t *testing.T) {
				store := testStore(t)
				t.Cleanup(func() { _ = os.RemoveAll(store.Root) })
				store.SealName = tpl
				sealed, path := feedSealFixture(t, store, listTarget("sealed"))
				if e := os.RemoveAll(filepath.Join(store.Root, "recordings", sealed.ID)); e != nil {
					t.Fatal(e)
				}
				if tpl != "{id}" {
					named := filepath.Join(store.Root, "work-"+sealed.ID+".areel")
					if e := os.Rename(path, named); e != nil {
						t.Fatal(e)
					}
					path = named
				}
				listSecretState(t, store, listTarget("live"), "recording")
				listSecretState(t, store, listTarget("stopped"), "stopped")
				if tc.before != nil {
					tc.before(t, path)
				}
				report, e := listRecordings(withSealName(context.Background(), tpl), store.Root, "", 32, listDefaults())
				if e != nil || len(report.Items) != 3 {
					t.Fatalf("%+v %v", report, e)
				}
				if tc.after != nil {
					tc.after(t, path)
				}
				now := time.Now()
				var got, want bytes.Buffer
				if e = formatList(&got, store.Root, report, now, tpl); e != nil {
					t.Fatal(e)
				}
				kept := 0
				full := report
				full.Items = append([]listRecording(nil), report.Items...)
				for i := range full.Items {
					if l := full.Items[i].sealed; l != nil {
						kept++
						// A marked copy shows whether the table used it.
						marked := *l
						marked.state.Segments = nil
						report.Items[i].sealed = &marked
					}
					full.Items[i].sealed = nil
				}
				if e = formatList(&want, store.Root, full, now, tpl); e != nil {
					t.Fatal(e)
				}
				if got.String() != want.String() {
					t.Fatalf("table differs:\n%s\nfull reads:\n%s", got.String(), want.String())
				}
				if (kept == 1) != (tc.before == nil) {
					t.Fatalf("%d sealed rows kept their state", kept)
				}
				for _, item := range report.Items {
					if item.ID != sealed.ID || item.sealed == nil {
						continue
					}
					v, _ := store.readListed(item)
					if used := v.ID == sealed.ID && v.Segments == nil; used != tc.reused {
						t.Fatalf("listing state used %t, want %t", used, tc.reused)
					}
				}
			})
		}
	}
}

// A cache outlives its listing, so it must not hold whole states.
func TestListCacheKeepsNoSealedState(t *testing.T) {
	store := testStore(t)
	t.Cleanup(func() { _ = os.RemoveAll(store.Root) })
	sealed, _ := feedSealFixture(t, store, listTarget("sealed"))
	cache := newListCache()
	cache.grace = 0
	for range 2 {
		report, e := listRecordingsCached(context.Background(), store.Root, "", 32, listDefaults(), cache)
		if e != nil || len(report.Items) != 1 || report.Items[0].Holder != "sealed" || report.Items[0].sealed != nil {
			t.Fatalf("%+v %v", report, e)
		}
	}
	if len(cache.rows) != 1 || cache.hits.Load() != 1 || cache.lastReport.Items[0].sealed != nil {
		t.Fatalf("rows %d hits %d", len(cache.rows), cache.hits.Load())
	}
	for _, row := range cache.rows {
		if row.baseRow.ID != sealed.ID || row.baseRow.sealed != nil {
			t.Fatalf("cached %+v", row.baseRow)
		}
	}
	plain, e := listRecordings(context.Background(), store.Root, "", 32, listDefaults())
	if e != nil || plain.Items[0].sealed == nil || !reflect.DeepEqual(plain.Items[0].sealed.state.Segments[0].Started, sealed.Segments[0].Started) {
		t.Fatalf("%+v %v", plain, e)
	}
	if b, e := plain.MarshalJSON(); e != nil || strings.Contains(string(b), "ealed\":{") {
		t.Fatalf("%s %v", b, e)
	}
}
