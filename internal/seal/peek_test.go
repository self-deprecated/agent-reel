package seal

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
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
