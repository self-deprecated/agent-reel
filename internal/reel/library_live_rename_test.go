package reel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/self-deprecated/agent-reel/internal/activitystore"
	"github.com/self-deprecated/agent-reel/internal/seal"
	"github.com/self-deprecated/agent-reel/internal/visualcapture"
	"github.com/self-deprecated/agent-reel/internal/visualstore"
)

// midScan runs change after every listing under the context has read its rows
// and before it checks them, and counts those listings. change returns its error
// because the catalog cache lists on a goroutine of its own, where t.Fatal would
// leave the request waiting.
func midScan(t *testing.T, change func(scan int) error) (context.Context, *int) {
	t.Helper()
	scans := new(int)
	return context.WithValue(context.Background(), libraryScannedContextKey{}, func() {
		*scans++
		if e := change(*scans); e != nil {
			t.Errorf("change during scan %d: %v", *scans, e)
		}
	}), scans
}

// liveRenameFixture is a library of two live recordings: g, with one
// acknowledged view, and a witness no test changes.
func liveRenameFixture(t *testing.T) (g *visualGUI, witness string) {
	t.Helper()
	g = newVisualGUI(t, "recording")
	g.begin(1, 16, 4)
	g.view(0, visualScreen("live"))
	g.commit(1)
	g.acknowledge()
	g.closeWriter()
	witness = strings.Repeat("f", 32)
	addVisualGUI(t, g.root, State{ID: witness, Target: fakeTarget("witness"), Status: "recording"}).closeWriter()
	return g, witness
}

// reacknowledge replaces the acknowledged record as the holder does, and proves
// that the strict comparison sees the directory change.
func reacknowledge(dir string) error {
	path := filepath.Join(dir, visualcapture.AcknowledgedName)
	ack, e := visualcapture.LoadAcknowledged(path)
	if e != nil {
		return e
	}
	before, e := os.Lstat(dir)
	if e != nil {
		return e
	}
	// The timestamp of a directory is only as fine as the kernel's tick.
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if e = visualcapture.WriteAcknowledged(path, ack); e != nil {
			return e
		}
		after, e := os.Lstat(dir)
		if e != nil {
			return e
		}
		if !librarySame(before, after) {
			return nil
		}
	}
	return errors.New("replacing the acknowledged record left the directory unchanged")
}

// rewriteState replaces state.json as the holder does.
func rewriteState(g *visualGUI, status string) error {
	state := g.state
	state.Status = status
	return writeJSON(filepath.Join(g.dir, "state.json"), state)
}

func liveRenameRows(page libraryPage) map[string]libraryRecording {
	rows := map[string]libraryRecording{}
	for _, row := range page.Items {
		row.DurationSeconds = nil // an open segment's duration grows
		rows[row.ID] = row
	}
	return rows
}

// Holders replace their acknowledged records during every scan: the page is
// served from the first one, equal to an undisturbed page.
func TestLibraryCatalogSurvivesLiveAcknowledgements(t *testing.T) {
	g, witness := liveRenameFixture(t)
	want, e := libraryList(context.Background(), g.root, "", 32)
	if e != nil || len(want.Items) != 2 || want.Items[0].State != "live" || want.Items[1].State != "live" {
		t.Fatalf("undisturbed page %+v %v", want, e)
	}
	ctx, scans := midScan(t, func(int) error {
		return errors.Join(reacknowledge(g.dir), reacknowledge(filepath.Join(g.root, "recordings", witness)))
	})
	got, e := g.h.catalog.Page(ctx, "", 32)
	if e != nil {
		t.Fatal("live holders refused the catalog:", e)
	}
	if *scans != 1 {
		t.Fatalf("%d scans for a page nothing changed", *scans)
	}
	if !reflect.DeepEqual(liveRenameRows(got.Page), liveRenameRows(want)) {
		t.Fatalf("page\n got %+v\nwant %+v", got.Page, want)
	}
}

