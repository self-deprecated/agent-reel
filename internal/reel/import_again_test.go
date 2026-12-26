//go:build linux || darwin

package reel

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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

// A one-shot import whose holder is killed partway ends with an error.
func TestImportWhoseHolderIsKilled(t *testing.T) {
	lib := importLibrary(t)
	store, e := OpenStore(lib)
	if e != nil {
		t.Fatal(e)
	}
	// Large enough to be drawing for seconds.
	cast := filepath.Join(t.TempDir(), "demo.cast")
	writeCast(t, cast, longCast(100000))
	go func() {
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			d, _ := os.ReadDir(filepath.Join(lib, "recordings"))
			if len(d) == 0 {
				continue
			}
			if v, e := store.read(d[0].Name()); e == nil && v.Status == "recording" && owned(v.Holder) {
				_ = syscall.Kill(v.Holder.PID, syscall.SIGKILL)
				return
			}
		}
	}()
	if out, e := importReturns(t, cast, "--library", lib); e == nil || !strings.Contains(e.Error(), "interrupted") {
		t.Errorf("%v, want an interrupted import\n%s", e, out)
	}
}
