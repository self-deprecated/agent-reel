//go:build linux || darwin

package reel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/self-deprecated/agent-reel/internal/activitystore"
	"github.com/self-deprecated/agent-reel/internal/archive"
	"github.com/self-deprecated/agent-reel/internal/visualcapture"
	"github.com/self-deprecated/agent-reel/internal/visualstore"
)

// TestStartCrashStates: a recording whose start was cut short at any point,
// by a crash or a power loss, is listed once the target index names it, is
// never reported as a finished or verified recording, and is never sealed or
// removed by recover.
func TestStartCrashStates(t *testing.T) {
	remove := func(names ...string) func(*testing.T, *visualFixture) {
		return func(t *testing.T, f *visualFixture) {
			for _, name := range names {
				if e := os.RemoveAll(filepath.Join(f.dir, name)); e != nil {
					t.Fatal(e)
				}
			}
		}
	}
	// live holds the store files as Create left them: closing a store
	// checkpoints its WAL into the database file and removes it.
	var live map[string][]byte
	restore := func(t *testing.T, f *visualFixture, name string) {
		if len(live[name]) == 0 {
			t.Fatalf("no saved %s", name)
		}
		if e := os.WriteFile(filepath.Join(f.dir, name), live[name], 0600); e != nil {
			t.Fatal(e)
		}
	}
	truncate := func(database string, size int64) func(*testing.T, *visualFixture) {
		return func(t *testing.T, f *visualFixture) {
			remove(database+"-wal", database+"-shm")(t, f)
			if e := os.Truncate(filepath.Join(f.dir, database), size); e != nil {
				t.Fatal(e)
			}
		}
	}
	// schemaLost leaves what the switch to WAL synced, without the schema that
	// was only in the WAL.
	schemaLost := func(database string) func(*testing.T, *visualFixture) {
		return func(t *testing.T, f *visualFixture) {
			remove(database+"-wal", database+"-shm")(t, f)
			restore(t, f, database)
		}
	}
	const (
		visualDB   = visualcapture.StoreDirName + "/" + visualstore.DatabaseName
		activityDB = activityIndexDir + "/" + activitystore.DatabaseName
	)
	for _, c := range []struct {
		name string
		lose func(*testing.T, *visualFixture)
	}{
		{"nothing lost", func(*testing.T, *visualFixture) {}},
		// One directory sync covers launch.json and state.json, so a power loss
		// can keep only the second; the index is written after that sync.
		{"no launch spec", func(t *testing.T, f *visualFixture) {
			remove("launch.json", activityIndexDir, visualcapture.AcknowledgedName, visualcapture.StoreDirName)(t, f)
			if e := os.Remove((&Store{Root: f.root}).targetPath(f.state.Target)); e != nil {
				t.Fatal(e)
			}
		}},
		{"no activity store", remove(activityIndexDir, visualcapture.AcknowledgedName, visualcapture.StoreDirName)},
		{"activity directory only", remove(activityDB, activityDB+"-wal", activityDB+"-shm", activityIndexDir+"/"+activitystore.AcknowledgedName, visualcapture.AcknowledgedName, visualcapture.StoreDirName)},
		{"activity database empty", truncate(activityDB, 0)},
		{"activity schema lost", schemaLost(activityDB)},
		{"activity WAL without its database", func(t *testing.T, f *visualFixture) {
			remove(activityDB, activityDB+"-shm", activityIndexDir+"/"+activitystore.AcknowledgedName, visualcapture.AcknowledgedName, visualcapture.StoreDirName)(t, f)
			restore(t, f, activityDB+"-wal")
		}},
		{"activity watermark lost", remove(activityIndexDir + "/" + activitystore.AcknowledgedName)},
		{"no visual store", remove(visualcapture.AcknowledgedName, visualcapture.StoreDirName)},
		{"acknowledged record only", remove(visualcapture.StoreDirName)},
		{"visual directory without its record", remove(visualcapture.AcknowledgedName, visualDB, visualDB+"-wal", visualDB+"-shm")},
		{"visual directory only", remove(visualDB, visualDB+"-wal", visualDB+"-shm")},
		{"visual database empty", truncate(visualDB, 0)},
		{"visual schema lost", schemaLost(visualDB)},
	} {
		for _, segment := range []bool{false, true} {
			name := c.name + "/before the segment"
			if segment {
				name = c.name + "/in the segment"
			}
			t.Run(name, func(t *testing.T) {
				f := newVisualFixture(t, 0, offlineIdentity)
				f.state.Status = "starting"
				f.state.Segments = []Segment{{Number: 1, Path: visualcapture.StoreDirName}}
				f.save(t)
				if e := writeJSON((&Store{Root: f.root}).targetPath(f.state.Target), f.state.ID); e != nil {
					t.Fatal(e)
				}
				if segment {
					if e := os.Mkdir(filepath.Join(f.dir, "segment-0001"), 0700); e != nil {
						t.Fatal(e)
					}
				}
				a, e := activitystore.Create(filepath.Join(f.dir, activityIndexDir), archive.Identity{Recording: f.state.ID, Backend: f.state.Target.Backend, Instance: f.state.Target.Instance})
				if e != nil {
					t.Fatal(e)
				}
				v := f.create(t)
				live = map[string][]byte{}
				for _, name := range []string{activityDB, activityDB + "-wal", visualDB} {
					if live[name], e = os.ReadFile(filepath.Join(f.dir, name)); e != nil {
						t.Fatal(e)
					}
				}
				if e = errors.Join(a.Close(), v.Close()); e != nil {
					t.Fatal(e)
				}
				c.lose(t, f)

				list, e := listRecordings(context.Background(), f.root, "", 128, listDefaults())
				if _, unindexed := os.Lstat((&Store{Root: f.root}).targetPath(f.state.Target)); unindexed != nil {
					if e != nil || len(list.Items) != 0 {
						t.Fatalf("list before the index: %+v (%v)", list.Items, e)
					}
				} else if e != nil || len(list.Items) != 1 || list.Items[0].ID != f.state.ID || !listRecoverHint(list.Items[0]) {
					t.Fatalf("list: %+v (%v)", list.Items, e)
				}
				before := activityTree(t, f.root)
				report, e := visualDoctor(t, f, "", absentObservation())
				if !report.RecoverHint || report.ArtifactStatus == visualstore.StatusOK || (report.Completion != nil && report.Completion.Complete) {
					t.Fatalf("doctor: %+v (%v)", report, e)
				}
				recovered, e := recoverRecording(context.Background(), f.root, f.state.ID, recoverDefaults(), absentObservation())
				if e == nil || recovered.Sealed || recovered.RemovedDirectory {
					t.Fatalf("recover: %+v (%v)", recovered, e)
				}
				t.Logf("doctor %s; recover: %v", report.ArtifactStatus, e)
				if after := activityTree(t, f.root); !reflect.DeepEqual(before, after) {
					t.Fatalf("doctor or recover changed the recording\n%v\n%v", before, after)
				}
			})
		}
	}
}
