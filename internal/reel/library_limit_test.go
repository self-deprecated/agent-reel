package reel

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// More root entries than the library UI lists change no answer of a command:
// not of a lookup by a custom seal name, a hook's included, nor of a search of
// the whole library.
func TestCommandsPastCatalogLimit(t *testing.T) {
	for _, tpl := range []string{"{id}", "{target}-{id}"} {
		t.Run(tpl, func(t *testing.T) {
			t.Setenv("AREEL_SEAL_NAME", tpl)
			t.Setenv("AREEL_RECORDING", "")
			live, _, _, _ := activityHolderFixture(t, zellijCaller(t, t.TempDir(), "limit-session"), nil, nil)
			root := live.store.Root
			sealed, path := feedSealFixture(t, live.store, listTarget("sealed"))
			if e := os.RemoveAll(filepath.Join(root, "recordings", sealed.ID)); e != nil {
				t.Fatal(e)
			}
			if tpl != "{id}" {
				if e := os.Rename(path, filepath.Join(root, "work-"+sealed.ID+".areel")); e != nil {
					t.Fatal(e)
				}
			}
			answers := func() map[string]string {
				all := map[string]string{}
				for _, args := range [][]string{
					{"marks", "latest", "--json"},
					{"marks", sealed.ID, "--json"},
					{"status", sealed.ID, "--json"},
					{"inspect", sealed.ID, "--json"},
					{"search", "sealed", "--json"},
					{"search", "sealed", "latest", "--json"},
					{"ls", "--json"},
					{"activity", "target", "--json"},
				} {
					out, errOut, e := cliRun(t, append(args, "--library", root)...)
					if e != nil {
						t.Errorf("%v: %v %s", args, e, errOut)
					}
					all[fmt.Sprint(args)] = out
				}
				return all
			}
			answers() // builds the search index
			want := answers()
			var target activityTargetReply
			if e := json.Unmarshal([]byte(want["[activity target --json]"]), &target); e != nil || !target.Covered || *target.Recording != live.state.ID {
				t.Fatalf("hook target %+v %v", target, e)
			}
			for i := range 5000 {
				note := filepath.Join(root, fmt.Sprintf("note-%04d", i))
				if e := os.WriteFile(note, nil, 0600); e != nil {
					t.Fatal(e)
				}
				t.Cleanup(func() { _ = os.Remove(note) })
			}
			got := answers()
			for name, out := range want {
				if out == "" || got[name] != out {
					t.Errorf("%s among 5000 entries:\n%s\nwant:\n%s", name, got[name], out)
				}
			}
			res, e := activityRunCLI(t, live, "send", activityFixture("past-limit"))
			if e != nil {
				t.Fatal(e)
			}
			requireActivityDurable(t, live, res)
			// The catalog keeps its page bound.
			if page, e := libraryList(withSealName(context.Background(), tpl), root, "", 32); e == nil || len(page.Items) != 0 {
				t.Fatalf("catalog listed %d of an unbounded root", len(page.Items))
			}
		})
	}
}

// Lookups stay bounded, and fail rather than search a part of the root.
func TestLookupScanBound(t *testing.T) {
	root := t.TempDir()
	for i := range 3 {
		if e := os.WriteFile(filepath.Join(root, fmt.Sprint(i)), nil, 0600); e != nil {
			t.Fatal(e)
		}
	}
	g := newLibraryGuard(context.Background())
	if entries, e := boundedLibraryEntries(root, g, 2); e == nil || entries != nil {
		t.Fatalf("%d entries past the bound", len(entries))
	}
	if entries, e := boundedLibraryEntries(root, g, 3); e != nil || len(entries) != 3 {
		t.Fatalf("%d entries: %v", len(entries), e)
	}
}
