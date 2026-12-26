package transcriptcast

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/self-deprecated/agent-reel/internal/transcript"
)

// fullLayout draws a transcript the plain way: for every frame the whole of it
// is sorted, grouped, drawn and counted, with nothing remembered, and every
// redraw time is listed before the cut ones are left out. The engine takes
// shortcuts and must match it byte for byte.
type fullLayout struct{ *engine }

// renderFull draws the events of one or more reads.
func renderFull(t *testing.T, reads [][]transcript.Event, s Settings) []byte {
	t.Helper()
	var b bytes.Buffer
	en, e := newEngine(&b, s, "t", reads[0])
	if e != nil {
		t.Fatal(e)
	}
	f := fullLayout{en}
	for _, evs := range reads {
		for i := 0; i < len(evs); {
			at := evs[i].At
			if at.IsZero() || at.Before(f.prev) {
				at = f.prev
			}
			j := i + 1
			for j < len(evs) && (evs[j].At.Equal(evs[i].At) || evs[j].At.IsZero()) {
				j++
			}
			f.step(at, evs[i:j])
			i = j
		}
	}
	if e := f.finish(); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}

func (f fullLayout) step(at time.Time, group []transcript.Event) {
	th, tm := f.th, f.s.Timing
	limit := secs(tm.IdleCap)
	if th.busy() {
		limit = secs(tm.BusyCap)
	}
	gap := at.Sub(f.prev)
	var drop, head, keep time.Duration
	if limit > 0 && gap > limit {
		drop, head = gap-limit, min(400*time.Millisecond, limit/2)
		keep = limit - head
	}
	times := map[time.Time]bool{}
	if tm.Tick > 0 && th.busy() {
		for t := f.prev.Add(secs(tm.Tick)); t.Before(at); t = t.Add(secs(tm.Tick)) {
			times[t] = true
		}
	}
	anims := f.animations(group, gap, keep)
	for _, a := range anims {
		for t := a.start; t.Before(at); t = t.Add(secs(1 / f.s.Animate.FPS)) {
			times[t] = true
		}
	}
	var order []time.Time
	for t := range times {
		order = append(order, t)
	}
	sort.Slice(order, func(i, j int) bool { return order[i].Before(order[j]) })
	for _, t := range order {
		var dropped time.Duration
		if drop > 0 && !t.Before(at.Add(-keep)) {
			dropped = drop
		} else if drop > 0 && t.After(f.prev.Add(head)) {
			continue
		}
		th.typing, th.stream = nil, nil
		for _, a := range anims {
			if t.Before(a.start) {
				continue
			}
			text := []rune(a.text)
			part := string(text[:int(float64(t.Sub(a.start))/float64(at.Sub(a.start))*float64(len(text)))])
			if a.typing {
				th.typing = &part
			} else {
				it := *a.item
				it.Text, it.Status = part, transcript.StatusRunning
				th.stream = &it
			}
		}
		f.emit(t, dropped)
	}
	f.shift += drop
	th.typing, th.stream = nil, nil
	for _, ev := range group {
		th.apply(ev)
	}
	f.emit(at, 0)
	for _, m := range th.markers {
		if f.s.Show.Markers {
			f.cast.event(f.media(at, 0), "m", m)
		}
	}
	th.markers = nil
	f.prev = at
}

func (f fullLayout) emit(t time.Time, dropped time.Duration) {
	var b strings.Builder
	for i, r := range f.frame(t) {
		if f.scr[i] != r {
			fmt.Fprintf(&b, "\x1b[%d;1H%s\x1b[K", i+1, r)
			f.scr[i] = r
		}
	}
	if b.Len() > 0 {
		f.cast.event(f.media(t, dropped), "o", b.String())
	}
}

