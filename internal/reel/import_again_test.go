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

// importReturns runs areel import, which must not wait without an end.
func importReturns(t *testing.T, args ...string) (string, error) {
	t.Helper()
	type result struct {
		out string
		e   error
	}
	done := make(chan result, 1)
	go func() {
		out, _, e := cliRun(t, append([]string{"import"}, args...)...)
		done <- result{out, e}
	}()
	select {
	case r := <-done:
		return r.out, r.e
	case <-time.After(30 * time.Second):
		t.Fatalf("import %v: still waiting", args)
		return "", nil
	}
}

const goodCast = `{"version":3,"term":{"cols":80,"rows":24}}
[0.1,"o","hello"]
`

// longCast is goodCast with n more lines, enough to see some of it recorded.
func longCast(n int) string {
	return goodCast + strings.Repeat(`[0.1,"o","`+strings.Repeat("x", 100)+`\r\n"]`+"\n", n)
}

// stopHolders ends the holders of failed imports, which stay for a while.
func stopHolders(store *Store) {
	d, _ := os.ReadDir(filepath.Join(store.Root, "recordings"))
	for _, r := range d {
		_, _ = call(filepath.Join(store.Root, "recordings", r.Name()), "stop")
	}
}

func writeCast(t *testing.T, path, body string) {
	t.Helper()
	if e := os.WriteFile(path, []byte(body), 0600); e != nil {
		t.Fatal(e)
	}
}

// onlyRecording is the state of the library's one recording directory.
func onlyRecording(t *testing.T, store *Store) State {
	t.Helper()
	d, e := os.ReadDir(filepath.Join(store.Root, "recordings"))
	if e != nil || len(d) != 1 {
		t.Fatalf("recordings %v %v", d, e)
	}
	v, e := store.read(d[0].Name())
	if e != nil {
		t.Fatal(e)
	}
	return v
}

// A source whose import failed can be imported again. The failed recording
// stays as it is until recover seals it.
func TestImportAgainAfterAFailedImport(t *testing.T) {
	lib := importLibrary(t)
	store, e := OpenStore(lib)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { stopHolders(store) })
	cast := filepath.Join(t.TempDir(), "demo.cast")
	writeCast(t, cast, longCast(10000)+"broken\n")
	if out, e := importReturns(t, cast, "--library", lib); e == nil {
		t.Fatalf("a broken cast was imported: %s", out)
	}
	failed := onlyRecording(t, store)
	for deadline := time.Now().Add(20 * time.Second); !settledInterruption(failed); failed = onlyRecording(t, store) {
		if time.Now().After(deadline) {
			t.Fatalf("not settled: %+v", failed)
		}
		time.Sleep(20 * time.Millisecond)
	}
	writeCast(t, cast, goodCast)
	out, e := importReturns(t, cast, "--library", lib)
	if e != nil || !strings.Contains(out, "imported") {
		t.Fatalf("import again: %v\n%s", e, out)
	}
	if v, e := store.read(failed.ID); e != nil || v.Status != "interrupted" || v.Error != failed.Error {
		t.Errorf("the failed recording changed: %s %q %v", v.Status, v.Error, e)
	}
	names, _, _, e := libraryNames(lib, newLibraryGuard(context.Background()))
	if e != nil || !names[failed.ID] {
		t.Errorf("the library does not list the failed recording: %v %v", names, e)
	}
	if _, errOut, e := cliRun(t, "recover", failed.ID, "--library", lib); e != nil {
		t.Errorf("recover: %v %s", e, errOut)
	}
}

// Other targets have a session, whose interrupted recording only recover may
// finish. Neither may an import whose processes are not proven gone.
func TestOnlySettledImportsFinishByThemselves(t *testing.T) {
	store := sealingStore(t)
	now := time.Now()
	settled := State{Status: "interrupted", Suppressed: true, Error: "x", Segments: []Segment{{Number: 1, Ended: &now}}}
	for _, backend := range []string{importBackendName, "zellij", "tmux"} {
		v := settled
		v.Target.Backend = backend
		if got := store.finished(v); got != (backend == importBackendName) {
			t.Errorf("%s: finished %v", backend, got)
		}
	}
	v := settled
	v.Target.Backend, v.Segments = importBackendName, []Segment{{Number: 1}}
	if store.finished(v) {
		t.Error("an import with a running capture counts as finished")
	}
}

// A failed import says what is wrong with the source, before and after the
// first output.
func TestFailedImportSaysWhy(t *testing.T) {
	lib := importLibrary(t)
	store, e := OpenStore(lib)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { stopHolders(store) })
	for want, body := range map[string]string{
		"asciicast line 3: not an event":    goodCast + "broken\n",
		"asciicast line 5003: not an event": longCast(5000) + "broken\n",
	} {
		cast := filepath.Join(t.TempDir(), "demo.cast")
		writeCast(t, cast, body)
		if _, e := importReturns(t, cast, "--library", lib); e == nil || !strings.Contains(e.Error(), want) {
			t.Errorf("%v, want %q", e, want)
		}
		said := false
		d, _ := os.ReadDir(filepath.Join(lib, "recordings"))
		for _, r := range d {
			v, e := store.read(r.Name())
			said = said || e == nil && v.Status == "interrupted" && strings.Contains(v.Error, want)
		}
		if !said {
			t.Errorf("no recording says %q", want)
		}
	}
}

