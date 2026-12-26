package reel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/self-deprecated/agent-reel/internal/links"
)

// The holder of a settled interrupted recording leaves on its own (idle), and
// every command then answers from disk what that holder answered.

func setHolderIdle(t *testing.T, d time.Duration) {
	t.Helper()
	setHolderHealth(t, 20*time.Millisecond)
	old := holderIdle
	holderIdle = d
	t.Cleanup(func() { holderIdle = old })
}

var errTargetEnded = errors.New("target ended")

// endedObserver is a capture whose target went away; complete() proves it over.
func endedObserver() *stopOutcomeObserver {
	return &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{}), err: errTargetEnded}, stopError: errTargetEnded, completeOnStop: true}
}

func idleActivity(store *Store, id, event string) error {
	var out bytes.Buffer
	return activityCLI([]string{"send", "--recording", id, "--library", store.Root}, strings.NewReader(fmt.Sprintf(`{"id":%q,"source":"test:cli","kind":"test:row"}`, event)), &out, &out)
}

func expectIdleExit(t *testing.T, finished <-chan error) {
	t.Helper()
	select {
	case e := <-finished:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the holder of a settled interrupted recording stayed")
	}
}

type idleAnswer struct {
	State State
	Err   string
}

func idleAnswerOf(v State, e error) idleAnswer {
	a := idleAnswer{State: v}
	if e != nil {
		a.Err = e.Error()
	}
	return a
}

func TestIdleHolderExitKeepsEveryAnswer(t *testing.T) {
	setHolderIdle(t, time.Hour)
	store := testStore(t)
	self := neverExecuted(t, store.Root)
	ctx := context.Background()
	observer := endedObserver()
	state, dir, finished := listHolder(t, store, listTarget("idle"), observer)
	observer.complete()
	control := func(command string) func() idleAnswer {
		return func() idleAnswer { return idleAnswerOf(store.Control(ctx, state.Target, command, self, "")) }
	}
	questions := []struct {
		name string
		ask  func() idleAnswer
		err  string // the answer's error, with a holder and without one
	}{
		{"status", control("status"), ""},
		{"status REC", func() idleAnswer { return idleAnswerOf(store.ControlBound(state.ID, "status")) }, ""},
		{"ensure", control("ensure"), ""},
		{"supervisor ensure", func() idleAnswer {
			return idleAnswerOf(NewStoreController(store, self).Ensure(ctx, state.Target))
		}, ""},
		{"pause", control("pause"), errTargetEnded.Error()},
		{"resume", control("resume"), "recording is interrupted; no implicit recovery"},
		{"start", control("start"), "recording is interrupted; no implicit recovery"},
	}
	before := map[string]idleAnswer{}
	for _, q := range questions {
		got := q.ask()
		if got.Err != q.err || got.State.Status != "interrupted" || !got.State.Suppressed {
			t.Fatalf("%s with a holder: %+v", q.name, got)
		}
		before[q.name] = got
	}
	row := func() feedRecording {
		report, e := listRecordings(ctx, store.Root, "", 8, listLimitsFast())
		if e != nil || len(report.Items) != 1 {
			t.Fatalf("list: %+v %v", report, e)
		}
		return feedRecording{report.Items[0], feedHealth(report.Items[0], true)}
	}
	listed := row()
	if listed.Holder != "reachable" || listed.Health != "interrupted" || !listRecoverHint(listed.listRecording) {
		t.Fatalf("row with a holder: %+v", listed)
	}
	if e := idleActivity(store, state.ID, "late"); e != nil {
		t.Fatalf("late row refused by a live holder: %v", e)
	}
	disk := stateFile(t, dir)

	// The first stop is the last question a holder answers.
	stopped := control("stop")()
	expectIdleExit(t, finished)
	if stopped.Err != errTargetEnded.Error() || !bytes.Equal(stateFile(t, dir), disk) {
		t.Fatalf("stop with a holder: %+v", stopped)
	}
	for _, q := range questions {
		if got := q.ask(); !reflect.DeepEqual(got, before[q.name]) {
			t.Errorf("%s\nholder: %+v\ndisk:   %+v", q.name, before[q.name], got)
		}
	}
	for range 2 {
		if got := control("stop")(); !reflect.DeepEqual(got, stopped) {
			t.Errorf("stop\nholder: %+v\ndisk:   %+v", stopped, got)
		}
		if got := idleAnswerOf(store.ControlBound(state.ID, "stop")); !reflect.DeepEqual(got, stopped) {
			t.Errorf("stop REC\nholder: %+v\ndisk:   %+v", stopped, got)
		}
	}
	after := row()
	if after.Holder != "unreachable" {
		t.Errorf("holder %q after the exit", after.Holder)
	}
	after.Holder = listed.Holder
	if !reflect.DeepEqual(after, listed) {
		t.Errorf("row\nholder: %+v\ndisk:   %+v", listed, after)
	}
	if !bytes.Equal(stateFile(t, dir), disk) {
		t.Error("an answer from disk rewrote the state")
	}
	// Rows need a receiver, so these two are refused, with the reason.
	if e := idleActivity(store, state.ID, "too-late"); e == nil || !strings.Contains(e.Error(), "is interrupted and its recorder has left") {
		t.Errorf("activity: %v", e)
	}
	if _, _, e := placeMark(store, state.ID, "too late", 0); !errors.Is(e, errMarkNotLive) || !strings.Contains(e.Error(), "is interrupted") {
		t.Errorf("mark: %v", e)
	}
}

