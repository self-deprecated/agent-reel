package transcriptcast

import (
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/self-deprecated/agent-reel/internal/transcript"
)

// entry is one thing in the transcript: an item, or the line a look draws
// when a turn ends (Claude Code's "✻ Brewed for 36s").
type entry struct {
	item  *transcript.Item
	end   *turnEnd
	order float64
	blank bool // a reply with nothing to show
}

// set gives the entry its item, or the item's next version.
func (e *entry) set(it *transcript.Item) {
	e.item = it
	e.blank = it.Kind == transcript.KindAssistant && strings.TrimSpace(clean(it.Text)) == ""
}

func (e *entry) reasoning() bool { return e.item != nil && e.item.Kind == transcript.KindReasoning }

type turnEnd struct {
	run int
	dur time.Duration
	at  time.Time
}

// thread is the conversation as it stands at one moment of the timeline.
type thread struct {
	s          transcript.Session
	entries    map[string]*entry
	list       []*entry // in display order
	maxOrder   float64
	run        transcript.RunStatus // "" before the first run
	runStarted time.Time
	runs       int
	usage      map[string]transcript.Usage
	sum        totals // of usage
	runTurns   map[string]bool
	runOutput  int64 // tokens, over runTurns
	thinking   bool
	thought    time.Duration
	markers    []string
	typing     *string          // a prompt being typed into the input (animation)
	stream     *transcript.Item // a reply being streamed (animation)
}

func newThread() *thread {
	return &thread{entries: map[string]*entry{}, usage: map[string]transcript.Usage{}, runTurns: map[string]bool{}}
}

func (t *thread) busy() bool { return t.run == transcript.RunRunning }

func (t *thread) apply(ev transcript.Event) {
	switch {
	case ev.Meta != nil:
		t.s.Merge(*ev.Meta)
	case ev.Run != nil:
		prev := t.run
		next := ev.Run.Status
		if next == transcript.RunRunning && prev != transcript.RunRunning {
			t.runStarted, t.runs = ev.At, t.runs+1
			t.runTurns, t.runOutput, t.thinking, t.thought = map[string]bool{}, 0, false, 0
		}
		if prev == transcript.RunRunning && next != transcript.RunRunning {
			t.markers = append(t.markers, "Agent")
		}
		if next == transcript.RunCompleted && (prev == transcript.RunRunning || prev == transcript.RunWaiting) {
			id := "\x00end:" + itoa(t.runs)
			t.put(id, &entry{end: &turnEnd{run: t.runs, dur: ev.At.Sub(t.runStarted), at: ev.At}, order: t.maxOrder + 0.5})
		}
		t.run = next
	case ev.Usage != nil:
		id, old := ev.Usage.Turn, t.usage[ev.Usage.Turn]
		t.sum.add(old, -1)
		t.sum.add(*ev.Usage, 1)
		t.usage[id] = *ev.Usage
		if t.runTurns[id] {
			t.runOutput += ev.Usage.Output - old.Output
		} else if t.busy() {
			t.runTurns[id] = true
			t.runOutput += ev.Usage.Output
		}
	case ev.Item != nil:
		it := *ev.Item
		old, seen := t.entries[it.ID]
		if !seen && it.Kind == transcript.KindUser {
			t.markers = append(t.markers, "You")
		}
		if it.Kind == transcript.KindReasoning {
			t.thinking = it.Status == transcript.StatusRunning
			if !it.Completed.IsZero() && !it.Started.IsZero() {
				t.thought = it.Completed.Sub(it.Started)
			}
		}
		if seen {
			old.set(&it)
			return
		}
		e := &entry{order: float64(it.Seq)}
		e.set(&it)
		t.put(it.ID, e)
	}
}

func (t *thread) put(id string, e *entry) {
	t.entries[id] = e
	// After everything of its order or lower: nearly always the end.
	i := len(t.list)
	for i > 0 && t.list[i-1].order > e.order {
		i--
	}
	t.list = slices.Insert(t.list, i, e)
	t.maxOrder = max(t.maxOrder, e.order)
}

// newest goes through the transcript backwards, with a streaming reply in
// place.
func (t *thread) newest() iter.Seq[*entry] {
	return func(yield func(*entry) bool) {
		var stream *entry
		if t.stream != nil {
			stream = &entry{order: float64(t.stream.Seq)}
			stream.set(t.stream)
		}
		for _, e := range slices.Backward(t.list) {
			if stream != nil && e.order <= stream.order {
				if !yield(stream) {
					return
				}
				stream = nil
			}
			if !yield(e) {
				return
			}
		}
		if stream != nil {
			yield(stream)
		}
	}
}

// units is what a look draws, newest first: single entries, and runs of tool
// calls it folds into one.
func (t *thread) units(lk look) iter.Seq[unit] {
	return func(yield func(unit) bool) {
		var group []*transcript.Item
		flush := func() bool {
			if group == nil {
				return true
			}
			u := unit{group: group}
			slices.Reverse(u.group)
			group = nil
			return yield(u)
		}
		for e := range t.newest() {
			switch {
			case e.item != nil && lk.folds(e.item):
				group = append(group, e.item)
			case lk.hides(e):
			case !flush() || !yield(unit{e: e}):
				return
			}
		}
		flush()
	}
}

type totals struct{ in, out, read, write int64 }

func (s *totals) add(u transcript.Usage, n int64) {
	s.in += n * u.Input
	s.out += n * u.Output
	s.read += n * u.CacheRead
	s.write += n * u.CacheWrite
}
