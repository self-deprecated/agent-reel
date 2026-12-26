package visualcapture

import (
	"fmt"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

// watched runs only the watchdog, on synctest's clock, over the inputs the
// pipeline would set. It counts the looks that found nothing in progress.
func watched() (c *Capture, looks *int) {
	c = &Capture{limits: Defaults(), done: make(chan struct{}), failed: make(chan struct{}), cancel: func() {}}
	looks = new(int)
	go c.watchdog(func() int { *looks++; return 0 })
	return c, looks
}

func TestWatchdogTimesAStallFromPendingWork(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after time.Duration // before the work that stalls; a look comes every 750 ms
		busy  bool          // earlier work is pending until then
		begin func(*Capture)
	}{
		{"just after a look", 12*time.Second + time.Millisecond, false, func(c *Capture) { c.buffered.Store(true) }},
		{"just before a look", 12*time.Second - time.Millisecond, false, func(c *Capture) { c.buffered.Store(true) }},
		{"before the first look", time.Millisecond, false, func(c *Capture) { c.buffered.Store(true) }},
		{"blocked commit", 12*time.Second + time.Millisecond, false, func(c *Capture) { c.working.Store(true) }},
		{"commit just after a look", 12*time.Second + time.Millisecond, true, func(c *Capture) { c.commits.Add(1) }},
		{"commit just before a look", 12*time.Second - time.Millisecond, true, func(c *Capture) { c.commits.Add(1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := watched()
				c.buffered.Store(tc.busy)
				time.Sleep(tc.after)
				tc.begin(c)
				began := time.Now()
				<-c.failed
				expectStallAge(t, began)
				if storageStage(c.Err()) != "backlog" {
					t.Fatalf("stall error %v", c.Err())
				}
			})
		})
	}
}

// A look that ran late does not bring the next ones closer: a stall is timed from
// when the work was seen, here the end of a look held up for that long.
func TestWatchdogLateLookDoesNotHurryAStall(t *testing.T) {
	stall := Defaults().StallAge
	for _, late := range []time.Duration{time.Millisecond, stall/stallLooks - time.Millisecond, stall, 10 * stall} {
		synctest.Test(t, func(t *testing.T) {
			c := &Capture{limits: Defaults(), done: make(chan struct{}), failed: make(chan struct{}), cancel: func() {}}
			looks, seen := 0, time.Time{}
			go c.watchdog(func() int {
				if looks++; looks < 5 {
					return 0
				}
				if looks == 5 {
					time.Sleep(late)
					seen = time.Now()
				}
				return 1
			})
			<-c.failed
			expectStallAge(t, seen)
		})
	}
}

func TestWatchdogCommitsPostponeAStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := watched()
		c.buffered.Store(true)
		for range 20 { // each commit lands just before the stall would
			time.Sleep(Defaults().StallAge - time.Millisecond)
			c.commits.Add(1)
		}
		if err := c.Err(); err != nil {
			t.Fatalf("progress declared a stall: %v", err)
		}
		close(c.done)
	})
}

func TestIdleWatchdogLooksRarely(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, looks := watched()
		time.Sleep(time.Minute + time.Millisecond)
		close(c.done)
		synctest.Wait()
		if *looks != 80 {
			t.Fatalf("idle watchdog looked %d times in a minute, want 80", *looks)
		}
	})
}