func (f fullLayout) frame(now time.Time) []string {
	W, H := f.s.Size.Cols, f.s.Size.Rows
	th := *f.th
	// th.list is still in the order the entries appeared.
	es := append([]*entry{}, th.list...)
	if th.stream != nil {
		es = append(es, &entry{item: th.stream, order: float64(th.stream.Seq)})
	}
	sort.SliceStable(es, func(i, j int) bool { return es[i].order < es[j].order })
	th.sum, th.runOutput = totals{}, 0
	for id, u := range th.usage {
		th.sum.in += u.Input
		th.sum.out += u.Output
		th.sum.read += u.CacheRead
		th.sum.write += u.CacheWrite
		if th.runTurns[id] {
			th.runOutput += u.Output
		}
	}
	var body []line
	for _, u := range f.lk.units(es) {
		body = append(body, f.lk.block(u, now, W, &th)...)
	}
	chrome := f.lk.chrome(&th, now, W)
	room := max(H-len(chrome), 0)
	if f.s.Show.Welcome && len(body) < room {
		body = append(f.lk.welcome(&th, W), body...)
	}
	rows := append(body[max(len(body)-room, 0):], chrome...)
	out := make([]string, H)
	for i := range min(H, len(rows)) {
		out[i] = paint(rows[i], W)
	}
	return out
}

var awkward = []string{"parse", "the", "`code`", "**bold**", "日本語", "e\u0301\u0302", "👩‍💻", "\x1b[31mred\x1b[0m", "a\tb", "\u200b", "\u0085",
	"\xff", "x\r\ny", "\n", "\n\n- item ", "```go\nfunc f() {}\n```\n", "# Head\n", "\x1b]0;t\x07", "\x00", strings.Repeat("long", 30)}

func pick[T any](r *rand.Rand, v ...T) T { return v[r.Intn(len(v))] }

func randomText(r *rand.Rand, words int) string {
	if r.Intn(6) == 0 {
		return pick(r, "", " \x1b[0m\n") // nothing to show
	}
	var b strings.Builder
	for range 1 + r.Intn(words) {
		b.WriteString(pick(r, awkward...) + " ")
	}
	return b.String()
}

// randomEvents is a conversation with everything that moves the layout about:
// items out of display order, changed long after they appeared, or of the same
// instant; blank replies; times that go back or are missing; long gaps. Every
// third seed is mostly folded calls and hidden entries, so that a screen
// reaches back over many of them. The directory never changes: finished blocks
// keep the paths they were first drawn with, which a full layout cannot know.
func randomEvents(r *rand.Rand, seed int64, n int) []transcript.Event {
	now := t0
	evs := []transcript.Event{{At: now, Meta: &transcript.Session{Cwd: "/work/app"}}}
	var items []transcript.Item
	kinds := []transcript.ItemKind{transcript.KindUser, transcript.KindAssistant, transcript.KindAssistant, transcript.KindReasoning, transcript.KindQuestion,
		transcript.KindError, transcript.KindCompaction, transcript.KindInterrupt, transcript.KindTool, transcript.KindTool, transcript.KindTool, transcript.KindTool, transcript.KindTool, transcript.KindTool}
	tools := []transcript.ToolKind{transcript.ToolShell, transcript.ToolRead, transcript.ToolRead, transcript.ToolSearch, transcript.ToolList, transcript.ToolEdit,
		transcript.ToolWrite, transcript.ToolWeb, transcript.ToolAgent, transcript.ToolSkill, transcript.ToolMCP, transcript.ToolOther}
	folds := seed%3 == 0
	if folds {
		n *= 2
		kinds = append(kinds[1:4:4], transcript.KindReasoning, transcript.KindTool, transcript.KindTool, transcript.KindTool, transcript.KindTool, transcript.KindTool, transcript.KindTool)
		tools = tools[1:5]
	}
	for range n {
		now = now.Add(pick(r, 0, time.Duration(r.Int63n(int64(2*time.Second))), time.Duration(r.Int63n(int64(2*time.Second))), -time.Second))
		if r.Intn(30) == 0 {
			now = now.Add(time.Duration(r.Int63n(int64(3 * time.Minute))))
		}
		ev := transcript.Event{At: now}
		switch k := r.Intn(20); {
		case k == 0:
			ev.Meta = &transcript.Session{Branch: pick(r, "main", "x"), Model: pick(r, "claude-opus-5-5", "gpt"), Effort: pick(r, "", "high"),
				Permission: pick(r, "", "auto", "bypass"), Title: "日本 title"}
		case k < 4:
			ev.Run = &transcript.Run{Status: pick(r, transcript.RunRunning, transcript.RunRunning, transcript.RunRunning, transcript.RunWaiting, transcript.RunCompleted, transcript.RunInterrupted)}
		case k < 6:
			ev.Usage = &transcript.Usage{Turn: itoa(r.Intn(5)), Input: r.Int63n(5000), Output: r.Int63n(5000), CacheRead: r.Int63n(5000), CacheWrite: r.Int63n(3)}
		case k < 10 && len(items) > 0: // a new version
			it := &items[max(len(items)-1-r.Intn(5), 0)]
			it.Status, it.Completed = pick(r, transcript.StatusRunning, transcript.StatusCompleted, transcript.StatusFailed), now
			if !folds {
				it.Text = randomText(r, 30)
			}
			next := *it
			ev.Item = &next
		default:
			it := transcript.Item{ID: itoa(len(items)), Seq: int64(100 + len(items) - pick(r, 0, 0, 0, 1, 4, 50)), Started: now,
				Kind: pick(r, kinds...), Status: pick(r, transcript.StatusRunning, transcript.StatusCompleted, transcript.StatusCompleted, transcript.StatusFailed)}
			if !folds || r.Intn(8) == 0 {
				it.Text = randomText(r, pick(r, 5, 60))
			}
			if it.Status != transcript.StatusRunning {
				it.Completed = now
			}
			if it.Kind == transcript.KindTool {
				it.Tool = &transcript.Tool{Kind: pick(r, tools...), Name: "tool", Server: "srv", Command: randomText(r, 5), Path: "/work/app/" + itoa(r.Intn(99)) + ".go",
					Pattern: "日本", Title: randomText(r, 4), Progress: "step", Output: randomText(r, 60), Image: r.Intn(10) == 0, Args: []transcript.Arg{{Key: "k", Value: "e\u0301"}}}
				if (it.Tool.Kind == transcript.ToolEdit || it.Tool.Kind == transcript.ToolWrite) && r.Intn(5) > 0 {
					it.Tool.Diff = &transcript.Diff{Path: "/work/app/a.go", Created: r.Intn(3) == 0, Deleted: r.Intn(5) == 0, Content: randomText(r, 30),
						Hunks: []transcript.Hunk{{OldStart: 3, NewStart: 3, Lines: []string{" a", "-\tb", "+日本"}}}}
				}
			}
			items = append(items, it)
			ev.Item = &it
		}
		if ev.Item == nil && r.Intn(5) == 0 {
			ev.At = time.Time{}
		}
		evs = append(evs, ev)
	}
	return evs
}

