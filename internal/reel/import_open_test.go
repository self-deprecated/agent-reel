//go:build linux || darwin

package reel

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/self-deprecated/agent-reel/internal/transcript"
	"github.com/self-deprecated/agent-reel/internal/transcriptcast"
)

const importLog = `{"type":"user","sessionId":"s","uuid":"1","cwd":"/work","timestamp":"2026-10-17T09:00:00Z","message":{"role":"user","content":"Fix the parser"}}
{"type":"assistant","sessionId":"s","uuid":"2","cwd":"/work","timestamp":"2026-10-17T09:00:02Z","message":{"id":"m","role":"assistant","model":"claude-opus-5-5","stop_reason":"end_turn","content":[{"type":"text","text":"Fixed it."}]}}
`

// pipedImport starts a recording of a log that is read only as far as the test
// writes it, and to its end once the test closes it.
func pipedImport(t *testing.T, store *Store, name string, follow bool) (State, *os.File) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if e := syscall.Mkfifo(path, 0600); e != nil {
		t.Fatal(e)
	}
	log, e := os.OpenFile(path, os.O_RDWR, 0)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { log.Close() })
	style, _ := transcriptcast.Default("claude-code")
	address, _ := json.Marshal(importSpec{Source: path, Format: transcript.FormatClaudeCode, Title: name, Follow: follow, Style: style, Cols: style.Size.Cols, Rows: style.Size.Rows})
	self, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	v, e := store.Control(ctx, Target{Backend: importBackendName, Instance: "import:" + name, Name: name, Address: string(address)}, "start", self, "")
	if e != nil || v.Status != "recording" {
		t.Fatalf("%s: %s %v", name, v.Status, e)
	}
	t.Cleanup(func() { _, _ = store.ControlBound(v.ID, "stop") }) // an interrupted import's holder waits for it
	return v, log
}

// The recorder gives a capture 4 s to show output; a large log takes longer to
// read.
func TestImportOfALogThatIsSlowToRead(t *testing.T) {
	lib := importLibrary(t)
	store, e := OpenStore(lib)
	if e != nil {
		t.Fatal(e)
	}
	once, onceLog := pipedImport(t, store, "once", false)
	live, liveLog := pipedImport(t, store, "live", true)
	time.Sleep(4500 * time.Millisecond)
	if _, e := os.Stat(filepath.Join(lib, live.ID, "segment-0001", importRead)); e == nil {
		t.Fatal("a live import counts as read before it is")
	}
	for _, f := range []*os.File{onceLog, liveLog} {
		if _, e := f.WriteString(importLog); e != nil {
			t.Fatal(e)
		}
		f.Close()
	}
	if v, e := waitImport(store, once.ID); e != nil || v.Status != "stopped" {
		t.Fatalf("one-shot import: %s %v", v.Status, e)
	}
	if e := waitImportMark(store, live.ID, importRead); e != nil {
		t.Fatalf("live import: %v", e)
	}
	if v, e := store.ControlBound(live.ID, "stop"); e != nil && !strings.Contains(e.Error(), "pending") {
		t.Fatalf("stop: %s %v", v.Status, e)
	}
	out, _, e := cliRun(t, "inspect", once.ID, "--library", lib)
	if e != nil || strings.Count(out, `marker "You"`) != 1 {
		t.Fatalf("inspect: %v\n%s", e, out)
	}
}

// A log that turns out to be malformed or empty once the capture runs is an
// interrupted recording and an error, never a short complete one.
func TestImportOfABadLogIsInterrupted(t *testing.T) {
	store, e := OpenStore(importLibrary(t))
	if e != nil {
		t.Fatal(e)
	}
	for _, c := range []struct {
		name, log string
		follow    bool
	}{
		{"once", importLog + "{not JSON}\n", false},
		{"live", importLog + "{not JSON}\n", true},
		{"empty", "", false}, // a live import may start empty
	} {
		v, log := pipedImport(t, store, c.name, c.follow)
		if _, e := log.WriteString(c.log); e != nil {
			t.Fatal(e)
		}
		log.Close()
		if c.follow {
			e = waitImportMark(store, v.ID, importRead)
		} else {
			_, e = waitImport(store, v.ID)
		}
		if e == nil || !strings.Contains(e.Error(), "interrupted") {
			t.Errorf("%s: error %v, want an interrupted import", c.name, e)
		}
		if v, e := store.read(v.ID); e != nil || v.Status != "interrupted" || v.Error == "" {
			t.Errorf("%s: state %s %q (%v)", c.name, v.Status, v.Error, e)
		}
	}
}

// Stopping an import while its log is read ends the wait for it.
func TestImportStoppedWhileItsLogIsRead(t *testing.T) {
	store, e := OpenStore(importLibrary(t))
	if e != nil {
		t.Fatal(e)
	}
	v, log := pipedImport(t, store, "live", true)
	read := make(chan error, 1)
	go func() { read <- waitImportMark(store, v.ID, importRead) }()
	stopped := make(chan error, 1)
	go func() {
		_, e := store.ControlBound(v.ID, "stop")
		stopped <- e
	}()
	time.Sleep(500 * time.Millisecond)
	log.Close()
	for what, c := range map[string]chan error{"stop": stopped, "wait": read} {
		select {
		case e := <-c:
			if e != nil && !strings.Contains(e.Error(), "pending") {
				t.Errorf("%s: %v", what, e)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: did not return", what)
		}
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if v, e := store.read(v.ID); e == nil && v.Status == "stopped" {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("state %s %q (%v), want stopped", v.Status, v.Error, e)
		}
	}
}
