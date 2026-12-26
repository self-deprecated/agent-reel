//go:build linux || darwin

package reel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestSealedCacheFollowsTheFile(t *testing.T) {
	dir := t.TempDir()
	path, aside := filepath.Join(dir, "a.areel"), filepath.Join(dir, "aside")
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	must(os.WriteFile(path, []byte("one"), 0600))
	c := newSealedCache[string](8, 1<<20)
	read := func() (string, int, error) {
		raw, e := os.ReadFile(path)
		return string(raw), len(raw), e
	}
	// check loads once and says whether the file was read.
	check := func(step, want string, reads int64) {
		t.Helper()
		before := c.misses.Load()
		got, e := c.load("a", path, read)
		if (e != nil) != (want == "") || got != want || c.misses.Load()-before != reads {
			t.Fatalf("%s: %q %v after %d reads, want %q after %d", step, got, e, c.misses.Load()-before, want, reads)
		}
	}
	check("younger than the grace", "one", 1)
	check("still younger than the grace", "one", 1)
	wall := time.Now().Add(10 * time.Second)
	c.wallNow = func() time.Time { return wall }
	check("settled", "one", 1)
	check("unchanged", "one", 0)

	st, e := os.Lstat(path)
	must(e)
	for _, step := range []struct {
		name, want string
		change     func() error
	}{
		{"rewritten in place with its size and mtime kept", "two", func() error {
			return errors.Join(os.WriteFile(path, []byte("two"), 0600), os.Chtimes(path, st.ModTime(), st.ModTime()))
		}},
		{"replaced", "six", func() error { return errors.Join(os.WriteFile(aside, []byte("six"), 0600), os.Rename(aside, path)) }},
		{"truncated", "s", func() error { return os.Truncate(path, 1) }},
		{"mode changed", "s", func() error { return os.Chmod(path, 0640) }},
		{"mode restored", "s", func() error { return os.Chmod(path, 0600) }},
		{"owner set", "s", func() error { return os.Lchown(path, os.Getuid(), os.Getgid()) }},
		{"moved away and back", "s", func() error { return errors.Join(os.Rename(path, aside), os.Rename(aside, path)) }},
	} {
		// The change must land on a later clock tick than the last one.
		time.Sleep(20 * time.Millisecond)
		must(step.change())
		check(step.name, step.want, 1)
		check(step.name+", unchanged since", step.want, 0)
	}

	must(os.Rename(path, aside))
	check("deleted", "", 1)
	check("still deleted: a failure is not retained", "", 1)
	if len(c.entries) != 0 || c.bytes != 0 {
		t.Fatalf("a stale value is still held: %d entries, %d bytes", len(c.entries), c.bytes)
	}
	must(os.Rename(aside, path))
	check("restored", "s", 1)
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		check("before "+suffix, "s", 0)
		must(os.WriteFile(path+suffix, nil, 0600))
		check("with "+suffix, "s", 1)
		check("still with "+suffix, "s", 1)
		must(os.Remove(path + suffix))
		check("without "+suffix, "s", 1)
	}

	wall = wall.Add(-time.Second)
	check("clock stepped back", "s", 1)
	must(os.WriteFile(aside, []byte("elsewhere"), 0600))
	if v, e := c.load("a", aside, func() (string, int, error) { return "elsewhere", 9, nil }); e != nil || v != "elsewhere" {
		t.Fatalf("served another file's value: %q %v", v, e)
	}
	// A file that changes while it is read is not retained.
	if _, e := c.load("a", path, func() (string, int, error) {
		return "torn", 4, os.Chmod(path, 0640)
	}); e != nil {
		t.Fatal(e)
	}
	check("changed during the read", "s", 1)
}

func TestSealedCacheBounds(t *testing.T) {
	dir := t.TempDir()
	c := newSealedCache[int](4, 1<<20)
	c.wallNow = func() time.Time { return time.Now().Add(10 * time.Second) }
	fill := func(size int) {
		t.Helper()
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				id := fmt.Sprint(i)
				path := filepath.Join(dir, id)
				if e := os.WriteFile(path, nil, 0600); e != nil {
					t.Error(e)
				}
				for range 8 {
					if v, e := c.load(id, path, func() (int, int, error) { return i, size, nil }); e != nil || v != i {
						t.Errorf("%s: %d %v", id, v, e)
					}
				}
			}()
		}
		wg.Wait()
		held := 0
		for _, entry := range c.entries {
			held += entry.size
		}
		if len(c.entries) > c.maxEntries || c.bytes > c.maxBytes || c.bytes != held {
			t.Fatalf("%d entries, %d bytes accounted, %d held", len(c.entries), c.bytes, held)
		}
	}
	fill(0)
	if len(c.entries) != 4 {
		t.Fatalf("entry bound left %d entries", len(c.entries))
	}
	fill(400 << 10)
	if len(c.entries) != 2 {
		t.Fatalf("byte bound left %d entries", len(c.entries))
	}
	clear(c.entries)
	c.bytes = 0
	fill(2 << 20)
	if len(c.entries) != 0 {
		t.Fatal("retained a value larger than the cache")
	}
}

