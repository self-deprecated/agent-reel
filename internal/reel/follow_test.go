//go:build linux || darwin

package reel

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/self-deprecated/agent-reel/internal/castexport"
)

// TestGeometryFollowConsider covers change detection: only a usable changed
// geometry resizes; an unsupported view, a failed query or an unsupported size
// holds the last good size and counts one hold per episode.
func TestGeometryFollowConsider(t *testing.T) {
	at := time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)
	unsupported := errors.New("unsupported view: 2 regular clients are on 2 different tabs; zellij watch would show only one of them")
	noClient := errors.New("unsupported view: no regular client attached, so no tab is on screen")
	f := &GeometryFollow{Current: Geometry{120, 40}}
	steps := []struct {
		name     string
		g        Geometry
		err      error
		resize   bool
		held     int
		reason   string
		apply    bool
		holdFlag bool
	}{
		{"unchanged", Geometry{120, 40}, nil, false, 0, "", false, false},
		{"shrinks", Geometry{90, 30}, nil, true, 0, "", true, false},
		{"tabs diverge", Geometry{}, unsupported, false, 1, "different tabs", false, true},
		{"still diverged", Geometry{}, unsupported, false, 1, "different tabs", false, true},
		{"no client", Geometry{}, noClient, false, 2, "no regular client", false, true},
		{"too wide", Geometry{600, 24}, nil, false, 3, "600x24 is outside", false, true},
		{"too many cells", Geometry{300, 200}, nil, false, 4, "300x200 is outside", false, true},
		{"back to supported unchanged", Geometry{90, 30}, nil, false, 4, "300x200", false, false},
		{"too wide again is a new episode", Geometry{600, 24}, nil, false, 5, "600x24", false, true},
		{"grows", Geometry{120, 40}, nil, true, 5, "600x24", true, false},
	}
	for i, s := range steps {
		got := f.consider(s.g, s.err, at.Add(time.Duration(i)*time.Second))
		if got != s.resize || f.Held != s.held || !strings.Contains(f.LastHeld, s.reason) || (f.holding != "") != s.holdFlag {
			t.Fatalf("%s: resize=%v follow=%+v", s.name, got, f)
		}
		if s.apply {
			f.applied(s.g)
		}
	}
	if f.Current != (Geometry{120, 40}) || f.Resizes != 2 || f.LastHeldAt == nil || !f.LastHeldAt.Equal(at.Add(8*time.Second)) {
		t.Fatalf("final follow %+v", f)
	}
	long := &GeometryFollow{}
	long.hold(errors.New(strings.Repeat("x", 1000)), at)
	if len(long.LastHeld) != followReasonMax {
		t.Fatalf("hold reason not bounded: %d", len(long.LastHeld))
	}
}

// fakeGeometries answers re-observations from a fixed script, then repeats
// the last answer.
type fakeGeometries struct {
	mu    sync.Mutex
	steps []fakeGeometry
	calls int
}
type fakeGeometry struct {
	g   Geometry
	err error
}

func (f *fakeGeometries) observe(context.Context) (Geometry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.steps[min(f.calls, len(f.steps)-1)]
	f.calls++
	return s.g, s.err
}
func (f *fakeGeometries) done() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls > len(f.steps)
}

func nonblocking(t *testing.T, master interface {
	SyscallConn() (syscall.RawConn, error)
}) bool {
	t.Helper()
	raw, err := master.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var flags uintptr
	var errno syscall.Errno
	if err := raw.Control(func(fd uintptr) {
		flags, _, errno = syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFL, 0)
	}); err != nil || errno != 0 {
		t.Fatal(err, errno)
	}
	return flags&syscall.O_NONBLOCK != 0
}