// A one-shot import must not wait for a live import of its source, which only
// ends when it is stopped.
func TestImportOfASourceWithALiveImport(t *testing.T) {
	lib := importLibrary(t)
	store, e := OpenStore(lib)
	if e != nil {
		t.Fatal(e)
	}
	db, _ := t3Fixture(t)
	if _, e := importReturns(t, db, "--library", lib, "--follow"); e != nil {
		t.Fatal(e)
	}
	live := onlyRecording(t, store)
	if out, e := importReturns(t, db, "--library", lib); e == nil || !strings.Contains(e.Error(), "live import") || !strings.Contains(e.Error(), shortID(live.ID)) {
		t.Errorf("%v, want the live import named\n%s", e, out)
	}
	if v := onlyRecording(t, store); v.ID != live.ID || v.Status != "recording" {
		t.Errorf("the live import is %s", v.Status)
	}
	if _, errOut, e := cliRun(t, "stop", live.ID, "--library", lib); e != nil {
		t.Errorf("stop: %v %s", e, errOut)
	}
}

// The reason can quote the source: it must not reach a terminal as control
// characters, nor grow with what the recorder writes.
func TestImportReasonIsShortAndPrintable(t *testing.T) {
	long := strings.Repeat("日本", 1000)
	for said, want := range map[string]string{
		"areel: line 3: not an event\nareel: exit status 1\n":           "line 3: not an event",
		"areel: \x1b[31mred\x1b[0m\r\x07\u009b2J\u202e\xff bad\r\nmore": "[31mred[0m2J bad",
		"\r\n \nareel: late\r\n":                                        "late",
		"\x1b\r\n":                                                      "",
		"":                                                              "",
		"areel: " + long:                                                long[:498], // whole characters of 3 bytes
	} {
		var s importStderr
		if n, e := s.Write([]byte(said)); n != len(said) || e != nil {
			t.Errorf("wrote %d of %d bytes: %v", n, len(said), e)
		}
		if got := s.reason(); got != want {
			t.Errorf("%.60q: reason %q, want %q", said, got, want)
		}
	}
	var s importStderr
	line := []byte("areel: the same line again\n")
	for range 10000 {
		if n, e := s.Write(line); n != len(line) || e != nil {
			t.Fatalf("wrote %d bytes: %v", n, e)
		}
	}
	if len(s.start) != 2048 || s.reason() != "the same line again" {
		t.Errorf("kept %d bytes, reason %q", len(s.start), s.reason())
	}
}

// The name of a T3 event reaches the error of a recording as it is.
func TestFailedImportShowsNoControlCharacters(t *testing.T) {
	store, e := OpenStore(importLibrary(t))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { stopHolders(store) })
	db, add := t3Fixture(t)
	add("2026-10-17T09:00:06Z", "\x1b[31mred\r", map[string]any{"ordinal": "not a number"})
	style, _ := transcriptcast.Default("claude-code")
	address, _ := json.Marshal(importSpec{Source: db, Format: transcript.FormatT3, Style: style, Cols: style.Size.Cols, Rows: style.Size.Rows})
	self, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	// areel import would find the bad event itself, before any recording.
	v, e := store.Control(ctx, Target{Backend: importBackendName, Instance: "import:bad", Name: "bad", Address: string(address)}, "start", self, "")
	for ; e == nil && v.Status == "recording" && ctx.Err() == nil; time.Sleep(20 * time.Millisecond) {
		v, e = store.read(v.ID)
	}
	if v.Status != "interrupted" || !strings.Contains(v.Error, "([31mred)") || strings.ContainsAny(v.Error, "\x1b\r") {
		t.Errorf("%s: %q, want a printable reason (%v)", v.Status, v.Error, e)
	}
}

// A one-shot import whose holder is killed partway ends with an error. The log
// stays open, so that the import cannot finish first.
func TestImportWhoseHolderIsKilled(t *testing.T) {
	store, e := OpenStore(importLibrary(t))
	if e != nil {
		t.Fatal(e)
	}
	v, _ := pipedImport(t, store, "piped", false) // the holder has answered the start
	if v, e = store.read(v.ID); e != nil || !owned(v.Holder) {
		t.Fatalf("holder %+v %v", v.Holder, e)
	}
	done := make(chan error, 1)
	go func() { _, e := waitImport(store, v.ID); done <- e }()
	select {
	case e := <-done:
		t.Fatalf("ended before its holder was killed: %v", e)
	case <-time.After(300 * time.Millisecond):
	}
	if e := syscall.Kill(v.Holder.PID, syscall.SIGKILL); e != nil {
		t.Fatal(e)
	}
	select {
	case e := <-done:
		if e == nil || !strings.Contains(e.Error(), "interrupted") {
			t.Errorf("%v, want an interrupted import", e)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("still waiting")
	}
}
