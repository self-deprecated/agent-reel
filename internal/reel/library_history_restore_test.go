package reel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// restoreFixture is one recording with three one-minute windows, sealed or
// still being captured.
func restoreFixture(t *testing.T, sealed bool) *visualGUI {
	t.Helper()
	status := "recording"
	if sealed {
		status = "stopped"
	}
	g := newVisualGUI(t, status)
	restoreFill(t, g, "VIEW", sealed)
	return g
}

func restoreFill(t *testing.T, g *visualGUI, text string, sealed bool) {
	t.Helper()
	g.begin(1, 80, 24)
	for _, at := range []float64{0, 30, 70, 130} {
		g.view(at, visualGUIText(fmt.Sprintf("%s-AT-%03.0f", text, at)))
	}
	if !sealed {
		g.commit(300)
		g.acknowledge()
		return
	}
	g.completeAt(300)
	g.acknowledge()
	sealMarksGUI(t, g)
}

func addRestoreSealed(t *testing.T, root string, n int) *visualGUI {
	t.Helper()
	id := fmt.Sprintf("%032x", n+1)
	g := addVisualGUI(t, root, State{ID: id, Target: fakeTarget("instance-" + id), Status: "stopped"})
	restoreFill(t, g, "OTHER", true)
	return g
}

// restart replaces the handler with a fresh one on the same root, as a restart
// of the library does.
func (g *visualGUI) restart() {
	g.t.Helper()
	h, e := newLibraryHandler(g.root, "127.0.0.1:43210")
	if e != nil {
		g.t.Fatal(e)
	}
	g.t.Cleanup(h.close)
	h.access = g.h.access
	g.h.close()
	g.h = h
}

func (g *visualGUI) expireHistory() {
	s := g.h.history.store
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().Add(historyCutoffIdle + time.Minute)
	s.now = func() time.Time { return now }
}

func (g *visualGUI) cutoffs() int {
	s := g.h.history.store
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.cutoffs)
}

func restoreGet(t *testing.T, g *visualGUI, path string, want int) string {
	t.Helper()
	w := libraryRequest(g.h, path, nil)
	if w.Code != want {
		t.Fatalf("%s: %d, want %d: %.200s", path, w.Code, want, w.Body)
	}
	return w.Body.String()
}

// A sealed recording's cutoff outlives a restart, its lease and its eviction:
// the same token serves the same bytes, on the page as in the player.
func TestSealedHistoryTokenIsRestored(t *testing.T) {
	g := restoreFixture(t, true)
	token := visualPinViewer(t, g, 1)
	prefix := "/history/" + g.id + "/1/" + token + "/"
	page := historyViewerURL(g.id, 1, 70, token)
	index, windows := restoreGet(t, g, prefix+"index", 200), []string{}
	for i := range 3 {
		windows = append(windows, restoreGet(t, g, prefix+fmt.Sprint(i), 200))
	}
	if !strings.Contains(windows[2], "VIEW-AT-130") {
		t.Fatal("fixture windows", windows[2])
	}
	deaths := map[string]func(){
		"restart": g.restart,
		"expiry":  g.expireHistory,
		"eviction": func() {
			for i := range historyCutoffsMax {
				a := addRestoreSealed(t, g.root, i)
				if _, e := g.h.history.pinShared(context.Background(), g.root, a.id, 1); e != nil {
					t.Fatal(e)
				}
			}
		},
	}
	for _, name := range []string{"restart", "expiry", "eviction"} {
		for _, first := range []string{"window", "index", "page", "marks"} {
			if name == "eviction" && first != "window" {
				continue
			}
			t.Run(name+"/"+first, func(t *testing.T) {
				deaths[name]()
				if _, e := g.h.history.store.Selection(token); e == nil {
					t.Fatal("the cutoff survived")
				}
				var builds atomic.Int32
				g.h.history.onBuild = func() { builds.Add(1) }
				switch first {
				case "page":
					if body := restoreGet(t, g, page, 200); !strings.Contains(body, `id="terminal-frame"`) || strings.Contains(body, "data-history-reopen") {
						t.Fatal("no player after a dead cutoff")
					}
				case "marks":
					if m := g.h.marksHTML(context.Background(), g.id, libraryViewerQuery{Segment: 1, Cutoff: token}); strings.Contains(m.Notice, "expired") {
						t.Fatal(m.Notice)
					}
				case "index":
					if restoreGet(t, g, prefix+"index", 200) != index {
						t.Fatal("index changed")
					}
				}
				for i := 2; i >= 0; i-- {
					if restoreGet(t, g, prefix+fmt.Sprint(i), 200) != windows[i] {
						t.Fatalf("window %d changed", i)
					}
				}
				if restoreGet(t, g, prefix+"index", 200) != index {
					t.Fatal("index changed")
				}
				if fresh := visualPinViewer(t, g, 1); fresh != token {
					t.Fatal("a page load does not share the restored cutoff")
				}
				if n := g.cutoffs(); n > historyCutoffsMax || builds.Load() != 1 {
					t.Fatalf("%d cutoffs held, %d builds", n, builds.Load())
				}
				g.h.history.onBuild = nil
			})
		}
	}
	// An export under the token gets the very input pinned with it.
	g.restart()
	pin, ok, e := g.h.history.exportPin(context.Background(), g.id, 1, token)
	if e != nil || !ok || pin.sel.ViewSeq != 4 || pin.state.ID != g.id {
		t.Fatal(pin, ok, e)
	}
}