// Doctor and recover ask the process table, not the holder: both give their
// real answer once it has left.
func TestIdleHolderExitUnblocksDoctor(t *testing.T) {
	f := pausedVisual(t, offlineIdentity)
	settleFixture(t, f)
	live := absentObservation()
	live.identity = func(pid int) (ProcessIdentity, error) {
		if pid == f.state.Holder.PID {
			return f.state.Holder, nil
		}
		return ProcessIdentity{}, errProcessAbsent
	}
	if r, _ := visualDoctor(t, f, "", live); r.ArtifactStatus != "not-checked-active-or-uncertain" {
		t.Fatalf("doctor with a holder: %+v", r)
	}
	if r, e := visualDoctor(t, f, "", absentObservation()); e != nil || r.ArtifactStatus == "not-checked-active-or-uncertain" || r.PersistedStatus != "interrupted" {
		t.Fatalf("doctor without a holder: %+v %v", r, e)
	}
}

func settleFixture(t *testing.T, f *visualFixture) {
	t.Helper()
	ended := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	f.state.Status, f.state.Suppressed, f.state.Error = "interrupted", true, errTargetEnded.Error()
	for i := range f.state.Segments {
		f.state.Segments[i].Ended = &ended
	}
	f.save(t)
}

// The holder leaves by itself, whether or not something polls it.
func TestIdleHolderLeavesByItself(t *testing.T) {
	setHolderIdle(t, 400*time.Millisecond)
	for _, poll := range []bool{false, true} {
		t.Run(map[bool]string{false: "alone", true: "polled"}[poll], func(t *testing.T) {
			store := testStore(t)
			observer := endedObserver()
			state, dir, finished := listHolder(t, store, listTarget("leaves"), observer)
			observer.complete()
			if poll {
				quit, done := make(chan struct{}), make(chan struct{})
				defer func() { close(quit); <-done }()
				go func() {
					defer close(done)
					for {
						select {
						case <-quit:
							return
						case <-time.After(20 * time.Millisecond):
							_, _ = call(dir, "status")
							_ = probeHolder(context.Background(), dir, time.Second)
						}
					}
				}()
			}
			expectIdleExit(t, finished)
			v, e := store.read(state.ID)
			if e != nil {
				t.Fatal(e)
			}
			expectInterruptedEvidence(t, v, errTargetEnded.Error(), true)
			for _, socket := range []string{"control.sock", "activity.sock"} {
				if _, e := os.Lstat(filepath.Join(dir, socket)); !errors.Is(e, os.ErrNotExist) {
					t.Errorf("%s left behind: %v", socket, e)
				}
			}
		})
	}
}

