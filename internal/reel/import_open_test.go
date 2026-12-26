//go:build linux || darwin

package reel

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	if _, e := os.Stat(filepath.Join(lib, "recordings", live.ID, "segment-0001", importRead)); e == nil {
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
	if v, e := waitImportMark(store, live.ID, importRead); e != nil || v.Status != "recording" {
		t.Fatalf("live import: %s %v", v.Status, e)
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
			_, e = waitImportMark(store, v.ID, importRead)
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

// pipedLog is a log that areel import reads whole for its own check, while the
// renderer finds it open but unfinished until the test closes it.
func pipedLog(t *testing.T, lib string) (string, func() *os.File) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "log")
	if e := syscall.Mkfifo(path, 0600); e != nil {
		t.Fatal(e)
	}
	go func() { _ = os.WriteFile(path, []byte(importLog), 0600) }()
	return path, func() *os.File {
		for ; ; time.Sleep(10 * time.Millisecond) {
			if d, _ := os.ReadDir(filepath.Join(lib, "recordings")); len(d) > 0 {
				break // the check is over
			}
		}
		log, e := os.OpenFile(path, os.O_RDWR, 0)
		if e != nil {
			t.Error(e)
		}
		return log
	}
}

// An import that is stopped or paused while its log is read never was live, and
// the command says so. Closing the log then ends the read, but must not count.
func TestImportStoppedOrPausedWhileItsLogIsRead(t *testing.T) {
	for command, want := range map[string]string{"stop": "was stopped", "pause": "was paused"} {
		t.Run(command, func(t *testing.T) {
			lib := importLibrary(t)
			store, e := OpenStore(lib)
			if e != nil {
				t.Fatal(e)
			}
			path, rest := pipedLog(t, lib)
			ended := make(chan State, 1)
			go func() {
				log := rest()
				defer log.Close()
				d, _ := os.ReadDir(filepath.Join(lib, "recordings"))
				dir := filepath.Join(lib, "recordings", d[0].Name())
				for v, _ := store.read(d[0].Name()); v.Status != "recording"; v, _ = store.read(d[0].Name()) {
					time.Sleep(10 * time.Millisecond)
				}
				time.AfterFunc(300*time.Millisecond, func() { log.Close() })
				_, _ = call(dir, command)
				if _, e := os.Stat(filepath.Join(dir, "segment-0001", importRead)); e == nil {
					t.Error("marked as read after the " + command)
				}
				v, _ := store.read(d[0].Name())
				ended <- v
			}()
			r, e := importWithin(t, path, "--format", "claude-code", "--library", lib, "--follow")
			if e == nil || !strings.Contains(e.Error(), want) {
				t.Errorf("%+v %v, want an error with %q", r, e, want)
			}
			v := <-ended
			if v.Status != want[len("was "):] {
				t.Errorf("state %s %q", v.Status, v.Error)
			}
			_, _ = store.ControlBound(v.ID, "stop")
		})
	}
}

// Once the state says stopped or paused, a wait must not need the mark.
func TestImportWaitSeesStoppedAndPaused(t *testing.T) {
	store, e := OpenStore(importLibrary(t))
	if e != nil {
		t.Fatal(e)
	}
	for _, status := range []string{"stopped", "paused"} {
		v, log := pipedImport(t, store, status, true)
		dir, _ := store.dir(v.ID)
		time.AfterFunc(300*time.Millisecond, func() { log.Close() })
		if v, e := call(dir, map[string]string{"stopped": "stop", "paused": "pause"}[status]); e != nil || v.Status != status {
			t.Fatalf("%s: %s %v", status, v.Status, e)
		}
		e := within(t, status, func() error {
			got, e := waitImportMark(store, v.ID, importRead)
			if e == nil && got.Status != status {
				e = fmt.Errorf("state %s", got.Status)
			}
			return e
		})
		if (e != nil) != (status == "paused") {
			t.Errorf("%s: %v", status, e)
		}
	}
}

// A one-shot import that is paused is not sealed, which must not take the whole
// time allowed for sealing to notice.
func TestImportPausedOneShotFails(t *testing.T) {
	store, e := OpenStore(importLibrary(t))
	if e != nil {
		t.Fatal(e)
	}
	v, log := pipedImport(t, store, "once", false)
	dir, _ := store.dir(v.ID)
	if _, e := log.WriteString(importLog); e != nil {
		t.Fatal(e)
	}
	time.AfterFunc(300*time.Millisecond, func() { log.Close() })
	if v, e := call(dir, "pause"); e != nil || v.Status != "paused" {
		t.Fatalf("pause: %s %v", v.Status, e)
	}
	wait := func() error { _, e := waitImport(store, v.ID); return e }
	if e := within(t, "paused", wait); e == nil || !strings.Contains(e.Error(), "was paused") {
		t.Errorf("paused: %v", e)
	}
	if _, e := store.ControlBound(v.ID, "stop"); e != nil {
		t.Fatal(e)
	}
	if e := within(t, "stopped after a pause", wait); e == nil || !strings.Contains(e.Error(), "was not sealed") {
		t.Errorf("stopped after a pause: %v", e)
	}
}

