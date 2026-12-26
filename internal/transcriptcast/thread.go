package transcriptcast

import (
	"slices"
	"sort"
	"time"

	"github.com/self-deprecated/agent-reel/internal/transcript"
)

// entry is one thing in the transcript: an item, or the line a look draws
// when a turn ends (Claude Code's "✻ Brewed for 36s").
type entry struct {
	item  *transcript.Item
	end   *turnEnd
	order float64
}

type turnEnd struct {
	run int
	dur time.Duration
	at  time.Time
}

// thread is the conversation as it stands at one moment of the timeline.
type thread struct {
	s          transcript.Session
	entries    map[string]*entry
	list       []*entry
	sorted     bool
	maxOrder   float64
	run        transcript.RunStatus // "" before the first run
	runStarted time.Time
	runs       int
	usage      map[string]transcript.Usage
	sum        totals // of usage
	runTurns   map[string]bool
	runOutput  int64 // tokens of runTurns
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
		u, old := *ev.Usage, t.usage[ev.Usage.Turn]
		t.usage[u.Turn] = u
		t.sum.in += u.Input - old.Input
		t.sum.out += u.Output - old.Output
		t.sum.read += u.CacheRead - old.CacheRead
		t.sum.write += u.CacheWrite - old.CacheWrite
		if t.runTurns[u.Turn] {
			t.runOutput += u.Output - old.Output
		} else if t.busy() {
			t.runTurns[u.Turn] = true
			t.runOutput += u.Output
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
			old.item = &it
			return
		}
		t.put(it.ID, &entry{item: &it, order: float64(it.Seq)})
	}
}

func (t *thread) put(id string, e *entry) {
	t.entries[id] = e
	t.sorted = t.sorted && (len(t.list) == 0 || t.list[len(t.list)-1].order <= e.order)
	t.list = append(t.list, e)
	t.maxOrder = max(t.maxOrder, e.order)
}

// newest is the last n entries or so in display order, with a streaming reply
// in place, and whether that is the whole transcript.
func (t *thread) newest(n int) ([]*entry, bool) {
	if !t.sorted {
		sort.SliceStable(t.list, func(i, j int) bool { return t.list[i].order < t.list[j].order })
		t.sorted = true
	}
	from := max(len(t.list)-n, 0)
	es := t.list[from:]
	if t.stream != nil {
		e := &entry{item: t.stream, order: float64(t.stream.Seq)}
		i := sort.Search(len(t.list), func(i int) bool { return t.list[i].order > e.order })
		if i >= from {
			es = slices.Insert(slices.Clone(es), i-from, e)
		}
	}
	return es, from == 0
}

type totals struct{ in, out, read, write int64 }