// TestCaptureFollowResizesPTY drives the real follow loop against a real PTY
// pair with scripted observations: the recorder side sees each usable change,
// holds keep the last good size, and the master stays nonblocking.
func TestCaptureFollowResizesPTY(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	defer master.Close()
	if err := pty.Setsize(master, &pty.Winsize{Cols: 120, Rows: 40}); err != nil {
		t.Fatal(err)
	}
	raw, err := master.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Control(func(fd uintptr) { err = syscall.SetNonblock(int(fd), true) }); err != nil {
		t.Fatal(err)
	}
	c := &capture{master: master, done: make(chan struct{}), observation: Observation{Geometry: Geometry{120, 40}}}
	defer close(c.done)
	script := &fakeGeometries{steps: []fakeGeometry{
		{Geometry{120, 40}, nil},
		{Geometry{90, 30}, nil},
		{Geometry{}, errors.New("unsupported view: 2 regular clients are on 2 different tabs")},
		{Geometry{600, 24}, nil},
		{Geometry{190, 60}, nil},
	}}
	var looks atomic.Int64
	busy := followActivity{Changes: func() int64 { return looks.Add(1) }}
	c.startFollow(script.observe, newFollowPace(busy, 5*time.Millisecond, time.Hour, time.Now()))
	deadline := time.Now().Add(5 * time.Second)
	for !script.done() {
		if time.Now().After(deadline) {
			t.Fatal("follow loop did not consume its script")
		}
		time.Sleep(5 * time.Millisecond)
	}
	size, err := pty.GetsizeFull(slave)
	if err != nil {
		t.Fatal(err)
	}
	f := c.Observation().Follow
	if size.Cols != 190 || size.Rows != 60 || f == nil || f.Current != (Geometry{190, 60}) || f.Resizes != 2 || f.Held != 2 || !strings.Contains(f.LastHeld, "600x24") {
		t.Fatalf("recorder PTY %dx%d, follow %+v", size.Cols, size.Rows, f)
	}
	if c.Observation().Geometry != (Geometry{120, 40}) {
		t.Fatal("start observation geometry changed")
	}
	if !nonblocking(t, master) {
		t.Fatal("resizing switched the master to blocking mode")
	}
}

// followSim drives followPace on a virtual clock against one session. A query
// repaints every recorder's view when the backend does that.
type followSim struct {
	start, now       time.Time
	tick             int
	changes, repaint int64
	size, followed   Geometry
	stale            int  // queries that still answer with the followed size
	failing, flaky   bool // every query, or every other one, fails
	paces            []*followPace
	queries          int
	echo             bool
	late             int         // every late-th query's repaint takes 3 s, not half an interval
	echoes           []time.Time // repaints under way
}

func newFollowSim(recorders int, echo bool) *followSim {
	s := &followSim{start: time.Unix(1000, 0), now: time.Unix(1000, 0), echo: echo}
	a := followActivity{Changes: func() int64 { return s.changes }}
	if echo {
		a.Repaints = func() int64 { return s.repaint }
	}
	for range recorders {
		s.paces = append(s.paces, newFollowPace(a, followInterval, followFallback, s.now))
	}
	return s
}

// run advances d, one follow interval at a time. As with a real ticker, looks
// come alternately a little early and a little late.
func (s *followSim) run(d time.Duration) {
	for range (d + followInterval - 1) / followInterval {
		s.tick++
		s.now = s.start.Add(time.Duration(s.tick)*followInterval + time.Duration(s.tick%2)*time.Millisecond)
		for len(s.echoes) > 0 && !s.echoes[0].After(s.now) {
			s.repaint, s.echoes = s.repaint+1, s.echoes[1:]
		}
		for _, p := range s.paces {
			if !p.due(s.now) {
				continue
			}
			s.queries++
			if s.echo {
				lag := followInterval / 2
				if s.late > 0 && s.queries%s.late == 0 {
					lag = 3 * time.Second
				}
				s.echoes = append(s.echoes, s.now.Add(lag))
			}
			answer := s.size
			if s.stale > 0 {
				s.stale--
				answer = s.followed
			}
			failed := s.failing || s.flaky && s.queries%2 == 0
			resized := !failed && answer != s.followed
			if resized {
				s.followed = answer
			}
			p.queried(resized, failed)
		}
	}
}

// resize changes the size as a redraw that leaves every cell as it was; on a
// backend whose queries do not repaint, that output counts as a change.
func (s *followSim) resize(g Geometry) {
	s.size = g
	if s.echo {
		s.repaint++
	} else {
		s.changes++
	}
}

func (s *followSim) queriesIn(d time.Duration) int {
	before := s.queries
	s.run(d)
	return s.queries - before
}