// A recording with anything left to do keeps its holder, however long.
func TestIdleHolderStays(t *testing.T) {
	setHolderIdle(t, 50*time.Millisecond)
	unfinished := &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{}), err: errTargetEnded}, stopError: errTargetEnded}
	for _, tc := range []struct {
		name, command, want string
		observer            *stopOutcomeObserver
	}{
		// Interrupted, but a capture process it owns is still alive.
		{"unfinished capture", "status", "interrupted", unfinished},
		{"recording", "status", "recording", &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{})}, completeOnStop: true}},
		{"paused", "pause", "paused", &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{})}, completeOnStop: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, dir, finished := listHolder(t, testStore(t), listTarget("stays"), tc.observer)
			if v, e := call(dir, tc.command); e != nil || v.Status != tc.want {
				t.Fatalf("%+v %v", v, e)
			}
			expectHolderListening(t, dir, finished)
		})
	}
	t.Run("failed", func(t *testing.T) {
		l := newSupervisedLibrary(t)
		l.holders.refuse.Store(true)
		target := fakeTarget("failed")
		if v, e := l.store.Control(context.Background(), target, "start", l.self, ""); e == nil || v.Status != "failed" {
			t.Fatalf("%+v %v", v, e)
		}
		id := l.currentID(t, target)
		if l.holders.exited(id, 550*time.Millisecond) {
			t.Fatal("the holder of a retryable recording left")
		}
		l.holders.refuse.Store(false)
		if v := l.user(t, target, "start"); v.ID != id || v.Status != "recording" {
			t.Fatalf("retry: %+v", v)
		}
	})
}

// The clock runs from the last accepted row; a pending row, an unsaved state
// or an open link pass stops it.
func TestIdleClock(t *testing.T) {
	setHolderIdle(t, time.Minute)
	ended := time.Now()
	settled := State{Status: "interrupted", Suppressed: true, Error: "target ended", Segments: []Segment{{Number: 1, Launched: true, Ended: &ended}}}
	rows := activityAccounting{Accepted: 1}
	m := machine{state: settled, activity: func() activityAccounting { return rows }}
	past := func() { m.idleSince = time.Now().Add(-2 * time.Minute) }
	expect := func(what string, want bool) {
		t.Helper()
		if got := m.shouldExit(); got != want {
			t.Fatalf("%s: exit %v, want %v", what, got, want)
		}
	}
	expect("just interrupted", false)
	past()
	expect("idle", true)
	rows.Accepted = 2
	expect("late row", false)
	past()
	expect("idle after a late row", true)
	rows.Pending = 1
	expect("pending row", false)
	rows.Pending = 0
	past()
	expect("idle again", true)
	m.persistErr = errors.New("disk full")
	expect("unsaved state", false)
	m.persistErr = nil
	expect("saved: the clock restarts", false)
	past()
	m.links = &linkHolder{}
	expect("links not closed yet", false)
	closing := make(chan struct{})
	m.links.closing = closing
	expect("links closing", false)
	close(closing)
	past()
	expect("links closed", true)
	m.observer = &fakeObserver{done: make(chan struct{})}
	expect("owned capture", false)
}