// One source has one recording at a time. An import that finds another kind of
// import of its source running is not that import.
func TestImportOfASourceThatIsImportedAlready(t *testing.T) {
	lib := importLibrary(t)
	store, e := OpenStore(lib)
	if e != nil {
		t.Fatal(e)
	}
	for _, running := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "log.jsonl")
		if e := os.WriteFile(path, []byte(importLog), 0600); e != nil {
			t.Fatal(e)
		}
		key := sha256.Sum256([]byte(path + "\x00"))
		_, log := pipedImport(t, store, hex.EncodeToString(key[:12]), running)
		args := []string{path, "--library", lib}
		if !running {
			args = append(args, "--follow")
		}
		if r, e := importWithin(t, args...); e == nil || !strings.Contains(e.Error(), "running already") {
			t.Errorf("live one running %v: %+v %v", running, r, e)
		}
		log.Close()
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
		name, want string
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
	} {
		t.Run(c.name, func(t *testing.T) {
			v, log := pipedImport(t, store, strings.ReplaceAll(c.name, " ", "-"), true)
			dir, _ := store.dir(v.ID)
			if v, e = store.read(v.ID); e != nil {
				t.Fatal(e)
			}
			c.end(v, dir, log)
			e := within(t, c.name, func() error { _, e := waitImportMark(store, v.ID, importRead); return e })
			if e == nil || !strings.Contains(e.Error(), c.want) {
				t.Errorf("%v, want %q", e, c.want)
			}
		})
	}
}

// renderDir is what ImportRender needs: a segment directory with its capture
// pipe, and a piped log.
func renderDir(t *testing.T) (dir string, capture, log *os.File) {
	t.Helper()
	dir = t.TempDir()
	if e := os.Chmod(dir, 0700); e != nil {
		t.Fatal(e)
	}
	open := func(name string) *os.File {
		path := filepath.Join(dir, name)
		if e := syscall.Mkfifo(path, 0600); e != nil {
			t.Fatal(e)
		}
		f, e := os.OpenFile(path, os.O_RDWR, 0)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	capture, log = open("capture.fifo"), open("log")
	style, _ := transcriptcast.Default("claude-code")
	address, _ := json.Marshal(importSpec{Source: log.Name(), Format: transcript.FormatClaudeCode, Follow: true, Style: style, Cols: style.Size.Cols, Rows: style.Size.Rows})
	if e := writeJSON(filepath.Join(dir, "watch.json"), watchSpec{"", Target{Backend: importBackendName, Address: string(address)}}); e != nil {
		t.Fatal(e)
	}
	return dir, capture, log
}

// A source that never ends, such as a pipe, is given up on. If it ends after
// all, that comes too late to count as read.
func TestImportRenderGivesUpOnASourceThatNeverEnds(t *testing.T) {
	defer func(d time.Duration) { importReadLimit = d }(importReadLimit)
	importReadLimit = 200 * time.Millisecond
	dir, _, log := renderDir(t)
	e := within(t, "render", func() error { return ImportRender(dir) })
	var left importReason
	if e == nil || !strings.Contains(e.Error(), "not read within") || readJSON(filepath.Join(dir, importFailure), &left) != nil || left.Error != e.Error() {
		t.Errorf("error %v, left %q", e, left.Error)
	}
	log.Close()
	time.Sleep(300 * time.Millisecond)
	if _, e := os.Stat(filepath.Join(dir, importRead)); e == nil {
		t.Error("marked as read after the limit")
	}
}

// When the capture fails first, the renderer sees a broken pipe. That is not
// the reason to show.
func TestImportRenderLeavesNoReasonForABrokenPipe(t *testing.T) {
	dir, capture, log := renderDir(t)
	reader, e := os.OpenFile(capture.Name(), os.O_RDONLY, 0)
	if e != nil {
		t.Fatal(e)
	}
	rendered := make(chan error, 1)
	go func() { rendered <- ImportRender(dir) }()
	if _, e := reader.Read(make([]byte, 4096)); e != nil { // the header: the renderer has the pipe open
		t.Fatal(e)
	}
	reader.Close()
	capture.Close()
	_, _ = log.WriteString(importLog)
	log.Close()
	if e := within(t, "render", func() error { return <-rendered }); !errors.Is(e, syscall.EPIPE) {
		t.Fatalf("%v, want a broken pipe", e)
	}
	if _, e := os.Stat(filepath.Join(dir, importFailure)); e == nil {
		t.Error("the broken pipe was left as the reason")
	}
}
