package reel

import (
	"fmt"
	"time"

	"github.com/self-deprecated/agent-reel/internal/castexport"
	"github.com/self-deprecated/agent-reel/internal/visualcapture"
)

// followInterval is how often a recording segment looks for a reason to
// re-observe its target's effective geometry, and so the shortest time between
// two re-observations.
const followInterval = 1500 * time.Millisecond

// followFallback is the longest a segment goes without a re-observation. It
// bounds how late any size change is followed, whatever the view shows.
const followFallback = 5 * time.Second

// followLooks is how many re-observations, one interval apart, follow the last
// activity. More than one, because a busy server may answer with the old size
// or not at all just after it redrew for a new one.
const followLooks = 3

// followPace decides when a segment re-observes its target: every interval
// while the recorder's view shows activity and for followLooks after it, else
// every fallback. A wrong guess therefore costs at most the fallback, and never
// more queries than one per interval.
type followPace struct {
	activity           func() int64 // changes whenever the view did something
	interval, fallback time.Duration

	seen    int64     // activity at the latest look
	looks   int       // re-observations since activity
	last    time.Time // latest re-observation
	failing bool      // it failed
}

func newFollowPace(activity func() int64, now time.Time) *followPace {
	return &followPace{activity: activity, interval: followInterval, fallback: followFallback, seen: activity(), last: now}
}

// due reports whether to re-observe now. Activity is read first, so what
// happens during the re-observation is noticed at the next look.
func (p *followPace) due(now time.Time) bool {
	if n := p.activity(); n != p.seen {
		p.seen, p.looks = n, 0
	}
	wait := p.interval
	if p.looks >= followLooks {
		wait = p.fallback
	}
	// Looks are an interval apart give or take the ticker's jitter, which must
	// not put one off to the next look.
	if now.Sub(p.last) < wait-p.interval/2 {
		return false
	}
	p.last = now
	p.looks++
	return true
}

// answered takes the outcome of a re-observation. One that newly fails counts as
// activity: it may have missed a size change, so it is repeated soon.
func (p *followPace) answered(err error) {
	if err != nil && !p.failing {
		p.looks = 0
	}
	p.failing = err != nil
}

// viewChanges is activity for a backend that repaints its views when queried,
// where output alone proves nothing: it counts the calls that find other cells
// or another size than the call before. A repaint that ends where it began does
// not count, whatever it showed on the way.
func viewChanges(view func() castexport.Screen) func() int64 {
	var last castexport.Screen
	var changes int64
	return func() int64 {
		now := view()
		now.Cursor = last.Cursor
		if !now.Equal(last) {
			last = now
			changes++
		}
		return changes
	}
}

// followReasonMax bounds a persisted hold reason.
const followReasonMax = 256

// GeometryFollow is a segment's account of following its target's effective
// geometry while it records. Current is the size the recorder PTY has now.
// Resizes counts applied changes. Held counts episodes in which a
// re-observation was not usable (an unsupported view such as clients on
// different tabs or no client, a failed query, or a size the visual store
// refuses) and the capture kept Current instead; LastHeld and LastHeldAt
// describe the latest such episode.
type GeometryFollow struct {
	Current    Geometry   `json:"current"`
	Resizes    int        `json:"resizes"`
	Held       int        `json:"held"`
	LastHeld   string     `json:"lastHeld,omitempty"`
	LastHeldAt *time.Time `json:"lastHeldAt,omitempty"`
	holding    string     // reason of the episode in progress; "" when following
}

// consider takes one re-observation and reports whether the capture should
// resize to g. An error, or a geometry outside what the visual store accepts,
// holds the current size. A hold is counted once per episode: repeated
// observations with the same reason extend it.
func (f *GeometryFollow) consider(g Geometry, err error, at time.Time) bool {
	if err == nil && !visualcapture.SupportedGeometry(g.Columns, g.Rows) {
		err = fmt.Errorf("geometry %dx%d is outside what visual recording supports (1-512 per dimension, at most 32768 cells)", g.Columns, g.Rows)
	}
	if err != nil {
		f.hold(err, at)
		return false
	}
	f.holding = ""
	return g != f.Current
}

// hold records that the capture kept Current.
func (f *GeometryFollow) hold(err error, at time.Time) {
	reason := err.Error()
	if len(reason) > followReasonMax {
		reason = reason[:followReasonMax]
	}
	if reason == f.holding {
		return
	}
	f.holding = reason
	f.Held++
	f.LastHeld = reason
	when := at.UTC()
	f.LastHeldAt = &when
}

// applied records a completed resize.
func (f *GeometryFollow) applied(g Geometry) {
	f.Current = g
	f.Resizes++
}