// An idle target is queried at the fallback only, also when each query repaints
// the views of several recorders (which must not keep waking each other), and
// so is one whose queries keep failing. An active one is queried once per
// interval, as often as before.
func TestFollowPaceQueries(t *testing.T) {
	perHour := int(time.Hour / followFallback)
	for _, echo := range []bool{false, true} {
		s := newFollowSim(1, echo)
		s.run(5 * time.Minute)
		if n := s.queriesIn(time.Hour); n > perHour+1 || n < perHour-1 {
			t.Errorf("echo %v: idle hour made %d queries, want about %d", echo, n, perHour)
		}
		s.failing = true
		s.run(5 * time.Minute)
		if n := s.queriesIn(time.Hour); n > perHour+1 || n < perHour-1 {
			t.Errorf("echo %v: failing hour made %d queries, want about %d", echo, n, perHour)
		}
		s.failing, s.flaky = false, true
		s.run(5 * time.Minute)
		if n := s.queriesIn(time.Hour); n > 2*perHour+2 {
			t.Errorf("echo %v: idle hour with every other query failing made %d queries, want at most %d", echo, n, 2*perHour)
		}
		s.flaky = false
		busy := 0
		for range 100 {
			s.changes++
			busy += s.queriesIn(followInterval)
		}
		if busy != 100 {
			t.Errorf("echo %v: 100 busy intervals made %d queries", echo, busy)
		}
	}
	for late := 1; late <= 5; late++ {
		s := newFollowSim(1, true)
		s.late = late
		s.run(5 * time.Minute)
		if n := s.queriesIn(time.Hour); n > 2*perHour+2 {
			t.Errorf("idle hour with every repaint number %d late made %d queries, want at most %d", late, n, 2*perHour)
		}
	}
	s := newFollowSim(4, true)
	s.run(5 * time.Minute)
	if n := s.queriesIn(time.Hour); n > 4*3*perHour {
		t.Errorf("four recorders of one idle session made %d queries in an hour", n)
	}
}

// A size change that alters no cell is followed at the next look, however long
// the target was idle, and also in bursts.
func TestFollowPaceInvisibleResize(t *testing.T) {
	for _, echo := range []bool{false, true} {
		for _, idle := range []time.Duration{0, 10 * time.Second, 5 * time.Minute} {
			s := newFollowSim(1, echo)
			s.run(5 * time.Minute)
			for i, g := range []Geometry{{140, 40}, {90, 30}, {120, 36}} {
				s.run(idle)
				s.resize(g)
				// Right after a resize the redraw may pass for the query's own.
				s.run(2 * followInterval)
				if s.followed != g {
					t.Errorf("echo %v, idle %s: resize %d not followed", echo, idle, i)
				}
			}
		}
	}
}

// A busy server may answer with the old size after it announced a resize, and
// its redraw then passes for the query's own repaint. The next look finds it.
func TestFollowPaceStaleAnswer(t *testing.T) {
	s := newFollowSim(1, true)
	s.run(5 * time.Minute)
	for i, g := range []Geometry{{100, 30}, {120, 36}} {
		s.stale = 3
		s.resize(g)
		s.run(4 * followInterval)
		if s.followed != g {
			t.Fatalf("resize %d not followed after three stale answers", i)
		}
		s.run(5 * time.Minute)
	}
}

// A resize whose first queries time out is followed as soon as one answers,
// also when nothing else wakes the loop.
func TestFollowPaceRetriesFailures(t *testing.T) {
	for _, echo := range []bool{false, true} {
		s := newFollowSim(1, echo)
		s.run(5 * time.Minute)
		s.failing = true
		s.resize(Geometry{100, 30})
		s.run(followLooks * followInterval)
		s.failing = false
		s.run(followInterval)
		if s.followed != (Geometry{100, 30}) {
			t.Errorf("echo %v: not followed after %d failed queries", echo, followLooks)
		}
	}
}

