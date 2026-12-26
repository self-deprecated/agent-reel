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

// followFallback is about the longest a segment goes without a re-observation,
// whatever its view shows.
const followFallback = 30 * time.Second

// followLooks is how many queries in a row may find the same size, or fail, one
// interval apart, before they back off. On a loaded machine a query can time
// out or answer with the old size just when a size change is waiting.
const followLooks = 6

// followActivity counts what the recorder's view of the target received. A
// size change makes the backend redraw the view, so a view that received
// nothing needs no query. Changes is evidence by itself. Repaints, when set,
// counts output that may only be the backend's answer to a query: Zellij
// repaints every view when queried, by this recorder or anyone else.
type followActivity struct {
	Changes  func() int64
	Repaints func() int64
}

// viewChanges counts the calls that find other cells or another size than the
// call before. A repaint that ends where it began does not count, whatever it
// showed on the way: a floating pane is drawn over the pane below it.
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

// followPace decides when a segment re-observes its target.
type followPace struct {
	activity           followActivity
	interval, fallback time.Duration

	changes, repaints int64         // counts already acted on
	settling          bool          // the last query's own repaint may still arrive
	last              time.Time     // latest query
	poll              time.Duration // from last to a query without any activity
	repainted         time.Time     // latest query made for a repaint alone
	repaintWait       time.Duration // from repainted to the next such query
	forRepaint        bool          // the latest query is one
	looks             int           // answers since the last wake that found the same size
	failures          int           // failed queries in a row
}

func newFollowPace(a followActivity, interval, fallback time.Duration, now time.Time) *followPace {
	// changes starts below any count, so the first look queries.
	return &followPace{activity: a, interval: interval, fallback: fallback, changes: -1, last: now}
}

// due reports whether to query now. The counters are read before the query, so
// activity during it is looked at again.
func (p *followPace) due(now time.Time) bool {
	changes, repaints := p.activity.Changes(), int64(0)
	if p.activity.Repaints != nil {
		repaints = p.activity.Repaints()
	}
	if p.settling {
		p.settling, p.repaints = false, repaints
	}
	// Looks are an interval apart give or take the ticker's jitter, which must
	// not make a wait one look longer.
	passed := func(wait time.Duration, since time.Time) bool { return now.Sub(since) >= wait-p.interval/2 }
	changed := changes != p.changes
	repaint := repaints != p.repaints && passed(p.repaintWait, p.repainted)
	if !changed && !repaint && !passed(p.wait(), p.last) {
		return false
	}
	// A lone repaint is as good as a change. One soon after a query may be that
	// query's, late, and frequent ones other recorders', which must not keep
	// each other going.
	if changed || repaint && passed(4*p.interval, p.last) && passed(2*p.fallback, p.repainted) {
		p.wake()
	}
	p.forRepaint = repaint && !changed
	p.changes, p.repaints, p.last = changes, repaints, now
	return true
}

// wait is how long after the latest query the next one is due without any
// activity. A failed query is retried without forgetting how long the target
// was idle: a loaded server may fail every few queries.
func (p *followPace) wait() time.Duration {
	if p.failures == 0 {
		return p.poll
	}
	return min(p.interval<<min(max(p.failures-followLooks, 0), 10), p.fallback)
}

// wake starts the quick looks over.
func (p *followPace) wake() {
	p.poll, p.looks, p.failures = p.interval, 0, 0
	p.repainted, p.repaintWait = time.Time{}, 0
}

// queried takes the outcome of the query that due asked for. One whose own
// repaint can hide the redraw of a size change is repeated each interval at
// first and then backs off to the fallback. Any other answer holds until the
// view changes.
func (p *followPace) queried(resized, failed bool) {
	p.settling = p.activity.Repaints != nil
	if resized {
		p.wake()
		return
	}
	if p.forRepaint {
		p.repainted, p.repaintWait = p.last, min(2*max(p.repaintWait, p.interval), p.fallback)
	}
	if failed {
		p.failures++
		return
	}
	p.failures = 0
	if !p.settling {
		p.poll = p.fallback
		return
	}
	if p.looks++; p.looks > followLooks {
		p.poll = min(2*p.poll, p.fallback)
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
