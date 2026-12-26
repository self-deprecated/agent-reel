package reel

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These tests exercise Hold's actual private control socket and return, without
// subprocess capture tools, PTYs, Zellij or any backend protocol exchange.
type holderTestBackend struct {
	fakeBackend
	observer Observer
}

func (b *holderTestBackend) Start(context.Context, Target, CaptureSpec) (Observer, error) {
	return b.observer, nil
}

type stopOutcomeObserver struct {
	*fakeObserver
	stopError      error
	completeOnStop bool
	stopCalls      atomic.Int32
	errCalls       atomic.Int32
	failure        atomic.Pointer[error] // reported before the observer is done
}

func (o *stopOutcomeObserver) Err() error {
	o.errCalls.Add(1)
	if e := o.failure.Load(); e != nil {
		return *e
	}
	return o.fakeObserver.Err()
}

func (o *stopOutcomeObserver) Stop(context.Context) error {
	o.stopCalls.Add(1)
	if o.completeOnStop {
		o.complete()
	}
	return o.stopError
}
func (o *stopOutcomeObserver) complete() { o.once.Do(func() { close(o.done) }) }

// setHolderHealth changes the health tick of the holders this test starts; call
// it before startTestHolder, whose cleanup ends the holder first.
func setHolderHealth(t *testing.T, d time.Duration) {
	t.Helper()
	old := holderHealth
	holderHealth = d
	t.Cleanup(func() { holderHealth = old })
}

func startTestHolder(t *testing.T, observer *stopOutcomeObserver) (*Store, State, string, <-chan error) {
	t.Helper()
	store := testStore(t)
	state, err := store.create(fakeTarget("holder-stop"))
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := store.dir(state.ID)
	finished := make(chan error, 1)
	go func() {
		finished <- Hold(store.Root, state.ID, &holderTestBackend{observer: observer})
		close(finished)
	}()
	t.Cleanup(func() {
		select {
		case <-finished:
			return
		default:
		}
		// On an assertion failure, finish only this fake observer and issue scoped
		// control cleanup. A second stop here is cleanup, never the tested exit path.
		observer.complete()
		_, _ = call(dir, "stop")
		select {
		case <-finished:
		case <-time.After(3 * time.Second):
			t.Error("test holder did not clean up")
		}
	})
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err = call(dir, "status"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("holder socket not ready", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	state, err = call(dir, "start")
	if err != nil {
		t.Fatal(err)
	}
	return store, state, dir, finished
}

// expectHolderExit requires the holder to end and to leave no accept goroutine.
// It looks at the whole process, so no other holder may be alive.
func expectHolderExit(t *testing.T, finished <-chan error) {
	t.Helper()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal("holder returned error", err)
		}
		// The goroutine may still be on its way out for an instant.
		stacks := make([]byte, 1<<20)
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
			n := runtime.Stack(stacks, true)
			if !bytes.Contains(stacks[:n], []byte("acceptControl")) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("holder left its accept goroutine:\n%s", stacks[:n])
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("holder stranded after one explicit stop")
	}
}
func expectHolderListening(t *testing.T, dir string, finished <-chan error) {
	t.Helper()
	select {
	case err := <-finished:
		t.Fatalf("holder exited without completed explicit stop: %v", err)
	case <-time.After(2*holderHealth + 50*time.Millisecond): // more than two periodic refreshes
	}
	if _, err := call(dir, "status"); err != nil {
		t.Fatal("holder no longer accepts status", err)
	}
}

// expectHolderAsleep waits for the test's one holder to reach its select and
// requires it to stay there, whichever channel could keep waking it. Its health
// tick must be out of reach. An earlier test's holder may still be on its way
// out; only looks that find a single holder count.
func expectHolderAsleep(t *testing.T) {
	t.Helper()
	stacks := make([]byte, 1<<20)
	deadline := time.Now().Add(3 * time.Second)
	for asleep := 0; asleep < 50; time.Sleep(time.Millisecond) {
		var holders []string
		for stack := range strings.SplitSeq(string(stacks[:runtime.Stack(stacks, true)]), "\n\n") {
			if strings.Contains(stack, ".holdWithActivity(") {
				holders = append(holders, stack)
			}
		}
		all := strings.Join(holders, "\n\n")
		state, _, _ := strings.Cut(all, "\n")
		switch {
		case len(holders) == 1 && strings.Contains(state, "[select"):
			asleep++
		case len(holders) > 1 && time.Now().Before(deadline):
			asleep = 0
		case asleep > 0 || time.Now().After(deadline):
			t.Fatalf("holder is awake with nothing to do, gone, or not the only one:\n%s", all)
		}
	}
}
func expectInterruptedEvidence(t *testing.T, state State, wantError string, ended bool) {
	t.Helper()
	if state.Status != "interrupted" || !state.Suppressed || state.Error != wantError {
		t.Fatalf("interruption lost: %+v", state)
	}
	if len(state.Segments) != 1 || !state.Segments[0].Launched || state.Segments[0].Error != wantError || (state.Segments[0].Ended != nil) != ended {
		t.Fatalf("segment completion evidence incorrect: %+v", state.Segments)
	}
	if len(state.Events) != 1 || state.Events[0].Kind != "start" {
		t.Fatalf("fabricated clean lifecycle event: %+v", state.Events)
	}
}

