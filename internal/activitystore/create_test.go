package activitystore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// createPoints are the fault points of Create, in order.
var createPoints = []string{"create-directory", "create-file", "create-wal", "create-schema", "create-commit", "create-acknowledge"}

// TestCreateBoundaries crashes Create at each step, in a separate process that
// exits without closing anything. The store counts only once its watermark is
// published: before that the watermark is missing, and before the schema
// commit the store itself is refused too.
func TestCreateBoundaries(t *testing.T) {
	if point := os.Getenv("AREEL_ACTIVITY_FAULT"); point != "" {
		_, err := createStore(os.Getenv("AREEL_ACTIVITY_DIR"), identity(), func(p string) error {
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
			if code := exitCode(t, reexec("TestCreateBoundaries", "AREEL_ACTIVITY_FAULT="+point, "AREEL_ACTIVITY_DIR="+dir).Run()); code != 71 {
				t.Fatalf("child exited %d, not at the fault", code)
			}
			if s, err := Create(dir, identity()); err == nil {
				_ = s.Close()
				t.Fatal("Create adopted a directory left by an unfinished one")
			}
			committed, acknowledged := i >= len(createPoints)-2, i == len(createPoints)-1
			r, err := OpenReader(dir)
			if (err == nil) != committed {
				t.Fatalf("after a crash at %s the reader says %v", point, err)
			}
			if err == nil {
				_ = r.Close()
			}
			expect, err := LoadAcknowledged(dir)
			if (err == nil) != acknowledged || (err != nil && !os.IsNotExist(err)) {
				t.Fatalf("after a crash at %s the watermark is %+v (%v)", point, expect, err)
			}
			if acknowledged {
				clean(t, verifyStore(t, dir, expect), "ok")
			} else if rep, err := Verify(context.Background(), dir, nil, DefaultLimits()); !committed && err == nil && rep.Status == "ok" {
				t.Fatalf("after a crash at %s an unfinished store verified", point)
			}
		})
	}
}

// TestCreateSyncsTheDatabaseFileOnce: until the first checkpoint the database
// file is exactly what the WAL conversion synced; everything Create promises
// is in the WAL, which its commit synced.
func TestCreateSyncsTheDatabaseFileOnce(t *testing.T) {
	var converted []byte
	dir := storeDir(t)
	s, err := createStore(dir, identity(), func(point string) (err error) {
		if point == "create-wal" {
			converted, err = os.ReadFile(filepath.Join(dir, DatabaseName))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := verifyDurability(s.db); err != nil {
		t.Fatal(err)
	}
	if now, err := os.ReadFile(filepath.Join(dir, DatabaseName)); err != nil || string(now) != string(converted) || len(converted) != 4096 {
		t.Fatalf("the database file changed after its sync: %d then %d bytes (%v)", len(converted), len(now), err)
	}
}

// TestCreateRefusesWidenedFiles: SQLite creates the -wal and -shm files while
// the schema is written, so only a check after that commit can see their modes.
// The refused store never gets a watermark.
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
			if _, err := os.Lstat(filepath.Join(dir, AcknowledgedName)); !os.IsNotExist(err) {
				t.Fatalf("the refused store has a watermark: %v", err)
			}
		})
	}
}
