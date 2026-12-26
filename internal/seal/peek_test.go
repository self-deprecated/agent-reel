package seal

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func peekFixture(t *testing.T) (file, state []byte) {
	t.Helper()
	path := destination(t)
	build(t, fixture(t, true, 20), path)
	file, e := os.ReadFile(path)
	must(t, e)
	f, e := Open(path)
	must(t, e)
	defer f.Close()
	state, e = PeekState(path)
	if e != nil || !bytes.Equal(state, f.SourceFiles["state.json"]) {
		t.Fatalf("PeekState differs from Open: %v", e)
	}
	return file, state
}

// Bits flipped across the whole file: PeekState refuses the file or returns the
// original state, and it returns the state of every file Open accepts.
func TestPeekStateMatchesOpenUnderBitFlips(t *testing.T) {
	good, want := peekFixture(t)
	path := filepath.Join(t.TempDir(), "flipped.areel")
	accepted, refused, opened := 0, 0, 0
	// Every byte of the header, then samples of the schema and of the rest.
	for at := 0; at < len(good); at++ {
		if at >= 100 && at%11 != 0 || at >= 4096 && at%97 != 0 {
			continue
		}
		b := bytes.Clone(good)
		b[at] ^= 1 << (at % 8)
		if e := os.WriteFile(path, b, 0600); e != nil {
			t.Fatal(e)
		}
		got, e := PeekState(path)
		if e != nil {
			refused++
		} else if accepted++; !bytes.Equal(got, want) {
			t.Fatalf("byte %d: accepted other bytes", at)
		}
		if at >= 100 && at%3 != 0 {
			continue
		}
		if f, oe := Open(path); oe == nil {
			opened++
			if !bytes.Equal(f.SourceFiles["state.json"], want) || e != nil {
				t.Fatalf("byte %d: Open accepts, PeekState: %v", at, e)
			}
			_ = f.Close()
		}
	}
	if accepted == 0 || refused == 0 || opened == 0 {
		t.Fatalf("accepted %d, refused %d, opened %d", accepted, refused, opened)
	}
	t.Logf("accepted %d, refused %d, opened %d", accepted, refused, opened)
}

func TestPeekStateRefusesCutFiles(t *testing.T) {
	good, want := peekFixture(t)
	path := filepath.Join(t.TempDir(), "cut.areel")
	for size := 0; size < len(good); size += 512 {
		if e := os.WriteFile(path, good[:size], 0600); e != nil {
			t.Fatal(e)
		}
		if got, e := PeekState(path); e == nil && !bytes.Equal(got, want) {
			t.Fatalf("%d bytes: accepted other bytes", size)
		}
	}
	if _, e := PeekState(filepath.Join(t.TempDir(), "missing.areel")); e == nil {
		t.Fatal("missing file accepted")
	}
}

// A schema that only names the right tables is refused before they are queried:
// a generated column or a scan could cost any amount of memory and time.
func TestPeekStateRefusesOtherSchemas(t *testing.T) {
	good, _ := peekFixture(t)
	for name, change := range map[string]string{
		"generated manifest": `CREATE TABLE s AS SELECT * FROM seal; DROP TABLE seal;
			CREATE TABLE seal(id INTEGER PRIMARY KEY CHECK(id = 1), manifest TEXT GENERATED ALWAYS AS (replace(hex(zeroblob(1000)), '0', hex(zeroblob(1000)))) VIRTUAL, digest BLOB NOT NULL) STRICT;
			INSERT INTO seal(id,digest) SELECT id,digest FROM s; DROP TABLE s`,
		"generated data": `CREATE TABLE s AS SELECT name FROM source_files; DROP TABLE source_files;
			CREATE TABLE source_files(name TEXT PRIMARY KEY, data BLOB GENERATED ALWAYS AS (zeroblob(1000000)) VIRTUAL) STRICT;
			INSERT INTO source_files(name) SELECT name FROM s; DROP TABLE s`,
		// The same rows, and the right digests, without the keys or the types.
		"seal without key":         "CREATE TABLE s AS SELECT * FROM seal; DROP TABLE seal; CREATE TABLE seal(id,manifest,digest); INSERT INTO seal SELECT * FROM s; DROP TABLE s",
		"source_files without key": "CREATE TABLE s AS SELECT * FROM source_files; DROP TABLE source_files; CREATE TABLE source_files(name,data); INSERT INTO source_files SELECT * FROM s; DROP TABLE s",
		"view":                     "ALTER TABLE seal RENAME TO s; CREATE VIEW seal AS SELECT * FROM s",
		"extra index":              "CREATE INDEX extra ON seal(manifest)",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "other.areel")
			must(t, os.WriteFile(path, good, 0600))
			db := rawDB(t, path)
			_, e := db.Exec(change)
			must(t, e)
			must(t, db.Close())
			if _, e = PeekState(path); e == nil || !strings.HasPrefix(e.Error(), "schema: ") {
				t.Fatalf("PeekState: %v", e)
			}
			if _, e = Open(path); e == nil || !strings.HasPrefix(e.Error(), "schema: ") {
				t.Fatalf("Open: %v", e)
			}
		})
	}
}

// What Open refuses by path is not opened for a ranking either. SQLite would
// wait on the FIFO forever and follow the link.
func TestPeekStateRefusesUnsafePaths(t *testing.T) {
	good, _ := peekFixture(t)
	id := strings.Repeat("a", 32)
	for name, tc := range map[string]struct {
		file string
		make func(path string) error
	}{
		"fifo":      {"x.areel", func(path string) error { must(t, os.Remove(path)); return syscall.Mkfifo(path, 0600) }},
		"directory": {"x.areel", func(path string) error { must(t, os.Remove(path)); return os.Mkdir(path, 0700) }},
		"symlink": {"x.areel", func(path string) error {
			must(t, os.Rename(path, path+".target"))
			return os.Symlink(path+".target", path)
		}},
		"readable by others": {"x.areel", func(path string) error { return os.Chmod(path, 0644) }},
		"wal sibling":        {"x.areel", func(path string) error { return os.WriteFile(path+"-wal", nil, 0600) }},
		"shm sibling":        {"x.areel", func(path string) error { return os.WriteFile(path+"-shm", nil, 0600) }},
		"journal sibling":    {"x.areel", func(path string) error { return os.WriteFile(path+"-journal", nil, 0600) }},
		"temporary name":     {".x.areel.tmp-0123456789abcdef", nil},
		"salvage name":       {".x.areel.salvage-0123456789abcdef", nil},
		"deleting name":      {"." + id + ".deleting-0123456789abcdef", nil},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.file)
			must(t, os.WriteFile(path, good, 0600))
			if tc.make != nil {
				must(t, tc.make(path))
			}
			refused := make(chan [2]error, 1)
			go func() {
				_, peek := PeekState(path)
				_, open := Open(path)
				refused <- [2]error{peek, open}
			}()
			select {
			case e := <-refused:
				if e[0] == nil || e[1] == nil || e[0].Error() != e[1].Error() {
					t.Fatalf("PeekState: %v; Open: %v", e[0], e[1])
				}
			case <-time.After(20 * time.Second):
				t.Fatal("still waiting on the file")
			}
		})
	}
}
