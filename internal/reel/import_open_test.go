//go:build linux || darwin

package reel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	for _, f := range []*os.File{onceLog, liveLog} {
		if _, e := f.WriteString(importLog); e != nil {
			t.Fatal(e)
		}
		f.Close()
	}
	e = within(t, "one-shot import", func() error { _, e := waitImport(store, once.ID); return e })
	if e != nil {
		t.Fatal(e)
	}
	time.Sleep(time.Second) // let the live one draw it
	if v, e := store.ControlBound(live.ID, "stop"); e != nil && !strings.Contains(e.Error(), "pending") {
		t.Fatalf("stop: %s %v", v.Status, e)
	}
	if e := within(t, "sealing the live import", func() error {
		for {
			if loc, e := store.locate(live.ID); e == nil && loc.Kind == "sealed" {
				return nil
			}
			time.Sleep(20 * time.Millisecond)
		}
	}); e != nil {
		t.Fatal(e)
	}
	for _, id := range []string{once.ID, live.ID} {
		out, _, e := cliRun(t, "inspect", id, "--library", lib)
		if e != nil || strings.Count(out, `marker "You"`) != 1 {
			t.Errorf("inspect: %v\n%s", e, out)
		}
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
		e := within(t, c.name, func() error {
			if !c.follow {
				_, e := waitImport(store, v.ID)
				return e
			}
			for ; ; time.Sleep(20 * time.Millisecond) {
				if v, e := store.read(v.ID); e == nil && v.Status != "recording" {
					return errors.New(v.Status)
				}
			}
		})
		if e == nil || !strings.Contains(e.Error(), "interrupted") {
			t.Errorf("%s: error %v, want an interrupted import", c.name, e)
		}
		if v, e := store.read(v.ID); e != nil || v.Status != "interrupted" || v.Error == "" {
			t.Errorf("%s: state %s %q (%v)", c.name, v.Status, v.Error, e)
		}
	}
}

// A one-shot import that is stopped from elsewhere while its log is read must
// return, and must not claim to have imported the log.
func TestImportOneShotStoppedWhileItsLogIsRead(t *testing.T) {
	stopped := func(t *testing.T, e error) {
		t.Helper()
		if e == nil || !strings.Contains(e.Error(), "stopped from elsewhere") {
			t.Errorf("error %v, want a stopped import", e)
		}
	}
	t.Run("slow source", func(t *testing.T) {
		store, e := OpenStore(importLibrary(t))
		if e != nil {
			t.Fatal(e)
		}
		v, log := pipedImport(t, store, "slow", false)
		if _, e := log.WriteString(importLog); e != nil {
			t.Fatal(e)
		}
		time.AfterFunc(500*time.Millisecond, func() { log.Close() })
		done := make(chan error, 1)
		go func() { _, e := waitImport(store, v.ID); done <- e }()
		if v, e := store.ControlBound(v.ID, "stop"); e != nil || v.Status != "stopped" {
			t.Fatalf("stop: %s %v", v.Status, e)
		}
		stopped(t, within(t, "import", func() error { return <-done }))
		// Also when the wait only begins after the recording has ended.
		stopped(t, within(t, "late import", func() error { _, e := waitImport(store, v.ID); return e }))
	})
	t.Run("large log", func(t *testing.T) {
		lib := importLibrary(t)
		store, e := OpenStore(lib)
		if e != nil {
			t.Fatal(e)
		}
		path := filepath.Join(t.TempDir(), "large.jsonl")
		if e := os.WriteFile(path, []byte(strings.Repeat(importLog, 12<<20/len(importLog))), 0600); e != nil {
			t.Fatal(e)
		}
		go func() {
			for ; ; time.Sleep(time.Millisecond) {
				d, _ := os.ReadDir(filepath.Join(lib, "recordings"))
				if len(d) == 0 {
					continue
				}
				if v, e := store.read(d[0].Name()); e == nil && v.Status == "recording" {
					_, _ = store.ControlBound(v.ID, "stop")
					return
				}
			}
		}()
		_, e = importWithin(t, path, "--library", lib)
		stopped(t, e)
	})
}

// within fails the test if f has not returned after a generous time.
func within(t *testing.T, what string, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case e := <-done:
		return e
	case <-time.After(40 * time.Second):
		t.Fatalf("%s: still waiting", what)
		return nil
	}
}