func TestHolderExitsAfterOneCompletedStopError(t *testing.T) {
	stopErr := errors.New("cast finalization failed")
	observer := &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{}), err: stopErr}, stopError: stopErr, completeOnStop: true}
	store, state, dir, finished := startTestHolder(t, observer)
	response, err := call(dir, "stop")
	if err == nil || err.Error() != stopErr.Error() {
		t.Fatalf("stop error not returned: %v", err)
	}
	expectInterruptedEvidence(t, response, stopErr.Error(), true)
	expectHolderExit(t, finished) // no second command needed to release the holder
	stored, err := store.read(state.ID)
	if err != nil {
		t.Fatal(err)
	}
	expectInterruptedEvidence(t, stored, stopErr.Error(), true)
	if observer.stopCalls.Load() != 1 {
		t.Fatal("observer received repeated stop")
	}
}

func TestHolderRetainsTimedOutObserverThenExitsOnDelayedDone(t *testing.T) {
	setHolderHealth(t, 250*time.Millisecond)
	observer := &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{})}, stopError: context.DeadlineExceeded}
	store, state, dir, finished := startTestHolder(t, observer)
	response, err := call(dir, "stop")
	if err == nil || err.Error() != context.DeadlineExceeded.Error() {
		t.Fatalf("stop timeout not returned: %v", err)
	}
	expectInterruptedEvidence(t, response, context.DeadlineExceeded.Error(), false)
	expectHolderListening(t, dir, finished)
	stored, err := store.read(state.ID)
	if err != nil {
		t.Fatal(err)
	}
	expectInterruptedEvidence(t, stored, context.DeadlineExceeded.Error(), false)
	// Completing the observer is the only action after that one stop. In
	// particular, no status/stop request drives the periodic-refresh exit path.
	observer.complete()
	expectHolderExit(t, finished)
	stored, err = store.read(state.ID)
	if err != nil {
		t.Fatal(err)
	}
	expectInterruptedEvidence(t, stored, context.DeadlineExceeded.Error(), true)
	if observer.stopCalls.Load() != 1 {
		t.Fatal("delayed completion caused another Stop")
	}
}

func TestHolderPauseOrUnsolicitedDeathDoesNotRequestExit(t *testing.T) {
	setHolderHealth(t, 250*time.Millisecond)
	for _, mode := range []string{"pause", "pause-error", "unsolicited"} {
		t.Run(mode, func(t *testing.T) {
			failure := errors.New("observer failed")
			observer := &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{})}, completeOnStop: true}
			if mode != "pause" {
				observer.stopError = failure
				observer.err = failure
			}
			_, _, dir, finished := startTestHolder(t, observer)
			var state State
			var err error
			if mode == "unsolicited" {
				observer.complete()
				state, err = call(dir, "status")
				if err != nil {
					t.Fatal(err)
				}
			} else {
				state, err = call(dir, "pause")
				if (err != nil) != (mode == "pause-error") {
					t.Fatalf("unexpected pause result: %v", err)
				}
			}
			if mode == "pause" {
				if state.Status != "paused" || !state.Suppressed || len(state.Events) != 2 || state.Events[1].Kind != "pause" {
					t.Fatalf("pause changed: %+v", state)
				}
			} else {
				expectInterruptedEvidence(t, state, failure.Error(), true)
			}
			expectHolderListening(t, dir, finished)
			// Only this subsequent explicit stop authorizes holder shutdown.
			state, err = call(dir, "stop")
			if mode == "pause" {
				if err != nil || state.Status != "stopped" {
					t.Fatalf("paused stop failed: %+v %v", state, err)
				}
			} else {
				if err == nil {
					t.Fatal("interrupted stop fabricated success")
				}
				expectInterruptedEvidence(t, state, failure.Error(), true)
			}
			expectHolderExit(t, finished)
		})
	}
}

// With the health tick out of reach, only the observer's end can wake the
// holder: it records the interruption, and exits after a stop that timed out.
func TestHolderWakesOnObserverEndWithoutHealthTick(t *testing.T) {
	setHolderHealth(t, time.Hour)
	t.Run("unsolicited", func(t *testing.T) {
		observer := &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{})}, completeOnStop: true}
		store, state, dir, finished := startTestHolder(t, observer)
		observer.complete()
		deadline := time.Now().Add(3 * time.Second)
		for {
			stored, err := store.read(state.ID) // never a command, which would refresh
			if err == nil && stored.Status == "interrupted" {
				expectInterruptedEvidence(t, stored, "observer ended without requested pause/stop", true)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("observer end not recorded: %+v %v", stored, err)
			}
			time.Sleep(5 * time.Millisecond)
		}
		// The observer's closed Done must not keep the loop awake.
		expectHolderAsleep(t)
		if _, err := call(dir, "stop"); err == nil {
			t.Fatal("interrupted stop fabricated success")
		}
		expectHolderExit(t, finished)
	})
	t.Run("pending stop", func(t *testing.T) {
		observer := &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{})}, stopError: &shutdownPending{context.DeadlineExceeded}}
		_, _, dir, finished := startTestHolder(t, observer)
		if _, err := call(dir, "stop"); err == nil {
			t.Fatal("pending stop reported completion")
		}
		observer.complete()
		expectHolderExit(t, finished)
	})
}