// options are all the values of the style options worth telling apart. A test
// draws with each of them alone, and with random mixtures.
var options = [][]func(*Settings){
	sizes([2]int{40, 10}, [2]int{41, 24}, [2]int{80, 24}, [2]int{200, 90}, [2]int{512, 12}, [2]int{60, 200}),
	option(func(s *Settings) *float64 { return &s.Timing.IdleCap }, 0.1, 10),
	option(func(s *Settings) *float64 { return &s.Timing.BusyCap }, 0.05, 0.7, 5),
	option(func(s *Settings) *float64 { return &s.Timing.Tick }, 0, 0.05, 0.333, 1.5),
	option(func(s *Settings) *float64 { return &s.Timing.Speed }, 0.7, 3),
	option(func(s *Settings) *bool { return &s.Animate.TypePrompts }, false),
	option(func(s *Settings) *bool { return &s.Animate.StreamReplies }, false),
	option(func(s *Settings) *float64 { return &s.Animate.TypingCPS }, 5, 1000),
	option(func(s *Settings) *float64 { return &s.Animate.StreamCPS }, 40, 5000),
	option(func(s *Settings) *float64 { return &s.Animate.MaxWindow }, 0, 1.1, 9),
	option(func(s *Settings) *float64 { return &s.Animate.FPS }, 1, 7, 30),
	option(func(s *Settings) *bool { return &s.Show.Welcome }, false),
	option(func(s *Settings) *string { return &s.Show.Reasoning }, "hidden", "collapsed", "full"),
	option(func(s *Settings) *int { return &s.Show.ToolOutput }, 0, 1, 40),
	option(func(s *Settings) *string { return &s.Show.FileDiff }, "hidden", "stat"),
	option(func(s *Settings) *int { return &s.Show.DiffLines }, 0, 2),
	option(func(s *Settings) *bool { return &s.Show.Subagents }, false),
	option(func(s *Settings) *bool { return &s.Show.Markers }, false),
	{func(s *Settings) { s.Timing.IdleCap, s.Timing.BusyCap, s.Timing.Tick = 0, 0, 2 }}, // --exact
}