// importWithin runs areel import, which must return.
func importWithin(t *testing.T, args ...string) (r importResult, e error) {
	t.Helper()
	e = within(t, strings.Join(args, " "), func() error {
		out, _, e := cliRun(t, append([]string{"import", "--json"}, args...)...)
		if e == nil {
			e = json.Unmarshal([]byte(out), &r)
		}
		return e
	})
	return r, e
}

func TestImportEveryFormat(t *testing.T) {
	lib := importLibrary(t)
	dir := t.TempDir()
	db, _ := t3Fixture(t)
	file := func(name, body string) string {
		path := filepath.Join(dir, name)
		if e := os.WriteFile(path, []byte(body), 0600); e != nil {
			t.Fatal(e)
		}
		return path
	}
	for format, path := range map[transcript.Format]string{
		transcript.FormatT3:         db,
		transcript.FormatClaudeCode: file("claude.jsonl", importLog),
		transcript.FormatCodex: file("codex.jsonl", `{"timestamp":"2026-01-01T10:00:00Z","type":"session_meta","payload":{"id":"th","cwd":"/w","cli_version":"0.160.0"}}
{"timestamp":"2026-01-01T10:00:01Z","type":"event_msg","payload":{"type":"item_completed","thread_id":"th","turn_id":"t","item":{"type":"UserMessage","id":"u","content":[{"type":"text","text":"Fix it"}]}}}
`),
		transcript.FormatPi: file("pi.jsonl", `{"type":"session","version":3,"id":"s","timestamp":"2026-01-01T10:00:00Z","cwd":"/w"}
{"type":"message","id":"e","timestamp":"2026-01-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Fix it"}]}}
`),
		transcript.FormatAsciicast: file("demo.cast", `{"version":3,"term":{"cols":80,"rows":24}}
[0.1,"o","hello"]
`),
	} {
		for _, follow := range []bool{false, true} {
			args := []string{path, "--library", lib}
			want := "stopped"
			if follow {
				args, want = append(args, "--follow"), "recording"
			}
			r, e := importWithin(t, args...)
			if e != nil || r.Format != format || r.Live != follow || r.Status != want {
				t.Errorf("%s, follow %v: %+v %v", format, follow, r, e)
				continue
			}
			if follow {
				if _, errOut, e := cliRun(t, "stop", r.Recording, "--library", lib); e != nil {
					t.Errorf("%s: stop: %v %s", format, e, errOut)
				}
			}
		}
	}
}

// A live import may start before there is anything to show; a cast that breaks
// off fails.
func TestImportOfSourcesWithoutEvents(t *testing.T) {
	lib := importLibrary(t)
	dir := t.TempDir()
	log, cast := filepath.Join(dir, "empty.jsonl"), filepath.Join(dir, "cut.cast")
	_ = os.WriteFile(log, nil, 0600)
	_ = os.WriteFile(cast, []byte(`{"version":3,"term":{"cols":80,"rows":24}}`+"\n"+`[0.1,"o","hel`), 0600)
	path, _ := t3Fixture(t)
	db, e := sql.Open("sqlite", "file:"+path)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec("delete from orchestration_events"); e != nil {
		t.Fatal(e)
	}
	db.Close()
	for _, args := range [][]string{{log, "--format", "claude-code"}, {path}} {
		r, e := importWithin(t, append(args, "--library", lib, "--follow")...)
		if e != nil || r.Status != "recording" {
			t.Errorf("%v live: %+v %v", args, r, e)
		} else if _, errOut, e := cliRun(t, "stop", r.Recording, "--library", lib); e != nil {
			t.Errorf("stop: %v %s", e, errOut)
		}
		if _, e := importWithin(t, append(args, "--library", lib)...); e == nil || !strings.Contains(e.Error(), "no events") {
			t.Errorf("%v: %v", args, e)
		}
	}
	for _, args := range [][]string{{cast, "--library", lib}, {cast, "--library", lib, "--follow"}} {
		if r, e := importWithin(t, args...); e == nil {
			t.Errorf("%v: %+v, want an error", args, r)
		}
	}
	store, e := OpenStore(lib)
	if e != nil {
		t.Fatal(e)
	}
	left, _ := os.ReadDir(filepath.Join(lib, "recordings"))
	for _, d := range left { // the holders of interrupted imports wait for a stop
		_, _ = store.ControlBound(d.Name(), "stop")
	}
}