// Whatever a token cannot prove is refused as before, without a build and
// without evicting a cutoff in use.
func TestHistoryRestoreRefusals(t *testing.T) {
	g := restoreFixture(t, true)
	other := addRestoreSealed(t, g.root, 0)
	live := addVisualGUI(t, g.root, State{ID: strings.Repeat("a", 32), Target: fakeTarget("live"), Status: "recording"})
	restoreFill(t, live, "LIVE", false)
	pin := func(id string) string {
		s, e := g.h.history.pinShared(context.Background(), g.root, id, 1)
		if e != nil {
			t.Fatal(e)
		}
		return s.Token
	}
	own, foreign, moving := pin(g.id), pin(other.id), pin(live.id)
	if own == foreign {
		t.Fatal("two recordings share a token")
	}
	refused := func(name, id string, segment int, token string) {
		t.Helper()
		var builds atomic.Int32
		g.h.history.onBuild = func() { builds.Add(1) }
		held := g.cutoffs()
		for _, path := range []string{"index", "0"} {
			if w := libraryRequest(g.h, fmt.Sprintf("/history/%s/%d/%s/%s", id, segment, token, path), nil); w.Code != http.StatusGone {
				t.Fatalf("%s: %s answered %d", name, path, w.Code)
			}
		}
		if _, _, e := g.h.history.exportPin(context.Background(), id, segment, token); !errors.Is(e, ErrHistoryUnavailable) {
			t.Fatalf("%s: export %v", name, e)
		}
		if builds.Load() != 0 || g.cutoffs() != held {
			t.Fatalf("%s: %d builds, %d cutoffs of %d", name, builds.Load(), g.cutoffs(), held)
		}
	}
	refused("held token of another recording", g.id, 1, foreign)
	refused("held token of another segment", g.id, 2, own)
	g.restart()
	refused("dead token of another recording", g.id, 1, foreign)
	refused("dead token of another segment", g.id, 2, own)
	refused("random token", g.id, 1, strings.Repeat("0", 32))
	refused("unsealed recording", live.id, 1, moving)

	// The proof needs both halves: a library that cuts windows differently must
	// not answer for the index an open page already holds.
	g.h.history.visual.budgets.WindowSpan = time.Second
	if w := libraryRequest(g.h, "/history/"+g.id+"/1/"+own+"/1", nil); w.Code != http.StatusGone || g.cutoffs() != 0 {
		t.Fatal("other windows served under the token", w.Code, g.cutoffs())
	}
	if pin(g.id) == own {
		t.Fatal("the token does not name its windows")
	}
	// The token is bound to the content, not to the recording's name.
	b, e := observeHistory(context.Background(), g.root, g.id, 1)
	if e != nil {
		t.Fatal(e)
	}
	source, _ := b.source()
	for name, change := range map[string]func(*libraryHistoryBinding){
		"chain":     func(b *libraryHistoryBinding) { b.visual.Chain[0] ^= 1 },
		"view":      func(b *libraryHistoryBinding) { b.visual.ViewSeq++ },
		"state":     func(b *libraryHistoryBinding) { b.state.Status = "interrupted" },
		"activity":  func(b *libraryHistoryBinding) { b.activity.absent = !b.activity.absent },
		"recording": func(b *libraryHistoryBinding) { b.recording = other.id },
		"segment":   func(b *libraryHistoryBinding) { b.segment++ },
	} {
		b, e := observeHistory(context.Background(), g.root, g.id, 1)
		if e != nil {
			t.Fatal(e)
		}
		change(&b)
		if changed, ok := b.source(); !ok || changed == source {
			t.Error("the token ignores the", name)
		}
	}
	b.activity.err = errors.New("unreadable")
	if _, ok := b.source(); ok {
		t.Error("a token names an activity selection that was not read")
	}
}