// Every other change under a listing still refuses it.
func TestLibraryListRefusesChangesDuringScan(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, g *visualGUI) error{
		// The files a row is made of move along, so only the directory differs.
		"directory-replaced": func(t *testing.T, g *visualGUI) error {
			old := filepath.Join(t.TempDir(), "old")
			e := errors.Join(os.Rename(g.dir, old), os.Mkdir(g.dir, 0700))
			for _, file := range []string{"state.json", "launch.json"} {
				e = errors.Join(e, os.Rename(filepath.Join(old, file), filepath.Join(g.dir, file)))
			}
			return e
		},
		// Still private: only the comparison with the first mode notices.
		"directory-mode": func(t *testing.T, g *visualGUI) error {
			t.Cleanup(func() { _ = os.Chmod(g.dir, 0700) })
			return os.Chmod(g.dir, 0500)
		},
		"directory-shared": func(t *testing.T, g *visualGUI) error { return os.Chmod(g.dir, 0755) },
		"directory-symlink": func(t *testing.T, g *visualGUI) error {
			moved := filepath.Join(t.TempDir(), "moved")
			return errors.Join(os.Rename(g.dir, moved), os.Symlink(moved, g.dir))
		},
		"directory-deleted": func(t *testing.T, g *visualGUI) error { return os.RemoveAll(g.dir) },
		"state-rewritten":   func(t *testing.T, g *visualGUI) error { return rewriteState(g, "recording") },
		"state-mode":        func(t *testing.T, g *visualGUI) error { return os.Chmod(filepath.Join(g.dir, "state.json"), 0400) },
		"launch-rewritten": func(t *testing.T, g *visualGUI) error {
			return writeJSON(filepath.Join(g.dir, "launch.json"), launchSpec{Target: g.state.Target})
		},
		"sealed-published": func(t *testing.T, g *visualGUI) error {
			return os.WriteFile(filepath.Join(g.root, g.id+".areel"), nil, 0600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, _ := liveRenameFixture(t)
			ctx, scans := midScan(t, func(int) error { return change(t, g) })
			page, e := libraryList(ctx, g.root, "", 32)
			if !errors.Is(e, errActivityListChanged) || len(page.Items) != 0 || *scans != 1 {
				t.Fatalf("%d scans, page %+v, error %v", *scans, page, e)
			}
		})
	}
	// No holder writes to a recording that is not live.
	for _, status := range []string{"paused", "stopped", "interrupted", "failed"} {
		t.Run(status+"-acknowledged", func(t *testing.T) {
			g, _ := liveRenameFixture(t)
			g.setStatus(status)
			ctx, _ := midScan(t, func(int) error { return reacknowledge(g.dir) })
			if _, e := libraryList(ctx, g.root, "", 32); !errors.Is(e, errActivityListChanged) {
				t.Fatal("change accepted:", e)
			}
		})
	}
}

func TestLibrarySameDirectoryComparesOwner(t *testing.T) {
	dir := t.TempDir()
	stat := func() os.FileInfo {
		st, e := os.Lstat(dir)
		if e != nil {
			t.Fatal(e)
		}
		return st
	}
	before, after := stat(), stat()
	if !librarySameDirectory(before, after) {
		t.Fatal("unchanged directory refused")
	}
	after.Sys().(*syscall.Stat_t).Uid++
	if !os.SameFile(before, after) || librarySameDirectory(before, after) {
		t.Fatal("directory of another owner accepted")
	}
}

// A recording that really changes during the first scan is shown in its new
// state, by exactly one more scan.
func TestLibraryCatalogShowsChangeDuringScan(t *testing.T) {
	for name, test := range map[string]struct {
		change func(g *visualGUI, sealed string) error
		check  func(row libraryRecording, listed bool) bool
	}{
		"paused": {
			func(g *visualGUI, _ string) error { return rewriteState(g, "paused") },
			func(row libraryRecording, listed bool) bool {
				return listed && row.State == "paused" && !row.Sealed
			},
		},
		"sealed": {
			func(g *visualGUI, sealed string) error {
				return errors.Join(os.Rename(sealed, filepath.Join(g.root, g.id+".areel")), os.RemoveAll(g.dir))
			},
			func(row libraryRecording, listed bool) bool {
				return listed && row.Metadata == "observed" && row.State == "interrupted" && row.Sealed && !row.PersistedLive
			},
		},
		"deleted": {
			func(g *visualGUI, _ string) error { return os.RemoveAll(g.dir) },
			func(_ libraryRecording, listed bool) bool { return !listed },
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, witness := liveRenameFixture(t)
			// The same recording sealed, ready to be published.
			staging := t.TempDir()
			if e := os.Chmod(staging, 0700); e != nil {
				t.Fatal(e)
			}
			sealed := filepath.Join(staging, g.id+".areel")
			g.setStatus("interrupted")
			if _, e := seal.Seal(context.Background(), seal.Source{RecordingDir: g.dir}, seal.Destination{Path: sealed}, seal.Options{
				Kind: seal.KindInterrupted, Limits: visualstore.DefaultLimits(), ActivityLimits: activitystore.DefaultLimits(),
				Recovery: seal.RecoveryInput{SourceStatus: "recording", RecoveredAt: time.Now(), Recoverer: "test"},
			}); e != nil {
				t.Fatal(e)
			}
			g.setStatus("recording")
			ctx, scans := midScan(t, func(scan int) error {
				if scan > 1 {
					return nil
				}
				return test.change(g, sealed)
			})
			got, e := g.h.catalog.Page(ctx, "", 32)
			if e != nil {
				t.Fatal(e)
			}
			rows := liveRenameRows(got.Page)
			row, listed := rows[g.id]
			if !test.check(row, listed) || rows[witness].State != "live" || *scans != 2 {
				t.Fatalf("%d scans, rows %+v", *scans, rows)
			}
		})
	}
}

// A recording that changes in every scan refuses the page after the second.
func TestLibraryCatalogRescansOnce(t *testing.T) {
	g, _ := liveRenameFixture(t)
	ctx, scans := midScan(t, func(int) error { return rewriteState(g, "recording") })
	if _, e := g.h.catalog.Page(ctx, "", 32); !errors.Is(e, errActivityListChanged) || *scans != 2 {
		t.Fatalf("%d scans, error %v", *scans, e)
	}
}