func option[T any](field func(*Settings) *T, values ...T) []func(*Settings) {
	var out []func(*Settings)
	for _, v := range values {
		out = append(out, func(s *Settings) { *field(s) = v })
	}
	return out
}

func sizes(v ...[2]int) []func(*Settings) {
	return option(func(s *Settings) *Size { return &s.Size }, func() (out []Size) {
		for _, x := range v {
			out = append(out, Size{x[0], x[1]})
		}
		return
	}()...)
}

// growing is a transcript that is longer at every read, then ends.
type growing struct {
	reads [][]transcript.Event
	end   func()
}

func (g *growing) Format() transcript.Format { return transcript.FormatT3 }
func (g *growing) Close() error              { return nil }
func (g *growing) Read() ([]transcript.Event, error) {
	if len(g.reads) == 0 {
		g.end()
		return nil, nil
	}
	evs := g.reads[0]
	g.reads = g.reads[1:]
	return evs, nil
}

// sameAsFull draws the events with Render, or with Follow if there are several
// reads, and compares every byte with the full layout.
func sameAsFull(t *testing.T, reads [][]transcript.Event, s Settings) {
	t.Helper()
	if e := s.Validate(); e != nil {
		t.Fatal(e)
	}
	var b bytes.Buffer
	var e error
	if len(reads) == 1 {
		src := fixed(reads[0])
		e = Render(context.Background(), &src, &b, s, "t", nil)
	} else {
		ctx, stop := context.WithCancel(context.Background())
		e = Follow(ctx, &growing{reads, stop}, &b, s, "t", 10*time.Microsecond)
	}
	if e != nil {
		t.Fatal(e)
	}
	got, want := strings.Split(b.String(), "\n"), strings.Split(string(renderFull(t, reads, s)), "\n")
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			t.Fatalf("%+v\nline %d of %d differs from the full layout:\n got %.300q\nwant %.300q", s, i+1, len(want), got[i], want[i])
		}
	}
	if len(got) != len(want) {
		t.Fatalf("%d lines, want %d", len(got), len(want))
	}
}

func TestMatchesFullLayout(t *testing.T) {
	for _, base := range Bases {
		def, _ := Default(base)
		def.Size = Size{80, 24}
		run := func(name string, seed int64, set ...func(*Settings)) {
			t.Run(base+"/"+name, func(t *testing.T) {
				t.Parallel()
				s := def
				for _, f := range set {
					f(&s)
				}
				sameAsFull(t, [][]transcript.Event{randomEvents(rand.New(rand.NewSource(seed)), seed, 25)}, s)
			})
		}
		seed := int64(0)
		for i, values := range options {
			for j, set := range values {
				seed++
				run(fmt.Sprintf("option%d.%d", i, j), seed, set)
			}
		}
		for range 40 {
			seed++
			r := rand.New(rand.NewSource(-seed))
			var mix []func(*Settings)
			for _, values := range options {
				if r.Intn(2) == 0 {
					mix = append(mix, pick(r, values...))
				}
			}
			run(fmt.Sprint("mixed", seed), seed, mix...)
		}
	}
}

func TestFollowMatchesFullLayout(t *testing.T) {
	for i := range int64(24) {
		r := rand.New(rand.NewSource(1000 + i))
		s, _ := Default(Bases[i%3])
		s.Size = Size{80, pick(r, 12, 24, 40)}
		var reads [][]transcript.Event
		for evs := randomEvents(r, i/3, 25); len(evs) > 0; {
			n := min(1+r.Intn(8), len(evs))
			reads = append(reads, evs[:n])
			evs = evs[n:]
		}
		sameAsFull(t, reads, s)
	}
}

// Ticks are stepped over up to the kept end of a gap, which may fall right on
// one of them.
func TestCutGapMatchesFullLayout(t *testing.T) {
	s, _ := Default("claude-code")
	s.Timing.BusyCap = 1.4 // keeps 0.4 s and the last 1 s
	for i := range 51 {
		sameAsFull(t, [][]transcript.Event{{
			{At: at(0), Run: &transcript.Run{Status: transcript.RunRunning}},
			{At: at(1 + float64(i)/100), Run: &transcript.Run{Status: transcript.RunRunning}},
			{At: at(20), Run: &transcript.Run{Status: transcript.RunCompleted}},
		}}, s)
	}
}