func TestSettledInterruption(t *testing.T) {
	ended := time.Now()
	fresh := func() State {
		return State{Status: "interrupted", Suppressed: true, Error: "target ended", Segments: []Segment{{Number: 1, Launched: true, Ended: &ended}}}
	}
	if !settledInterruption(fresh()) {
		t.Fatal("a settled interruption is not recognised")
	}
	for name, change := range map[string]func(*State){
		"stopped":         func(v *State) { v.Status = "stopped" },
		"paused":          func(v *State) { v.Status = "paused" },
		"failed":          func(v *State) { v.Status = "failed" },
		"unsuppressed":    func(v *State) { v.Suppressed = false },
		"pending intent":  func(v *State) { v.Pending = "stop" },
		"no diagnostic":   func(v *State) { v.Error = "" },
		"no segment":      func(v *State) { v.Segments = nil },
		"capture alive":   func(v *State) { v.Segments[0].Ended = nil },
		"launch unproven": func(v *State) { v.Segments = append(v.Segments, Segment{Number: 2}) },
		"holder loss":     func(v *State) { v.Status = "paused"; markHolderLoss(v) },
	} {
		v := fresh()
		change(&v)
		if settledInterruption(v) {
			t.Errorf("%s counts as settled", name)
		}
	}
}

// Late rows are recorded and extend the stay; all accepted ones are durable.
func TestIdleHolderRecordsLateActivity(t *testing.T) {
	setHolderIdle(t, 700*time.Millisecond)
	store := testStore(t)
	observer := endedObserver()
	state, dir, finished := listHolder(t, store, listTarget("late"), observer)
	observer.complete()
	awaitStatus(t, dir, "interrupted")
	begun, last := time.Now(), time.Now()
	accepted := 0
	for time.Since(begun) < 1500*time.Millisecond {
		if e := idleActivity(store, state.ID, fmt.Sprintf("row-%d", accepted)); e != nil {
			t.Fatalf("row %d after %s: %v", accepted, time.Since(begun), e)
		}
		accepted++
		last = time.Now()
		time.Sleep(100 * time.Millisecond)
	}
	expectIdleExit(t, finished)
	if stayed := time.Since(last); stayed < 300*time.Millisecond {
		t.Errorf("left %s after the last row", stayed)
	}
	_, rows := indexEntries(t, dir)
	if len(rows) != accepted {
		t.Errorf("%d rows stored, %d accepted", len(rows), accepted)
	}
}

// Commands racing the exit get the one right answer, from either side.
func TestIdleHolderExitRacesCommands(t *testing.T) {
	setHolderIdle(t, 300*time.Millisecond)
	store := testStore(t)
	self := neverExecuted(t, store.Root)
	observer := endedObserver()
	state, dir, finished := listHolder(t, store, listTarget("race"), observer)
	observer.complete()
	want := awaitStatus(t, dir, "interrupted")
	disk := stateFile(t, dir)
	quit := make(chan struct{})
	var wg sync.WaitGroup
	for command, wantErr := range map[string]string{"status": "", "ensure": "", "pause": errTargetEnded.Error(), "resume": "recording is interrupted; no implicit recovery"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-quit:
					return
				default:
				}
				got := idleAnswerOf(store.Control(context.Background(), state.Target, command, self, ""))
				if got.Err != wantErr || !reflect.DeepEqual(got.State, want) {
					t.Errorf("%s: %+v", command, got)
					return
				}
			}
		}()
	}
	expectIdleExit(t, finished)
	time.Sleep(100 * time.Millisecond)
	close(quit)
	wg.Wait()
	if !bytes.Equal(stateFile(t, dir), disk) {
		t.Error("state rewritten differently")
	}
}

// A holder killed while it leaves writes nothing on the way out: its stale
// sockets answer like missing ones.
func TestIdleHolderKilledWhileLeaving(t *testing.T) {
	store := testStore(t)
	state, dir := lostHolderRecording(t, store, "killed", "interrupted")
	ended := state.Segments[0].Started.Add(time.Second)
	state.Error, state.Segments[0].Ended = errTargetEnded.Error(), &ended
	if e := store.save(state); e != nil {
		t.Fatal(e)
	}
	listStaleSocket(t, dir)
	disk := stateFile(t, dir)
	for command, wantErr := range map[string]string{"status": "", "stop": errTargetEnded.Error()} {
		if got := idleAnswerOf(store.ControlBound(state.ID, command)); got.Err != wantErr || !reflect.DeepEqual(got.State, state) {
			t.Errorf("%s: %+v", command, got)
		}
	}
	if !bytes.Equal(stateFile(t, dir), disk) {
		t.Error("state rewritten")
	}
}