// Many tabs waking after a restart share one build per recording, and never
// hold more cutoffs than before.
func TestHistoryRestoreIsNoStorm(t *testing.T) {
	g := restoreFixture(t, true)
	recordings := []*visualGUI{g}
	for i := range historyCutoffsMax + 2 {
		recordings = append(recordings, addRestoreSealed(t, g.root, i))
	}
	tokens := make([]string, len(recordings))
	for i, r := range recordings {
		s, e := g.h.history.pinShared(context.Background(), g.root, r.id, 1)
		if e != nil {
			t.Fatal(e)
		}
		tokens[i] = s.Token
	}
	g.restart()
	var builds atomic.Int32
	g.h.history.onBuild = func() { builds.Add(1) }
	tabs := func(n int, of func(i int) int) {
		var group sync.WaitGroup
		for i := range n {
			group.Go(func() {
				r := of(i)
				if e := g.h.history.resolve(context.Background(), recordings[r].id, 1, tokens[r]); e != nil {
					t.Error(e)
				}
			})
		}
		group.Wait()
	}
	tabs(32, func(int) int { return 0 })
	if builds.Load() != 1 || g.cutoffs() != 1 {
		t.Fatalf("32 tabs of one recording: %d builds, %d cutoffs", builds.Load(), g.cutoffs())
	}
	builds.Store(0)
	tabs(44, func(i int) int { return i % len(recordings) })
	if n := g.cutoffs(); n > historyCutoffsMax {
		t.Fatal("cutoffs held", n)
	}
	if n := builds.Load(); n > 44 {
		t.Fatal("more builds than requests", n)
	}
}

// Restoring ends in a render, so a dead token waits for a window permit too.
func TestHistoryRestoreTakesTheWindowPermit(t *testing.T) {
	g := restoreFixture(t, true)
	token := visualPinViewer(t, g, 1)
	g.restart()
	g.h.windowWait = 10 * time.Millisecond
	for range cap(g.h.window) {
		g.h.window <- struct{}{}
	}
	restoreGet(t, g, "/history/"+g.id+"/1/"+token+"/0", http.StatusServiceUnavailable)
	if g.cutoffs() != 0 {
		t.Fatal("restored without a permit")
	}
	for range cap(g.h.window) {
		<-g.h.window
	}
	restoreGet(t, g, "/history/"+g.id+"/1/"+token+"/0", http.StatusOK)
}

// A recording that may have moved on is never repinned by a page load. The page
// says so and has one button, which keeps the position.
func TestExpiredLiveHistoryPageOffersToContinue(t *testing.T) {
	g := restoreFixture(t, false)
	token := visualPinViewer(t, g, 1)
	g.restart()
	for range 3 {
		body := restoreGet(t, g, historyViewerURL(g.id, 1, 70.5, token), 200)
		if !strings.Contains(body, "This saved view has expired.") || strings.Contains(body, `id="terminal-frame"`) || strings.Count(body, "data-history-reopen") != 1 ||
			!strings.Contains(body, `href="/recordings/`+g.id+`?mode=history&amp;segment=1&amp;at=70.5" data-history-reopen>Continue from 1:10</a>`) {
			t.Fatal(body)
		}
	}
	if g.cutoffs() != 0 {
		t.Fatal("a page load pinned a fresh history")
	}
	w := libraryRequest(g.h, viewerURL(g.id, "history", 1, 70.5), nil)
	if to := w.Header().Get("Location"); w.Code != http.StatusSeeOther || !strings.Contains(to, "at=70.5&cutoff=") || strings.Contains(to, token) {
		t.Fatal(w.Code, to)
	}
	if body := restoreGet(t, g, viewerURL(g.id, "history", 1, 0)+"&cutoff="+visualPinViewer(t, g, 1), 200); strings.Contains(body, "data-history-reopen") || !strings.Contains(body, `data-reopen="/recordings/`+g.id+`?mode=history&amp;segment=1&amp;at="`) {
		t.Fatal("a playing page shows the button or lacks its target")
	}
}
