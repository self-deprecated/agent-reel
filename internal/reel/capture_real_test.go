//go:build (linux || darwin) && (zellij || tmux)

package reel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/self-deprecated/agent-reel/internal/castexport"
	"github.com/self-deprecated/agent-reel/internal/visualcapture"
	"github.com/self-deprecated/agent-reel/internal/visualstore"
)

// Shared by the real-multiplexer suites (sd areel zellij-check, tmux-check).

// watchArg makes this test binary the recorder's `_watch` re-exec target, as
// the areel binary is in production.
const watchArg = "_watch"

func init() {
	if len(os.Args) == 3 && os.Args[1] == watchArg {
		if err := Watch(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func waitFor(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitFollowed waits until a recording has followed its session to g.
func waitFollowed(t *testing.T, o Observer, g Geometry, timeout time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(timeout); o.Observation().Follow.Current != g; time.Sleep(100 * time.Millisecond) {
		select {
		case <-o.Done():
			t.Fatalf("the recording ended before it followed to %+v: %v", g, o.Err())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("not followed to %+v: %+v", g, o.Observation().Follow)
		}
	}
}

// markerColumn is the cell column where text starts on screen, or -1.
func markerColumn(screen castexport.Screen, text string) int {
	col := -1
	for _, row := range screen.Cells {
		runes := make([]rune, len(row))
		for i, cell := range row {
			runes[i] = cell.Char
		}
		if i := strings.Index(string(runes), text); i >= 0 {
			col = max(col, len([]rune(string(runes)[:i])))
		}
	}
	return col
}

// lateFollowScript is a pane's program: for each file name in $1.. it waits for
// the file, then prints that name as [name] at column 105 and as <name> at the
// left edge, where the cursor stays.
const lateFollowScript = `cd "$0"; for f; do
  while [ ! -e "$f" ]; do sleep 0.1; done
  printf '\033[2J\033[8;105H[%s]\033[5;1H<%s>' "$f" "$f"
done; sleep 1000`

// lateFollowFootage states what a recording shows while a size change is not
// yet followed, by holding the resize back: the capture runs on at the old size
// without a gap. Of a grown session it has the part that fits the old size (the
// rest is missing for that time, not later); a shrunk session is there in full,
// beside space it no longer uses. Once followed, the views have the new size
// and all of the session.
func lateFollowFootage(t *testing.T, r recorderSpec, target Target, panes string, resize func(Geometry)) {
	small, large, smaller := Geometry{100, 30}, Geometry{130, 40}, Geometry{90, 24}
	gate := make(chan struct{}, 1) // one token per permitted resize
	geometry := r.Geometry
	r.Geometry = func(ctx context.Context, x Target, current Geometry) (Geometry, error) {
		g, e := geometry(ctx, x, current)
		if e == nil && g != current {
			select {
			case <-gate:
			default:
				return current, nil
			}
		}
		return g, e
	}
	recording := visualRecordingDir(t)
	spec := CaptureSpec{Directory: filepath.Join(recording, "segment-0001"), RecordingID: filepath.Base(recording), Segment: 1, Format: activityFormatIndexed}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	observer, err := startRecorder(ctx, r, target, spec)
	if observer != nil {
		defer func() {
			stop, c := context.WithTimeout(context.Background(), 10*time.Second)
			defer c()
			_ = observer.Stop(stop)
		}()
	}
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	v := requireVisualObserver(t, observer)
	if g := observer.Observation().Geometry; g != small {
		t.Fatalf("started at %+v, want %+v", g, small)
	}
	shows := func(g Geometry, text string) func() bool {
		return func() bool {
			s := v.visual.View()
			return s.Cols == g.Columns && s.Rows == g.Rows && markerColumn(s, text) >= 0
		}
	}
	show := func(name string) {
		if e := os.WriteFile(filepath.Join(panes, name), nil, 0600); e != nil {
			t.Fatal(e)
		}
	}
	resize(large)
	time.Sleep(time.Second)
	show("GROWN")
	waitFor(t, "output of the grown session at the old size", 10*time.Second, shows(small, "<GROWN>"))
	time.Sleep(time.Second)
	gate <- struct{}{}
	waitFor(t, "all of the grown session", 10*time.Second, shows(large, "[GROWN]"))
	resize(smaller)
	time.Sleep(time.Second)
	show("SHRUNK")
	waitFor(t, "output of the shrunk session at the old size", 10*time.Second, shows(large, "<SHRUNK>"))
	time.Sleep(time.Second)
	gate <- struct{}{}
	waitFor(t, "the shrunk session", 10*time.Second, shows(smaller, "<SHRUNK>"))
	v.SetFinal(true)
	stop, c := context.WithTimeout(context.Background(), 15*time.Second)
	defer c()
	if err := observer.Stop(stop); err != nil {
		t.Fatalf("stop: %v", err)
	}

	if _, rep := visualVerify(t, recording); rep.Status != visualstore.StatusOK {
		t.Fatalf("store verifies %+v", rep)
	}
	store, err := visualstore.OpenReader(filepath.Join(recording, visualcapture.StoreDirName))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sel, err := store.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The stored footage, view by view: the size, and which texts it shows.
	var story []string
	for from := int64(1); ; {
		views, err := store.Views(context.Background(), sel, 1, from, visualstore.MaxPage)
		if err != nil {
			t.Fatal(err)
		}
		for _, view := range views {
			if view.Seq != from {
				t.Fatalf("view %d follows view %d", view.Seq, from-1)
			}
			from++
			s, err := store.Screen(context.Background(), sel, view.ScreenID)
			if err != nil {
				t.Fatal(err)
			}
			line := fmt.Sprintf("%dx%d", s.Cols, s.Rows)
			for _, text := range []string{"<GROWN>", "[GROWN]", "<SHRUNK>"} {
				if markerColumn(s, text) >= 0 {
					line += " " + text
				}
			}
			story = append(story, line)
		}
		if len(views) < visualstore.MaxPage {
			break
		}
	}
	at := 0
	for _, want := range []string{"100x30", "100x30 <GROWN>", "130x40 <GROWN> [GROWN]", "130x40 <SHRUNK>", "90x24 <SHRUNK>"} {
		i := slices.Index(story[at:], want)
		if i < 0 {
			t.Fatalf("no view %q after view %d of %q", want, at, slices.Compact(story))
		}
		at += i
	}
}