// A state that cannot be written neither keeps the holder awake nor is lost: the
// next look writes it. Here the looks are commands, the tick is out of reach.
func TestHolderSleepsWhileStateCannotBeWritten(t *testing.T) {
	setHolderHealth(t, time.Hour)
	observer := &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{})}, completeOnStop: true}
	store, state, dir, finished := startTestHolder(t, observer)
	path, saved := filepath.Join(dir, "state.json"), filepath.Join(dir, "state.saved.json")
	// A directory in its place: the holder's rename fails.
	if err := errors.Join(os.Rename(path, saved), os.Mkdir(path, 0700)); err != nil {
		t.Fatal(err)
	}
	// Also after a failure below, before startTestHolder's cleanup stops the
	// holder: a stop whose state cannot be written does not end it.
	restore := sync.OnceValue(func() error { return errors.Join(os.Remove(path), os.Rename(saved, path)) })
	t.Cleanup(func() {
		if err := restore(); err != nil {
			t.Error(err)
		}
	})
	failure := errors.New("capture failed while its observer runs")
	observer.failure.Store(&failure)
	if _, err := call(dir, "status"); err == nil || !strings.Contains(err.Error(), "state persistence failed") {
		t.Fatalf("failed state write hidden: %v", err)
	}
	expectHolderAsleep(t)
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := call(dir, "status"); err != nil {
		t.Fatal("state write not retried", err)
	}
	stored, err := store.read(state.ID)
	if err != nil {
		t.Fatal(err)
	}
	expectInterruptedEvidence(t, stored, failure.Error(), false)
	if _, err = call(dir, "stop"); err == nil {
		t.Fatal("failed capture stopped cleanly")
	}
	expectHolderExit(t, finished)
}

// An idle holder reads its observer once per health tick, not more. Load can
// only make it read less often, except for one tick already due at the start.
func TestIdleHolderWakesOncePerHealthTick(t *testing.T) {
	observer := &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{})}, completeOnStop: true}
	_, _, dir, finished := startTestHolder(t, observer)
	began, calls := time.Now(), observer.errCalls.Load()
	time.Sleep(2200 * time.Millisecond)
	reads, limit := observer.errCalls.Load()-calls, int32(time.Since(began)/holderHealth)+2
	if reads < 1 || reads > limit {
		t.Fatalf("idle holder read its observer %d times in %s, want 1 to %d", reads, time.Since(began), limit)
	}
	if _, err := call(dir, "stop"); err != nil {
		t.Fatal(err)
	}
	expectHolderExit(t, finished)
}

func TestHolderSurvivesClientsThatSendNothing(t *testing.T) {
	observer := &stopOutcomeObserver{fakeObserver: &fakeObserver{done: make(chan struct{})}, completeOnStop: true}
	_, _, dir, finished := startTestHolder(t, observer)
	for range 100 {
		conn, err := net.Dial("unix", filepath.Join(dir, "control.sock"))
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
	}
	if state, err := call(dir, "status"); err != nil || state.Status != "recording" {
		t.Fatalf("status after empty connections: %+v %v", state, err)
	}
	if _, err := call(dir, "stop"); err != nil {
		t.Fatal(err)
	}
	expectHolderExit(t, finished)
}

// stopAccepting must end the goroutine and close what it holds, whichever of
// its three waits it is in.
func TestAcceptControlLeavesNothingBehind(t *testing.T) {
	listen := func(t *testing.T) (net.Listener, string) {
		path := filepath.Join(testStore(t).Root, "c.sock")
		ln, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		return ln, path
	}
	ended := func(t *testing.T, stop func()) {
		t.Helper()
		done := make(chan struct{})
		go func() { stop(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("accept goroutine still running")
		}
	}
	t.Run("accepting", func(t *testing.T) {
		ln, path := listen(t)
		_, stop := acceptControl(ln)
		ended(t, stop)
		if conn, err := net.Dial("unix", path); err == nil {
			_ = conn.Close()
			t.Fatal("listener still open")
		}
	})
	t.Run("connection not taken", func(t *testing.T) {
		ln, path := listen(t)
		_, stop := acceptControl(ln)
		conn, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ended(t, stop)
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err = conn.Read(make([]byte, 1)); err == nil || isTimeout(err) {
			t.Fatalf("untaken connection left open: %v", err)
		}
	})
	t.Run("listener failed", func(t *testing.T) {
		ln, _ := listen(t)
		accepts, stop := acceptControl(ln)
		_ = ln.Close()
		if a := <-accepts; !errors.Is(a.err, net.ErrClosed) || a.conn != nil {
			t.Fatalf("listener failure not reported: %+v", a)
		}
		ended(t, stop)
	})
}
