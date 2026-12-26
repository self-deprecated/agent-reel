package transcriptcast

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/self-deprecated/agent-reel/internal/transcript"
)

// fullLayout is the plain way to draw a transcript, which the engine must
// match byte for byte: every redraw time in a sorted list, and for every frame
// the whole transcript sorted, grouped and drawn, with nothing remembered.
type fullLayout struct {
	*engine
	list []*entry // in the order they appeared
}

func renderFull(t *testing.T, evs []transcript.Event, s Settings) []byte {
	t.Helper()
	var b bytes.Buffer
	en, e := newEngine(&b, s, "t", evs)
	if e != nil {
		t.Fatal(e)
	}
	f := &fullLayout{engine: en}
	for i := 0; i < len(evs); {
		at := evs[i].At
		if at.Before(en.prev) {
			at = en.prev
		}
		j := i + 1
		for j < len(evs) && evs[j].At.Equal(evs[i].At) {
			j++
		}
		f.step(at, evs[i:j])
		i = j
	}
	if e := en.finish(); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}

func (f *fullLayout) step(at time.Time, group []transcript.Event) {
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
		if len(th.list) > len(f.list) {
			f.list = append(f.list, f.added())
		}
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

// added is the entry that is not in the list yet.
func (f *fullLayout) added() *entry {
	have := map[*entry]bool{}
	for _, e := range f.list {
		have[e] = true
	}
	for _, e := range f.th.list {
		if !have[e] {
			return e
		}
	}
	return nil
}

func (f *fullLayout) emit(t time.Time, dropped time.Duration) {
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

func (f *fullLayout) frame(now time.Time) []string {
	W, H := f.s.Size.Cols, f.s.Size.Rows
	es := append([]*entry{}, f.list...)
	if it := f.th.stream; it != nil {
		es = append(es, &entry{item: it, order: float64(it.Seq)})
	}
	sort.SliceStable(es, func(i, j int) bool { return es[i].order < es[j].order })
	var units []unit
	for _, old := range es {
		e := &entry{end: old.end}
		if old.item != nil {
			e.set(old.item)
		}
		switch n := len(units); {
		case e.item != nil && f.lk.folds(e.item):
			if n == 0 || units[n-1].group == nil {
				units = append(units, unit{})
				n++
			}
			units[n-1].group = append(units[n-1].group, e.item)
		case !f.lk.hides(e):
			units = append(units, unit{e: e})
		}
	}
	// The sums a look shows, counted again.
	th := *f.th
	th.sum, th.runOutput = totals{}, 0
	for id, u := range th.usage {
		th.sum.add(u, 1)
		if th.runTurns[id] {
			th.runOutput += u.Output
		}
	}
	var body []line
	if f.s.Show.Welcome {
		body = f.lk.welcome(&th, W)
	}
	top := len(body)
	for _, u := range units {
		body = append(body, f.lk.block(u, now, W, &th)...)
	}
	chrome := f.lk.chrome(&th, now, W)
	room := max(H-len(chrome), 0)
	if len(body)-top >= room {
		body = body[top:] // no space for the welcome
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
// instant; blank replies; times that go back; long gaps.
func randomEvents(r *rand.Rand, n int) []transcript.Event {
	now := t0
	var evs []transcript.Event
	var items []transcript.Item
	for range n {
		now = now.Add(pick(r, 0, time.Duration(r.Int63n(int64(3*time.Second))), time.Duration(r.Int63n(int64(3*time.Second))), -time.Second))
		if r.Intn(30) == 0 {
			now = now.Add(time.Duration(r.Int63n(int64(5 * time.Minute))))
		}
		ev := transcript.Event{At: now}
		switch k := r.Intn(20); {
		case k == 0:
			ev.Meta = &transcript.Session{Branch: pick(r, "main", "x"), Model: pick(r, "claude-opus-5-5", "gpt"), Effort: pick(r, "", "high")}
		case k < 5:
			ev.Run = &transcript.Run{Status: pick(r, transcript.RunRunning, transcript.RunRunning, transcript.RunRunning, transcript.RunWaiting, transcript.RunCompleted, transcript.RunInterrupted)}
		case k < 7:
			ev.Usage = &transcript.Usage{Turn: itoa(r.Intn(5)), Input: r.Int63n(5000), Output: r.Int63n(5000), CacheRead: r.Int63n(5000), CacheWrite: r.Int63n(3)}
		case k < 11 && len(items) > 0:
			it := items[max(len(items)-1-r.Intn(5), 0)]
			it.Status, it.Completed = pick(r, transcript.StatusRunning, transcript.StatusCompleted, transcript.StatusFailed), now
			it.Text = randomText(r, 30)
			ev.Item = &it
		default:
			it := transcript.Item{ID: itoa(len(items)), Seq: int64(100 + len(items) - pick(r, 0, 0, 0, 1, 4, 50)), Started: now, Text: randomText(r, pick(r, 5, 60)),
				Kind: pick(r, transcript.KindUser, transcript.KindAssistant, transcript.KindAssistant, transcript.KindReasoning, transcript.KindError,
					transcript.KindTool, transcript.KindTool, transcript.KindTool, transcript.KindTool),
				Status: pick(r, transcript.StatusRunning, transcript.StatusCompleted, transcript.StatusCompleted, transcript.StatusFailed)}
			if it.Status != transcript.StatusRunning {
				it.Completed = now
			}
			if it.Kind == transcript.KindTool {
				it.Tool = &transcript.Tool{Kind: pick(r, transcript.ToolShell, transcript.ToolRead, transcript.ToolRead, transcript.ToolSearch, transcript.ToolList, transcript.ToolEdit, transcript.ToolAgent, transcript.ToolMCP),
					Command: randomText(r, 5), Path: "/work/app/a.go", Pattern: "日本", Title: "task", Output: randomText(r, 60)}
				if it.Tool.Kind == transcript.ToolEdit {
					it.Tool.Diff = &transcript.Diff{Path: "/work/app/a.go", Hunks: []transcript.Hunk{{OldStart: 3, NewStart: 3, Lines: []string{" a", "-\tb", "+日本"}}}}
				}
			}
			items = append(items, it)
			ev.Item = &it
		}
		evs = append(evs, ev)
	}
	return evs
}

func randomSettings(r *rand.Rand, base string) Settings {
	s, _ := Default(base)
	s.Size = Size{pick(r, 40, 80, 120), pick(r, 10, 24, 40)}
	s.Timing = Timing{IdleCap: pick(r, 3, 0.1), BusyCap: pick(r, 1.5, 0.05, 4), Tick: pick(r, 0.25, 0, 0.7), Speed: pick(r, 1, 3.0)}
	s.Animate = Animate{TypePrompts: r.Intn(4) > 0, StreamReplies: r.Intn(4) > 0, TypingCPS: pick(r, 45, 5.0), StreamCPS: pick(r, 400, 40.0), MaxWindow: pick(r, 4, 1.1), FPS: pick(r, 15, 7.0)}
	s.Show = Show{Welcome: r.Intn(4) > 0, Reasoning: pick(r, "hidden", "collapsed", "full"), ToolOutput: pick(r, 0, 3, 30), FileDiff: pick(r, "hidden", "stat", "full"),
		DiffLines: pick(r, 1, 16), Subagents: r.Intn(3) > 0, Markers: r.Intn(3) > 0}
	if r.Intn(8) == 0 {
		s.Timing.IdleCap, s.Timing.BusyCap, s.Timing.Tick = 0, 0, 2 // --exact
	}
	return s
}

// batches is a transcript that grows from read to read, then ends.
type batches struct {
	evs  []transcript.Event
	size int
	end  func()
}

func (b *batches) Format() transcript.Format { return transcript.FormatT3 }
func (b *batches) Close() error              { return nil }
func (b *batches) Read() ([]transcript.Event, error) {
	n := min(b.size, len(b.evs))
	if n == 0 {
		b.end()
	}
	out := b.evs[:n]
	b.evs = b.evs[n:]
	return out, nil
}

func sameCast(t *testing.T, got, want []byte) {
	t.Helper()
	g, w := bytes.Split(got, []byte("\n")), bytes.Split(want, []byte("\n"))
	for i := range w {
		if i >= len(g) || !bytes.Equal(g[i], w[i]) {
			t.Fatalf("line %d of %d differs from the full layout:\n got %.400q\nwant %.400q", i+1, len(w), append(g, nil)[min(i, len(g))], w[i])
		}
	}
	if len(g) != len(w) {
		t.Fatalf("%d lines, want %d", len(g), len(w))
	}
}

func TestRenderMatchesFullLayout(t *testing.T) {
	for _, base := range Bases {
		t.Run(base, func(t *testing.T) {
			t.Parallel()
			for seed := range int64(12) {
				r := rand.New(rand.NewSource(seed))
				evs, s := randomEvents(r, 60), randomSettings(r, base)
				var got bytes.Buffer
				src := fixed(evs)
				if e := Render(context.Background(), &src, &got, s, "t", nil); e != nil {
					t.Fatal(e)
				}
				t.Run(fmt.Sprint("seed", seed), func(t *testing.T) { sameCast(t, got.Bytes(), renderFull(t, evs, s)) })
			}
		})
	}
}

func TestFollowMatchesFullLayout(t *testing.T) {
	for i, base := range Bases {
		r := rand.New(rand.NewSource(int64(100 + i)))
		evs, s := randomEvents(r, 60), randomSettings(r, base)
		// Facts of the first read are shown from the start; keep that the same.
		evs = append([]transcript.Event{{At: t0, Meta: &transcript.Session{Agent: "x"}}}, evs...)
		for j := range evs {
			if evs[j].Meta != nil {
				evs[j].Meta.Branch = ""
			}
		}
		// Events of one instant are one step only when read together.
		for j := 1; j < len(evs); j++ {
			evs[j].At = evs[j].At.Add(time.Duration(j))
		}
		ctx, stop := context.WithCancel(context.Background())
		var got bytes.Buffer
		if e := Follow(ctx, &batches{evs, 7, stop}, &got, s, "t", time.Millisecond); e != nil {
			t.Fatal(e)
		}
		sameCast(t, got.Bytes(), renderFull(t, evs, s))
	}
}

// T3 can record an item after ones that belong below it. Its reply must stream
// in its own place, between the blocks around it, and not at the end.
func TestReplyStreamsOutOfOrder(t *testing.T) {
	s, _ := Default("claude-code")
	reply := func(id string, seq int64, sec float64, text string) transcript.Event {
		return transcript.Event{At: at(sec), Item: &transcript.Item{ID: id, Seq: seq, Kind: transcript.KindAssistant, Status: transcript.StatusCompleted, Text: text}}
	}
	evs := []transcript.Event{
		{At: at(0), Run: &transcript.Run{Status: transcript.RunRunning}},
		reply("a", 10, 1, "ABOVE"),
		reply("c", 30, 2, "BELOW"),
		reply("b", 20, 9, "MIDDLE "+strings.Repeat("streamed ", 60)+"END"),
	}
	var b bytes.Buffer
	en, e := newEngine(&b, s, "t", evs)
	if e != nil {
		t.Fatal(e)
	}
	en.feed(context.Background(), evs[:3])
	it := *evs[3].Item
	it.Text, it.Status = "MIDDLE strea", transcript.StatusRunning
	en.th.stream = &it
	screen := escapes.ReplaceAllString(strings.Join(en.frame(at(8)), "\n"), "")
	above, middle, below := strings.Index(screen, "ABOVE"), strings.Index(screen, "MIDDLE strea"), strings.Index(screen, "BELOW")
	if above < 0 || middle < above || below < middle {
		t.Fatalf("the reply is not between its neighbours while it streams:\n%s", screen)
	}
	src := fixed(evs)
	var got bytes.Buffer
	if e := Render(context.Background(), &src, &got, s, "t", nil); e != nil {
		t.Fatal(e)
	}
	sameCast(t, got.Bytes(), renderFull(t, evs, s))
}

// counting counts how often a look is asked about a part of the transcript.
type counting struct {
	look
	frames, asked int
}

func (c *counting) folds(it *transcript.Item) bool { c.asked++; return c.look.folds(it) }
func (c *counting) hides(e *entry) bool            { c.asked++; return c.look.hides(e) }
func (c *counting) block(u unit, now time.Time, w int, th *thread) []line {
	c.asked++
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
			en, e := newEngine(&bytes.Buffer{}, s, "t", evs)
			if e != nil {
				t.Fatal(e)
			}
			c := &counting{look: en.lk}
			en.lk = c
			en.feed(context.Background(), evs)
			return float64(c.asked) / float64(c.frames)
		}
		if short, long := perFrame(20), perFrame(100); long > short*1.2 {
			t.Errorf("%s: %.1f questions a frame for 20 turns, %.1f for 100", base, short, long)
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
		if e := Render(context.Background(), &src, &bytes.Buffer{}, s, "t", nil); e != nil {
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
