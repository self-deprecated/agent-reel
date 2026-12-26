//go:build linux || darwin

package reel

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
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
	pace := newFollowPace(func() int64 { return looks.Add(1) }, time.Now())
	pace.interval = 5 * time.Millisecond
	c.startFollow(script.observe, pace)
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

// TestFollowPace is the pacing as timed events: the seconds at which the view
// changed or queries failed (from, to), and the seconds at which the target is
// re-observed. Looks come every 1.5s, by turns a little early and late like a
// real ticker's.
func TestFollowPace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed []float64
		failing [2]float64
		want    []float64
	}{
		{"idle from the start", nil, [2]float64{},
			[]float64{1.5, 3, 4.5, 9, 13.5, 18, 22.5, 27}},
		{"a change is looked at next, and twice more", []float64{14}, [2]float64{},
			[]float64{1.5, 3, 4.5, 9, 13.5, 15, 16.5, 18, 22.5, 27}},
		{"a change just after a re-observation", []float64{13.6}, [2]float64{},
			[]float64{1.5, 3, 4.5, 9, 13.5, 15, 16.5, 18, 22.5, 27}},
		{"changes at every look keep the interval", []float64{1, 2, 4, 5, 7, 8, 10, 11, 13}, [2]float64{},
			[]float64{1.5, 3, 4.5, 6, 7.5, 9, 10.5, 12, 13.5, 15, 16.5, 21, 25.5}},
		{"a burst counts once", []float64{14, 14.1, 14.2, 14.3}, [2]float64{},
			[]float64{1.5, 3, 4.5, 9, 13.5, 15, 16.5, 18, 22.5, 27}},
		{"a failure is retried at the interval", nil, [2]float64{13, 14},
			[]float64{1.5, 3, 4.5, 9, 13.5, 15, 16.5, 18, 22.5, 27}},
		{"a lasting failure goes back to the fallback", nil, [2]float64{13, 99},
			[]float64{1.5, 3, 4.5, 9, 13.5, 15, 16.5, 18, 22.5, 27}},
	} {
		start, activity := time.Unix(1000, 0), int64(7)
		p := newFollowPace(func() int64 { return activity }, start)
		var got []float64
		changed := tc.changed
		for tick := 1; tick <= 18; tick++ {
			at := time.Duration(tick) * followInterval
			for len(changed) > 0 && changed[0] < at.Seconds() {
				activity, changed = activity+1, changed[1:]
			}
			if p.due(start.Add(at + time.Duration(tick%2*20-10)*time.Millisecond)) {
				got = append(got, at.Seconds())
				var err error
				if at.Seconds() > tc.failing[0] && at.Seconds() < tc.failing[1] {
					err = errors.New("no answer")
				}
				p.answered(err)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: re-observed at %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Whatever the view does or hides, re-observations are never closer than one
// interval (no more queries than a fixed poll) nor further apart than the
// fallback (no size change is followed later), and an idle target costs a third
// of a fixed poll's looks. A size change needs no evidence for that.
func TestFollowPaceBounds(t *testing.T) {
	const jitter = 20 * time.Millisecond
	for seed := range uint64(200) {
		rng := rand.New(rand.NewPCG(seed, 1))
		start, activity := time.Unix(1000, 0), int64(0)
		p := newFollowPace(func() int64 { return activity }, start)
		last, looks := start, 0
		for tick := 1; tick <= 2400; tick++ {
			now := start.Add(time.Duration(tick)*followInterval + time.Duration(rng.Int64N(int64(jitter))))
			if seed > 0 && rng.Uint64N(200) < seed {
				activity++
			}
			if !p.due(now) {
				continue
			}
			looks++
			if gap := now.Sub(last); gap < followInterval-jitter || gap > followFallback+jitter {
				t.Fatalf("seed %d: %s between re-observations, want %s to %s", seed, gap, followInterval, followFallback)
			}
			last = now
			if seed > 100 && rng.Uint64N(3) == 0 {
				p.answered(errors.New("no answer"))
			} else {
				p.answered(nil)
			}
		}
		if seed == 0 && looks > 2400/3+followLooks {
			t.Errorf("an idle hour re-observed %d times, want about a third of 2400", looks)
		}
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