// sealedCacheLibrary is a library of n sealed recordings (without their source
// directories) and one paused directory, and its server handler. Both sealed
// caches see the files as older than the grace.
func sealedCacheLibrary(t testing.TB, n int) (h *libraryHandler, ids, paths []string) {
	t.Helper()
	root, e := os.MkdirTemp("", "ar-sc-")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	store, e := OpenStore(root)
	if e != nil {
		t.Fatal(e)
	}
	for i := range n {
		state, path := feedSealFixture(t, store, listTarget(fmt.Sprintf("sealed-%d", i)))
		if e := os.RemoveAll(filepath.Join(store.Root, "recordings", state.ID)); e != nil {
			t.Fatal(e)
		}
		ids, paths = append(ids, state.ID), append(paths, path)
	}
	state, e := store.create(listTarget("directory"))
	if e != nil {
		t.Fatal(e)
	}
	state.Status = "paused"
	if e = store.save(state); e != nil {
		t.Fatal(e)
	}
	h, e = newLibraryHandler(store.Root, "127.0.0.1:43210")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(h.close)
	later := func() time.Time { return time.Now().Add(10 * time.Second) }
	h.catalog.sealed.wallNow, h.durable.sealed.wallNow = later, later
	return h, ids, paths
}

// Whatever happens to a sealed file between two polls, the catalog shows what
// reading every file afresh shows, and reads only the files that changed.
func TestLibraryCatalogRetainsSealedRows(t *testing.T) {
	const n = 3
	h, ids, paths := sealedCacheLibrary(t, n)
	ctx := context.Background()
	c := h.catalog.sealed
	row := func(page libraryPage, id string) libraryRecording {
		for _, v := range page.Items {
			if v.ID == id {
				return v
			}
		}
		return libraryRecording{}
	}
	poll := func(step string, reads int64) libraryPage {
		t.Helper()
		before := c.misses.Load()
		got, e := libraryListCached(ctx, h.root, "", libraryListPageMax, c)
		if e != nil {
			t.Fatal(step, e)
		}
		if c.misses.Load()-before != reads {
			t.Fatalf("%s: read %d sealed files, want %d", step, c.misses.Load()-before, reads)
		}
		want, e := libraryList(ctx, h.root, "", libraryListPageMax)
		if e != nil {
			t.Fatal(step, e)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: retained rows differ:\n%+v\n%+v", step, got, want)
		}
		return got
	}
	first := poll("first", n)
	if v := row(first, ids[0]); v.Metadata != "observed" || v.PersistedStatus != "stopped" || !v.Sealed || v.DurationSeconds == nil || len(first.Items) != n+1 {
		t.Fatalf("fixture row %+v", v)
	}
	// Callers own their page: nothing they write reaches the next one.
	for i := range first.Items {
		v := &first.Items[i]
		v.Target.Name, v.Role = "mutated", "mutated"
		for _, at := range []*time.Time{v.RecordedAt, v.EndedAt} {
			if at != nil {
				*at = time.Time{}
			}
		}
		if v.DurationSeconds != nil {
			*v.DurationSeconds = -1
		}
	}
	for i := range 3 {
		poll(fmt.Sprint("unchanged ", i), 0)
	}

	raw, e := os.ReadFile(paths[0])
	if e != nil {
		t.Fatal(e)
	}
	aside := filepath.Join(h.root, "aside")
	for _, step := range []struct {
		name, metadata string
		change         func() error
		readsAfter     int64 // reads of a second poll: failures are never retained
	}{
		{"unsafe mode", "unavailable", func() error { return os.Chmod(paths[0], 0644) }, 1},
		{"mode restored", "observed", func() error { return os.Chmod(paths[0], 0600) }, 0},
		{"truncated", "unavailable", func() error { return os.Truncate(paths[0], int64(len(raw)/2)) }, 1},
		{"rewritten in place", "observed", func() error { return os.WriteFile(paths[0], raw, 0600) }, 0},
		{"replaced by another recording's file", "unavailable", func() error {
			other, e := os.ReadFile(paths[1])
			return errors.Join(e, os.WriteFile(aside, other, 0600), os.Rename(aside, paths[0]))
		}, 1},
		{"replaced by its own copy", "observed", func() error {
			return errors.Join(os.WriteFile(aside, raw, 0600), os.Rename(aside, paths[0]))
		}, 0},
		{"journal sibling", "unavailable", func() error { return os.WriteFile(paths[0]+"-journal", nil, 0600) }, 1},
		{"journal sibling removed", "observed", func() error { return os.Remove(paths[0] + "-journal") }, 0},
	} {
		time.Sleep(20 * time.Millisecond)
		if e := step.change(); e != nil {
			t.Fatal(e)
		}
		if v := row(poll(step.name, 1), ids[0]); v.Metadata != step.metadata {
			t.Fatalf("%s: %+v", step.name, v)
		}
		poll(step.name+", unchanged since", step.readsAfter)
	}
	if e := os.Rename(paths[0], aside); e != nil {
		t.Fatal(e)
	}
	if v := row(poll("deleted", 0), ids[0]); v.ID != "" {
		t.Fatalf("a deleted recording is listed: %+v", v)
	}
	if e := os.Rename(aside, paths[0]); e != nil {
		t.Fatal(e)
	}
	if v := row(poll("restored", 1), ids[0]); v.Metadata != "observed" {
		t.Fatalf("a restored recording is missing: %+v", v)
	}
}