// T3 can record an item after ones that belong below it. Its reply must stream
// in its own place, also when that is at the edge of what a frame looks at.
func TestReplyStreamsInItsPlace(t *testing.T) {
	s, _ := Default("claude-code")
	reply := func(seq int64, text string) *transcript.Item {
		return &transcript.Item{ID: itoa(int(seq)), Seq: seq, Kind: transcript.KindAssistant, Status: transcript.StatusCompleted, Text: text}
	}
	for later := range 20 {
		en, e := newEngine(io.Discard, s, "t", nil)
		if e != nil {
			t.Fatal(e)
		}
		s.Size.Rows = 60
		for i := range 40 {
			if i != 39-later {
				en.th.apply(transcript.Event{Item: reply(int64(i), fmt.Sprintf("reply %d.", i))})
			}
		}
		en.th.stream = reply(int64(39-later), fmt.Sprintf("reply %d.", 39-later))
		var want []string
		for i := range 40 {
			want = append(want, fmt.Sprintf("● reply %d.", i))
		}
		var got []string
		for _, r := range en.frame(at(1)) {
			if r = strings.TrimSpace(escapes.ReplaceAllString(r, "")); strings.HasPrefix(r, "●") {
				got = append(got, r)
			}
		}
		if len(got) == 0 || strings.Join(got, "\n") != strings.Join(want[40-len(got):], "\n") {
			t.Fatalf("a reply %d from the end: %q", later, got)
		}
	}
}

// counting counts the entries a look is given and the blocks it draws.
type counting struct {
	look
	frames, work int
}

func (c *counting) units(es []*entry) []unit { c.work += len(es); return c.look.units(es) }
func (c *counting) block(u unit, now time.Time, w int, th *thread) []line {
	c.work++
	return c.look.block(u, now, w, th)
}
func (c *counting) chrome(th *thread, now time.Time, w int) []line {
	c.frames++
	return c.look.chrome(th, now, w)
}

func TestFrameWorkDoesNotGrowWithTheTranscript(t *testing.T) {
	for _, base := range Bases {
		perFrame := func(turns int) float64 {
			s, _ := Default(base)
			var evs []transcript.Event
			for i := range turns {
				sec, seq := float64(i*10), int64(i*3)
				evs = append(evs,
					transcript.Event{At: at(sec), Run: &transcript.Run{Status: transcript.RunRunning}},
					transcript.Event{At: at(sec), Item: &transcript.Item{ID: fmt.Sprint("u", i), Seq: seq, Kind: transcript.KindUser, Text: "Go on"}},
					tool(fmt.Sprint("t", i), seq+1, transcript.ToolRead, transcript.StatusCompleted, sec+1, sec+2, transcript.Tool{Path: "/a"}),
					transcript.Event{At: at(sec + 6), Item: &transcript.Item{ID: fmt.Sprint("a", i), Seq: seq + 2, Kind: transcript.KindAssistant, Text: strings.Repeat("Done. ", 40)}},
					transcript.Event{At: at(sec + 6), Run: &transcript.Run{Status: transcript.RunCompleted}})
			}
			en, e := newEngine(io.Discard, s, "t", evs)
			if e != nil {
				t.Fatal(e)
			}
			c := &counting{look: en.lk}
			en.lk = c
			en.feed(context.Background(), evs)
			return float64(c.work) / float64(c.frames)
		}
		if short, long := perFrame(10), perFrame(50); long > short*1.2 {
			t.Errorf("%s: %.1f entries and blocks a frame for 10 turns, %.1f for 50", base, short, long)
		}
	}
}

// A gap is cut to a few seconds; its length must not cost memory either.
func TestLongGapCostsNoMoreThanAShortOne(t *testing.T) {
	s, _ := Default("claude-code")
	cost := func(gap float64) uint64 {
		src := fixed{
			{At: at(0), Run: &transcript.Run{Status: transcript.RunRunning}},
			tool("t", 1, transcript.ToolShell, transcript.StatusRunning, 1, 0, transcript.Tool{Command: "sleep"}),
			tool("t", 1, transcript.ToolShell, transcript.StatusCompleted, 1, 1+gap, transcript.Tool{Command: "sleep"}),
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if e := Render(context.Background(), &src, io.Discard, s, "t", nil); e != nil {
			t.Fatal(e)
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	cost(60)
	if short, long := cost(60), cost(14*24*3600); long > 2*short {
		t.Fatalf("allocated %d bytes for a 14-day gap, %d for a minute", long, short)
	}
}