// A deleted library releases the holder that was left behind in it.
func TestIdleHolderLeavesDeletedLibrary(t *testing.T) {
	setHolderIdle(t, 400*time.Millisecond)
	store := testStore(t)
	observer := endedObserver()
	_, dir, finished := listHolder(t, store, listTarget("deleted"), observer)
	observer.complete()
	awaitStatus(t, dir, "interrupted")
	if e := os.RemoveAll(store.Root); e != nil {
		t.Fatal(e)
	}
	expectIdleExit(t, finished)
	if _, e := os.Lstat(store.Root); !errors.Is(e, os.ErrNotExist) {
		t.Errorf("the library came back: %v", e)
	}
}

// The supervisor recreates a recording the same way with and without a holder.
func TestIdleHolderExitKeepsRecreate(t *testing.T) {
	for _, gone := range []bool{false, true} {
		t.Run(map[bool]string{false: "holder", true: "no holder"}[gone], func(t *testing.T) {
			setHolderIdle(t, map[bool]time.Duration{false: time.Hour, true: 100 * time.Millisecond}[gone])
			l := newSupervisedLibrary(t)
			target := fakeTarget("recreate")
			first := l.user(t, target, "start")
			l.holders.endSession(first.ID)
			dir, _ := l.store.dir(first.ID)
			linkWait(t, "the interruption", func() bool {
				v, e := l.store.read(first.ID)
				return e == nil && settledInterruption(v)
			})
			if gone && !l.holders.exited(first.ID, 10*time.Second) {
				t.Fatal("holder stayed")
			}
			disk := stateFile(t, dir)
			v, e := l.control.Recreate(context.Background(), target)
			if e != nil || v.ID == first.ID || v.Status != "recording" || l.recordings(t) != 2 {
				t.Fatalf("recreate: %+v %v", v, e)
			}
			if !l.holders.exited(first.ID, 10*time.Second) {
				t.Fatal("superseded holder stayed")
			}
			if !bytes.Equal(stateFile(t, dir), disk) {
				t.Error("superseded state rewritten differently")
			}
		})
	}
}

// By the time the holder has left, its parents hold no open link to it.
func TestIdleHolderClosesParentLinksFirst(t *testing.T) {
	setHolderIdle(t, 0)
	captureHolderNotes(t)
	setLinkEnvironment(t, map[string]string{"ZELLIJ_SESSION_NAME": "child", linkParentEnv: "parent"})
	store := indexLibrary(t)
	pb := &linkBackend{placementBackend{fakeBackend: fakeBackend{target: linkTarget("parent")}}}
	ps, pdir, _ := indexHolderFixture(t, store, linkTarget("parent"), pb, nil)
	linkControl(t, pdir, "start")
	pb.current().with(t, int64(time.Second), nil)
	cb := &linkBackend{placementBackend{fakeBackend: fakeBackend{target: linkTarget("child")}}}
	_, cdir, cended := indexHolderFixture(t, store, linkTarget("child"), cb, nil)
	linkControl(t, cdir, "start")
	var m links.Manifest
	linkWait(t, "the automatic link", func() bool { m, _, _ = links.Read(store.Root, ps.state.ID); return len(m.Links) == 1 })
	cb.current().fakeObserver.Stop(context.Background())
	expectIdleExit(t, cended)
	if m, _, _ = links.Read(store.Root, ps.state.ID); m.Links[0].StopAnchor == nil || m.Links[0].StopAnchor.Seq == nil {
		t.Fatalf("link left open: %+v", m.Links[0])
	}
}