func TestLibraryCatalogPollReadsSealedFilesOnce(t *testing.T) {
	const n = 3
	h, _, _ := sealedCacheLibrary(t, n)
	for range 4 {
		h.catalog.Invalidate() // what two seconds do
		if w := libraryRequest(h, "/", nil); w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
	}
	if c := h.catalog.sealed; c.misses.Load() != n || c.hits.Load() != 3*n {
		t.Fatalf("four polls: %d reads, %d hits", c.misses.Load(), c.hits.Load())
	}
}

// expiringContext expires after its error was asked for left times.
type expiringContext struct {
	context.Context
	left int
}

func (c *expiringContext) Err() error {
	if c.left--; c.left < 0 {
		return context.DeadlineExceeded
	}
	return nil
}

// Polls that run out of time keep the rows they read, so a library too slow to
// read within one deadline is still listed after a few.
func TestLibraryCatalogTimeoutKeepsProgress(t *testing.T) {
	const n = 6
	h, _, _ := sealedCacheLibrary(t, n)
	c := h.catalog.sealed
	partial := false
	for left := 0; ; left++ {
		page, e := libraryListCached(&expiringContext{context.Background(), left}, h.root, "", libraryListPageMax, c)
		if e == nil {
			if len(page.Items) != n+1 {
				t.Fatalf("listed %d rows", len(page.Items))
			}
			break
		}
		if left > 1000 {
			t.Fatal("never listed", e)
		}
		partial = partial || c.misses.Load() > 0 && c.misses.Load() < n
	}
	if !partial || c.misses.Load() != n {
		t.Fatalf("partial progress %t, %d reads of %d files", partial, c.misses.Load(), n)
	}
}

func TestLibraryDurablePreviewRetainsSealedStill(t *testing.T) {
	h, ids, paths := sealedCacheLibrary(t, 1)
	c := h.durable
	get := func() (libraryDurablePreview, error) {
		c.Invalidate(ids[0]) // what two seconds do
		return c.Get(context.Background(), ids[0])
	}
	want, e := loadVisualDurableStill(context.Background(), h.root, ids[0])
	if e != nil {
		t.Fatal(e)
	}
	var observed time.Time
	for i := range 4 {
		got, e := get()
		if e != nil {
			t.Fatal(e)
		}
		if string(got.Cast) != string(want.cast) || got.LastChange != want.lastChange || got.Durable != want.durable || got.Fidelity != want.fidelity || got.Estimated != want.estimate {
			t.Fatalf("preview %d differs: %+v", i, got)
		}
		if !got.ObservedAt.After(observed) {
			t.Fatal("a refresh kept the old observation time")
		}
		observed = got.ObservedAt
		clear(got.Cast) // the caller's own copy
	}
	if c.sealed.misses.Load() != 1 || c.sealed.hits.Load() != 3 {
		t.Fatalf("four refreshes: %d reads, %d hits", c.sealed.misses.Load(), c.sealed.hits.Load())
	}
	for _, step := range []struct {
		name         string
		change, undo func() error
	}{
		{"mode", func() error { return os.Chmod(paths[0], 0644) }, func() error { return os.Chmod(paths[0], 0600) }},
		{"journal sibling", func() error { return os.WriteFile(paths[0]+"-wal", nil, 0600) }, func() error { return os.Remove(paths[0] + "-wal") }},
		{"deleted", func() error { return os.Rename(paths[0], paths[0]+".aside") }, func() error { return os.Rename(paths[0]+".aside", paths[0]) }},
	} {
		if e := step.change(); e != nil {
			t.Fatal(e)
		}
		if _, e := get(); e == nil {
			t.Fatalf("%s: a retained still was served", step.name)
		}
		if e := step.undo(); e != nil {
			t.Fatal(e)
		}
		if got, e := get(); e != nil || string(got.Cast) != string(want.cast) {
			t.Fatalf("%s undone: %v", step.name, e)
		}
	}
}

// BenchmarkLibraryCatalogPoll is one catalog poll of an unchanged library.
func BenchmarkLibraryCatalogPoll(b *testing.B) {
	h, _, _ := sealedCacheLibrary(b, 32)
	b.ResetTimer()
	for range b.N {
		h.catalog.Invalidate()
		if w := libraryRequest(h, "/", nil); w.Code != 200 {
			b.Fatal(w.Code)
		}
	}
}