// A resize hidden in the repaint of a query that activity caused is found by
// the next look, not the fallback, during all the looks before the backoff.
func TestFollowPaceResizeInsideRepaint(t *testing.T) {
	s := newFollowSim(1, true)
	s.run(5 * time.Minute)
	for look := range followLooks {
		g := Geometry{100 + look, 30}
		s.changes++
		s.run(time.Duration(1+look) * followInterval)
		s.resize(g)
		s.run(followInterval)
		if s.followed != g {
			t.Fatalf("look %d: a resize inside a query's repaint was not followed", look)
		}
		s.run(5 * time.Minute)
	}
}

// Only what the view shows at a look counts, not what it showed in between or
// where the cursor is.
func TestViewChanges(t *testing.T) {
	screen := func(cols int, text string) castexport.Screen {
		row := make([]castexport.Cell, cols)
		for i := range row {
			row[i] = castexport.Cell{Char: ' ', Width: 1}
		}
		for i, r := range text {
			row[i].Char = r
		}
		return castexport.Screen{Cols: cols, Rows: 1, Cells: [][]castexport.Cell{row}}
	}
	var view castexport.Screen
	changes := viewChanges(func() castexport.Screen { return view })
	moved := screen(9, "floating")
	moved.Cursor.Col = 3
	for i, step := range []struct {
		shown []castexport.Screen
		want  int64
	}{
		{nil, 0},
		{[]castexport.Screen{screen(9, "floating")}, 1},
		{nil, 1},
		{[]castexport.Screen{screen(9, "below"), screen(9, "floating")}, 1},
		{[]castexport.Screen{moved}, 1},
		{[]castexport.Screen{screen(9, "below")}, 2},
		{[]castexport.Screen{screen(12, "below")}, 3},
	} {
		for _, view = range step.shown {
		}
		if got := changes(); got != step.want {
			t.Fatalf("step %d: %d changes, want %d", i, got, step.want)
		}
	}
}

// TestCaptureFollowResizeFailureHolds keeps the last good size when the PTY
// resize itself fails, and stops following once the capture is done.
func TestCaptureFollowResizeFailureHolds(t *testing.T) {
	c := &capture{done: make(chan struct{}), observation: Observation{Geometry: Geometry{80, 24}}}
	c.observation.Follow = &GeometryFollow{Current: Geometry{80, 24}}
	calls := 0
	c.resize = func(g Geometry) error {
		calls++
		if g == (Geometry{60, 20}) {
			return errors.New("ioctl failed")
		}
		return nil
	}
	at := time.Now()
	c.followStep(Geometry{60, 20}, nil, at)
	f := c.Observation().Follow
	if f.Current != (Geometry{80, 24}) || f.Held != 1 || !strings.Contains(f.LastHeld, "resize recorder PTY to 60x20") {
		t.Fatalf("failed resize %+v", f)
	}
	c.followStep(Geometry{100, 30}, nil, at)
	if f = c.Observation().Follow; f.Current != (Geometry{100, 30}) || f.Resizes != 1 {
		t.Fatalf("recovered resize %+v", f)
	}
	close(c.done)
	c.followStep(Geometry{50, 20}, nil, at)
	if f = c.Observation().Follow; f.Current != (Geometry{100, 30}) || calls != 2 {
		t.Fatalf("resized after done: %+v calls %d", f, calls)
	}
}

// TestHolderPersistsFollowAccount: the segment's persisted observation keeps
// its start geometry and takes the finished capture's follow account.
func TestHolderPersistsFollowAccount(t *testing.T) {
	s := testStore(t)
	v, _ := s.create(fakeTarget("one"))
	b := &fakeBackend{}
	m := machine{store: s, state: v, backend: b}
	if _, err := m.command(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	held := time.Now().UTC()
	b.last.observation.Follow = &GeometryFollow{Current: Geometry{90, 30}, Resizes: 3, Held: 1, LastHeld: "unsupported view", LastHeldAt: &held}
	v, err := m.command(context.Background(), "pause")
	if err != nil || v.Status != "paused" {
		t.Fatalf("pause %+v %v", v, err)
	}
	persisted, err := s.read(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	o := persisted.Segments[0].Observation
	if o.Geometry != (Geometry{83, 27}) || o.Follow == nil || o.Follow.Current != (Geometry{90, 30}) || o.Follow.Resizes != 3 || o.Follow.Held != 1 {
		t.Fatalf("persisted observation %+v follow %+v", o, o.Follow)
	}
}