// recoverEndpoint is a holder's control socket: it notes every command, answers
// with the state on disk and is gone from the process table once stopped.
func recoverEndpoint(t *testing.T, f *visualFixture, grant bool) (observe offlineObservation, commands func() string) {
	t.Helper()
	ln, e := net.Listen("unix", filepath.Join(f.dir, "control.sock"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { ln.Close() })
	var gone atomic.Bool
	var mu sync.Mutex
	var seen []string
	go func() {
		for {
			conn, e := ln.Accept()
			if e != nil {
				return
			}
			var req request
			_ = json.NewDecoder(io.LimitReader(conn, 1024)).Decode(&req)
			mu.Lock()
			seen = append(seen, req.Command)
			mu.Unlock()
			if grant {
				_ = json.NewEncoder(conn).Encode(response{State: f.state, Error: f.state.Error})
				time.AfterFunc(100*time.Millisecond, func() { gone.Store(true) })
			} else {
				_ = json.NewEncoder(conn).Encode(response{Error: "invalid holder token"})
			}
			conn.Close()
		}
	}()
	observe = absentObservation()
	absent := observe.identity
	observe.identity = func(pid int) (ProcessIdentity, error) {
		if pid == f.state.Holder.PID && !gone.Load() {
			return f.state.Holder, nil
		}
		return absent(pid)
	}
	return observe, func() string { mu.Lock(); defer mu.Unlock(); return strings.Join(seen, " ") }
}

// recover does not wait for the idle exit: it releases the holder of a settled
// interruption, and nothing else.
func TestRecoverReleasesSettledHolder(t *testing.T) {
	const refusal = "not-checked-active-or-uncertain"
	t.Run("settled", func(t *testing.T) {
		f := pausedVisual(t, offlineIdentity)
		settleFixture(t, f)
		observe, commands := recoverEndpoint(t, f, true)
		r, e := recoverRecording(context.Background(), f.root, f.state.ID, recoverDefaults(), observe)
		if e != nil || !r.Sealed || !r.RemovedDirectory || commands() != "stop" {
			t.Fatalf("%+v %v; asked %q", r, e, commands())
		}
	})
	t.Run("holder refuses", func(t *testing.T) {
		f := pausedVisual(t, offlineIdentity)
		settleFixture(t, f)
		observe, commands := recoverEndpoint(t, f, false)
		disk := stateFile(t, f.dir)
		if r, e := recoverRecording(context.Background(), f.root, f.state.ID, recoverDefaults(), observe); e == nil || !strings.Contains(e.Error(), refusal) || commands() != "stop" {
			t.Fatalf("%+v %v; asked %q", r, e, commands())
		}
		if sealed, _ := filepath.Glob(filepath.Join(f.root, "*.areel")); len(sealed) != 0 || !bytes.Equal(stateFile(t, f.dir), disk) {
			t.Fatalf("refusal changed the library: %v", sealed)
		}
	})
	for name, change := range map[string]func(*State){
		"paused":        func(v *State) { v.Status, v.Error = "paused", "" },
		"failed":        func(v *State) { v.Status = "failed" },
		"recording":     func(v *State) { v.Status, v.Suppressed, v.Error = "recording", false, "" },
		"capture alive": func(v *State) { v.Segments[0].Ended = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := pausedVisual(t, offlineIdentity)
			settleFixture(t, f)
			change(&f.state)
			f.save(t)
			observe, commands := recoverEndpoint(t, f, true)
			if r, e := recoverRecording(context.Background(), f.root, f.state.ID, recoverDefaults(), observe); e == nil || !strings.Contains(e.Error(), refusal) || commands() != "" {
				t.Fatalf("%+v %v; asked %q", r, e, commands())
			}
		})
	}
}