// A process that did not run cannot have committed. Here the watchdog's own look
// blocks for as long as the process would be frozen, with work pending.
func TestWatchdogDoesNotCountAFreeze(t *testing.T) {
	stall := Defaults().StallAge
	for _, frozen := range []time.Duration{stall / 3, stall, 4 * stall, 1000 * stall} {
		for _, commits := range []bool{true, false} {
			synctest.Test(t, func(t *testing.T) {
				c := &Capture{limits: Defaults(), done: make(chan struct{}), failed: make(chan struct{}), cancel: func() {}}
				looks, thawed := 0, make(chan struct{})
				go c.watchdog(func() int {
					if looks++; looks == 5 {
						time.Sleep(frozen)
						close(thawed)
					}
					return 1
				})
				<-thawed
				began := time.Now()
				time.Sleep(stall / 2)
				if err := c.Err(); err != nil {
					t.Fatalf("a freeze of %s was declared a stall: %v", frozen, err)
				}
				if commits {
					c.commits.Add(1)
					time.Sleep(stall - time.Millisecond) // a stall is due from here
					if err := c.Err(); err != nil {
						t.Fatalf("a commit after a freeze of %s did not count: %v", frozen, err)
					}
					close(c.done)
					return
				}
				<-c.failed // a stall that goes on after the freeze is still one
				if age := time.Since(began); age > stall {
					t.Fatalf("a stall after a freeze of %s was declared after %s, want at most %s", frozen, age, stall)
				}
			})
		}
	}
}

// startByHand returns a capture whose pipeline the test runs itself, with the
// header committed.
func startByHand(t *testing.T, limits Limits) (*Capture, Config) {
	t.Helper()
	cfg := config(recordingDir(t), 1, limits)
	c, err := newCapture(cfg, fakes(newFakeTerminal(20, 4), nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.release)
	if err := c.line([]byte(castHeader(20, 4))); err != nil {
		t.Fatal(err)
	}
	return c, cfg
}

// Records older than StallAge because nothing ran are committed by the next
// flush, not refused. A stuck pipeline never gets to a flush; that is
// TestSlowStorageBacklogIsNeverAcknowledged.
func TestFlushCommitsWorkOlderThanStallAge(t *testing.T) {
	limits := testLimits()
	limits.StallAge = limits.FlushAge + time.Nanosecond
	c, cfg := startByHand(t, limits)
	if err := c.line([]byte(castEvent("0.5", "o", "pending"))); err != nil {
		t.Fatal(err)
	}
	if st := c.store.Stats(); st.Pending == 0 {
		t.Fatal("nothing pending")
	}
	c.limits.FlushAge, c.limits.StallAge = time.Nanosecond, 2*time.Nanosecond
	if err := c.flushDue(); err != nil {
		t.Fatalf("old work refused: %v", err)
	}
	if st := c.Stats(); st.Pending != 0 || st.Views != 2 {
		t.Fatalf("old work not committed: %+v", st)
	}
	matches(t, loadAck(t, cfg.Acknowledged), snapshot(t, cfg.Store))
}

// A block of lines that takes longer than FlushAge is committed on the way: the
// ticker is only looked at between blocks.
func TestSlowBlockCommitsWithoutTheTicker(t *testing.T) {
	c, _ := startByHand(t, testLimits())
	views := func(want int64) {
		t.Helper()
		if got := c.Stats().Views; got != want {
			t.Fatalf("%d views committed, want %d", got, want)
		}
	}
	for i, age := range []time.Duration{0, c.limits.FlushAge, 0} {
		c.pendingAt = c.pendingAt.Add(-age)
		if err := c.line([]byte(castEvent("0.5", "o", fmt.Sprint("line ", i)))); err != nil {
			t.Fatal(err)
		}
		views([]int64{1, 3, 3}[i]) // the third line starts a new wait
	}
}

// The store's commit is durable progress before the record is acknowledged.
func TestStoreCommitCountsBeforeItsAcknowledgement(t *testing.T) {
	c, _ := startByHand(t, testLimits())
	if err := c.line([]byte(castEvent("0.5", "o", "pending"))); err != nil {
		t.Fatal(err)
	}
	before := c.commits.Load()
	c.cfg.Acknowledged = filepath.Join(t.TempDir(), "missing", AcknowledgedName)
	if err := c.commit(false); storageStage(err) != "publish" {
		t.Fatalf("unwritable acknowledged record: %v", err)
	}
	if got := c.commits.Load() - before; got != 1 {
		t.Fatalf("progress counted %d times, want once for the store", got)
	}
}
