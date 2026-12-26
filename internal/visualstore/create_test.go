package visualstore

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// createPoints are the fault points of Create, in order. The store exists for
// a later open only from the last one on.
var createPoints = []string{"create-directory", "create-file", "create-wal", "create-schema", "create-commit"}

// createdOrRefused proves a store directory left by an unfinished Create is
// either the complete, empty store or refused by the writer, the reader and
// the verifier alike. It reports which.
func createdOrRefused(t *testing.T, dir string) bool {
	t.Helper()
	if s, err := Create(dir, identity()); err == nil {
		_ = s.Close()
		t.Fatal("Create adopted a directory left by an unfinished one")
	}
	expect := &Expectation{Chain: chainSeed}
	rep, verifyErr := Verify(context.Background(), dir, expect, DefaultLimits())
	verified := verifyErr == nil && rep.Status == StatusIncomplete
	r, readErr := OpenReader(dir)
	if readErr == nil {
		if r.Identity().Recording != identity().Recording {
			t.Fatalf("reader identity %+v", r.Identity())
		}
		_ = r.Close()
	}
	s, openErr := Open(dir)
	if openErr == nil {
		if s.Stats().Views != 0 || verifyPragmas(s.db, true) != nil {
			t.Fatalf("a new store reopened as %+v", s.Stats())
		}
		_ = s.Close()
	}
	if verified != (openErr == nil) || (readErr == nil) != (openErr == nil) {
		t.Fatalf("no single verdict: verify %q %v, reader %v, writer %v", rep.Status, verifyErr, readErr, openErr)
	}
	return openErr == nil
}

// TestCreateBoundaries crashes Create at each step, in a separate process that
// exits without closing anything. Process death is not power loss.
func TestCreateBoundaries(t *testing.T) {
	if point := os.Getenv("AREEL_VISUAL_FAULT"); point != "" {
		_, err := createStore(os.Getenv("AREEL_VISUAL_DIR"), identity(), func(p string) error {
			if p == point {
				os.Exit(71)
			}
			return nil
		})
		t.Fatalf("fault point %s was not reached: %v", point, err)
	}
	for i, point := range createPoints {
		t.Run(point, func(t *testing.T) {
			dir := storeDir(t)
			if code := exitCode(t, reexec("TestCreateBoundaries", "AREEL_VISUAL_FAULT="+point, "AREEL_VISUAL_DIR="+dir).Run()); code != 71 {
				t.Fatalf("child exited %d, not at the fault", code)
			}
			if got, want := createdOrRefused(t, dir), i == len(createPoints)-1; got != want {
				t.Fatalf("after a crash at %s the store opens: %t, want %t", point, got, want)
			}
		})
	}
}

// TestCreatePowerLoss drops or cuts what no sync has covered yet: the database
// file and the WAL each survive in any state, whatever the other holds. Only
// the synced end state may open.
func TestCreatePowerLoss(t *testing.T) {
	const walHeader, walFrame = 32, 24 + 4096
	var header []byte
	dir := storeDir(t)
	s, err := createStore(dir, identity(), func(point string) (err error) {
		if point == "create-wal" {
			header, err = os.ReadFile(filepath.Join(dir, DatabaseName))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wal, err := os.ReadFile(filepath.Join(dir, DatabaseName+"-wal"))
	if err != nil {
		t.Fatal(err)
	}
	// Until the first checkpoint the database file is what the WAL conversion
	// synced; everything Create promises is in the WAL.
	if synced, err := os.ReadFile(filepath.Join(dir, DatabaseName)); err != nil || string(synced) != string(header) || len(header) != 4096 {
		t.Fatalf("the database file changed after its sync: %d then %d bytes (%v)", len(header), len(synced), err)
	}
	databases := map[string][]byte{"missing": nil, "empty": {}, "torn": header[:512], "synced": header}
	wals := map[string][]byte{"missing": nil, "synced": wal}
	for cut := walHeader; cut < len(wal); cut += walFrame {
		wals[fmt.Sprint(cut)] = wal[:cut]
		wals[fmt.Sprint(cut+walFrame/2)] = wal[:cut+walFrame/2]
	}
	wals["empty"] = []byte{}
	// Blocks reach the disk in any order: any one of them can still be missing.
	for block := 0; block < len(wal); block += 4096 {
		holed := append([]byte(nil), wal...)
		clear(holed[block:min(block+4096, len(wal))])
		if bytes.Equal(holed, wal) {
			continue // the end of the last page is all zeros: nothing to lose
		}
		wals[fmt.Sprintf("hole-%d", block)] = holed
	}
	for database, content := range databases {
		for tail, log := range wals {
			t.Run(database+"/"+tail, func(t *testing.T) {
				lost := storeDir(t)
				if err := os.Mkdir(lost, 0700); err != nil {
					t.Fatal(err)
				}
				for name, data := range map[string][]byte{DatabaseName: content, DatabaseName + "-wal": log} {
					if data == nil {
						continue
					}
					if err := os.WriteFile(filepath.Join(lost, name), data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				opened := createdOrRefused(t, lost)
				if opened && tail != "synced" {
					t.Fatal("a store without its whole schema commit was accepted")
				}
				if !opened && database == "synced" && tail == "synced" {
					t.Fatal("the synced store was refused")
				}
			})
		}
	}
}

// TestCreateRefusesWidenedFiles: SQLite creates the -wal and -shm files while
// the schema is written, so only a check after that commit can see their modes.
func TestCreateRefusesWidenedFiles(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm"} {
		t.Run(suffix, func(t *testing.T) {
			dir := storeDir(t)
			s, err := createStore(dir, identity(), func(point string) error {
				if point == "create-commit" {
					return os.Chmod(filepath.Join(dir, DatabaseName+suffix), 0644)
				}
				return nil
			})
			if err == nil {
				_ = s.Close()
				t.Fatal("Create returned a store with a world-readable file")
			}
			if !strings.Contains(err.Error(), DatabaseName+suffix+" is mode 0644, not 0600") {
				t.Fatalf("refused for another reason: %v", err)
			}
		})
	}
}
