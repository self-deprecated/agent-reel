//go:build linux || darwin

package reel

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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
		why := "line 3"
		if c.log == "" {
			why = "no events"
		}
		if e == nil || !strings.Contains(e.Error(), "interrupted") || !strings.Contains(e.Error(), why) {
			t.Errorf("%s: error %v, want an interrupted import and its reason", c.name, e)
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

// Whatever ends an import before its log is read must end the wait for it.
func TestImportWaitEnds(t *testing.T) {
	defer func(d time.Duration) { importSilence = d }(importSilence)
	importSilence = 2 * time.Second
	store, e := OpenStore(importLibrary(t))
	if e != nil {
		t.Fatal(e)
	}
	kill := func(p ProcessIdentity) {
		if p.PID < 2 || !owned(p) {
			t.Fatalf("not our process: %+v", p)
		}
		_ = syscall.Kill(p.PID, syscall.SIGKILL)
	}
	for _, c := range []struct {
		name, want string // want "" = no error
		end        func(v State, dir string, log *os.File)
	}{
		{"renderer dies", "interrupted", func(v State, dir string, log *os.File) {
			var p ProcessIdentity
			if e := readJSON(filepath.Join(dir, "segment-0001", "watcher.json"), &p); e != nil {
				t.Fatal(e)
			}
			kill(p)
		}},
		{"holder dies", "interrupted", func(v State, dir string, log *os.File) { kill(v.Holder) }},
		{"recording is removed", "no answer", func(v State, dir string, log *os.File) {
			t.Cleanup(func() { _ = syscall.Kill(v.Holder.PID, syscall.SIGKILL) })
			if e := os.RemoveAll(dir); e != nil {
				t.Fatal(e)
			}
		}},
		{"mark cannot be written", "interrupted", func(v State, dir string, log *os.File) {
			segment := filepath.Join(dir, "segment-0001")
			t.Cleanup(func() { _ = os.Chmod(segment, 0700) })
			if e := os.Chmod(segment, 0500); e != nil {
				t.Fatal(e)
			}
			log.Close()
		}},
		{"paused", "", func(v State, dir string, log *os.File) {
			go func() { _, _ = call(dir, "pause") }()
			time.Sleep(300 * time.Millisecond)
			log.Close()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			v, log := pipedImport(t, store, strings.ReplaceAll(c.name, " ", "-"), true)
			dir, _ := store.dir(v.ID)
			if v, e = store.read(v.ID); e != nil {
				t.Fatal(e)
			}
			c.end(v, dir, log)
			e := within(t, c.name, func() error { return waitImportMark(store, v.ID, importRead) })
			if got := fmt.Sprint(e); c.want == "" && e != nil || !strings.Contains(got, c.want) {
				t.Errorf("%v, want %q", e, c.want)
			}
		})
	}
}

// A source that never ends, such as a pipe, is given up on.
func TestImportRenderGivesUpOnASourceThatNeverEnds(t *testing.T) {
	defer func(d time.Duration) { importReadLimit = d }(importReadLimit)
	importReadLimit = 200 * time.Millisecond
	dir := t.TempDir()
	if e := os.Chmod(dir, 0700); e != nil {
		t.Fatal(e)
	}
	log, capture := filepath.Join(dir, "log"), filepath.Join(dir, "capture.fifo")
	for _, p := range []string{log, capture} {
		if e := syscall.Mkfifo(p, 0600); e != nil {
			t.Fatal(e)
		}
	}
	out, e := os.OpenFile(capture, os.O_RDWR, 0)
	if e != nil {
		t.Fatal(e)
	}
	defer out.Close()
	style, _ := transcriptcast.Default("claude-code")
	address, _ := json.Marshal(importSpec{Source: log, Format: transcript.FormatClaudeCode, Follow: true, Style: style, Cols: style.Size.Cols, Rows: style.Size.Rows})
	if e := writeJSON(filepath.Join(dir, "watch.json"), watchSpec{"", Target{Backend: importBackendName, Address: string(address)}}); e != nil {
		t.Fatal(e)
	}
	e = within(t, "render", func() error { return ImportRender(dir) })
	var left importReason
	if e == nil || !strings.Contains(e.Error(), "not read within") || readJSON(filepath.Join(dir, importFailure), &left) != nil || left.Error != e.Error() {
		t.Errorf("error %v, left %q", e, left.Error)
	}
}
