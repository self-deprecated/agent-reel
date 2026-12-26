package visualcapture

import (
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
	stall := Defaults().StallAge
	for _, tc := range []struct {
		name  string
		after time.Duration // idle time before a line is received
		begin func(*Capture)
	}{
		{"just after a look", 10*time.Second + time.Millisecond, func(c *Capture) { c.buffered.Store(true) }},
		{"just before a look", 10*time.Second - time.Millisecond, func(c *Capture) { c.buffered.Store(true) }},
		{"before the first look", time.Millisecond, func(c *Capture) { c.buffered.Store(true) }},
		{"blocked commit", 10*time.Second + time.Millisecond, func(c *Capture) { c.working.Store(true) }},
		{"right after a commit", 10*time.Second + time.Millisecond, func(c *Capture) { c.commits.Add(1); c.buffered.Store(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := watched()
				time.Sleep(tc.after)
				tc.begin(c)
				began := time.Now()
				<-c.failed
				if age := time.Since(began); age < stall || age > stall+stall/20 {
					t.Fatalf("stall declared after %s, want %s to a twentieth more", age, stall)
				}
				if storageStage(c.Err()) != "backlog" {
					t.Fatalf("stall error %v", c.Err())
				}
			})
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
