package reel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/self-deprecated/agent-reel/internal/fidelity"
	"github.com/self-deprecated/agent-reel/internal/seal"
	"github.com/self-deprecated/agent-reel/internal/visualstore"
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

// expireHistory lets every held cutoff's lease run out. A pin in progress ends
// first: half an hour does not pass inside one.
func (g *visualGUI) expireHistory() {
	s := g.h.history.store
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.building {
		done := s.buildDone
		s.mu.Unlock()
		<-done
		s.mu.Lock()
	}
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
		"file":      func(b *libraryHistoryBinding) { b.seal[0] ^= 1 },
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
	unread := *b.activity
	unread.err = errors.New("unreadable")
	for name, b := range map[string]libraryHistoryBinding{
		"an activity selection that was not read": {recording: b.recording, segment: 1, visual: b.visual, state: b.state, seal: b.seal, activity: &unread},
		"a directory": {recording: b.recording, segment: 1, visual: b.visual, state: b.state, activity: b.activity},
	} {
		if _, ok := b.source(); ok {
			t.Error("a token names", name)
		}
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

// A render needs a window permit however its cutoff came to be: a dead one that
// is restored starts with an empty cache, whatever the old one had cached.
func TestHistoryRestoreTakesTheWindowPermit(t *testing.T) {
	for _, death := range []string{"restart", "expiry", "eviction", "expiry after admission", "eviction after admission"} {
		t.Run(death, func(t *testing.T) {
			g := restoreFixture(t, true)
			token := visualPinViewer(t, g, 1)
			window := "/history/" + g.id + "/1/" + token + "/0"
			restoreGet(t, g, window, http.StatusOK)
			evict := func() {
				h := g.h.history.store
				h.mu.Lock()
				cutoff := h.cutoffs[token].cutoff
				delete(h.cutoffs, token)
				h.mu.Unlock()
				_ = cutoff.Close()
			}
			switch death {
			case "restart":
				g.restart()
			case "expiry":
				g.expireHistory()
			case "eviction":
				evict()
			case "expiry after admission":
				g.h.beforeRead = func(context.Context) { g.expireHistory() }
			case "eviction after admission":
				g.h.beforeRead = func(context.Context) { evict() }
			}
			var renders atomic.Int32
			g.h.history.visual.onRender = func() { renders.Add(1) }
			g.h.windowWait = 10 * time.Millisecond
			for range cap(g.h.window) {
				g.h.window <- struct{}{}
			}
			restoreGet(t, g, window, http.StatusServiceUnavailable)
			// A token that is refused needs no permit to be told so.
			restoreGet(t, g, "/history/"+g.id+"/1/"+zeroToken+"/0", http.StatusGone)
			if renders.Load() != 0 {
				t.Fatal("rendered without a permit")
			}
			g.h.beforeRead = nil
			for range cap(g.h.window) {
				<-g.h.window
			}
			restoreGet(t, g, window, http.StatusOK)
			if renders.Load() != 1 || len(g.h.window) != 0 {
				t.Fatalf("%d renders, %d permits still taken", renders.Load(), len(g.h.window))
			}
		})
	}
}

// A cutoff that goes while its request waits for a permit is restored again.
func TestHistoryRestoreAfterThePermitWait(t *testing.T) {
	g := restoreFixture(t, true)
	token := visualPinViewer(t, g, 1)
	for range cap(g.h.window) {
		g.h.window <- struct{}{}
	}
	g.h.windowWait = 20 * time.Second
	done := make(chan int)
	go func() {
		done <- libraryRequest(g.h, "/history/"+g.id+"/1/"+token+"/0", nil).Code
	}()
	time.Sleep(100 * time.Millisecond)
	g.expireHistory()
	<-g.h.window
	if code := <-done; code != http.StatusOK {
		t.Fatal("answered", code)
	}
	<-g.h.window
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

// fillHistories holds as many cutoffs as fit. The oldest is an unsealed
// recording's: once evicted, nothing can bring it back to its viewer.
func fillHistories(t *testing.T, g *visualGUI) (live *visualGUI, token string) {
	t.Helper()
	live = addVisualGUI(t, g.root, State{ID: strings.Repeat("b", 32), Target: fakeTarget("watched"), Status: "recording"})
	restoreFill(t, live, "WATCHED", false)
	for i := range historyCutoffsMax {
		r := live
		if i > 0 {
			r = addRestoreSealed(t, g.root, 100+i)
		}
		s, e := g.h.history.pinShared(context.Background(), g.root, r.id, 1)
		if e != nil {
			t.Fatal(e)
		}
		if i == 0 {
			token = s.Token
		}
	}
	return live, token
}

// A refused token evicts nobody, however much of it is right, and costs a build
// only when its first half is right and nothing held shows the second is not.
func TestRefusedTokenEvictsNothing(t *testing.T) {
	g := restoreFixture(t, true)
	own := visualPinViewer(t, g, 1)
	g.restart()
	live, watched := fillHistories(t, g)
	var builds atomic.Int32
	g.h.history.onBuild = func() { builds.Add(1) }
	refused := func(name, token string, want int32) {
		t.Helper()
		builds.Store(0)
		if e := g.h.history.resolve(context.Background(), g.id, 1, token); !errors.Is(e, ErrHistoryUnavailable) {
			t.Fatalf("%s: %v", name, e)
		}
		if builds.Load() != want || g.cutoffs() != historyCutoffsMax || !g.h.history.store.holds(watched) {
			t.Fatalf("%s: %d builds, want %d; %d cutoffs, the watched one held: %v", name, builds.Load(), want, g.cutoffs(), g.h.history.store.holds(watched))
		}
	}
	stale := own[:16] + strings.Repeat("0", 16)
	for _, malformed := range []string{"", own[:16], own[:31], own + "0", strings.ToUpper(own), own[:31] + "/"} {
		if malformed != own {
			refused("malformed "+malformed, malformed, 0)
		}
	}
	refused("wrong first half", strings.Repeat("0", 16)+own[16:], 0)
	for range historyCutoffsMax + 1 {
		refused("wrong second half", stale, 1)
	}
	// A pin that fails evicts nobody either.
	if _, e := g.h.history.pinShared(context.Background(), g.root, g.id, 9); e == nil || !g.h.history.store.holds(watched) || g.cutoffs() != historyCutoffsMax {
		t.Fatal("a failed pin evicted a cutoff", e)
	}
	restoreGet(t, g, "/history/"+live.id+"/1/"+watched+"/0", 200)

	// With the recording's own cutoff held, its windows are known: no build.
	restoreGet(t, g, "/history/"+g.id+"/1/"+own+"/0", 200)
	watched = own
	for range 3 {
		refused("wrong second half beside the right one", stale, 0)
	}
}

// Whether a cutoff is sealed follows the file it was built from. Here the file
// goes, and the directory it came from is back, just before the build.
func TestHistorySealedFollowsTheBuild(t *testing.T) {
	g := newVisualGUI(t, "stopped")
	g.begin(1, 80, 24)
	g.view(0, visualGUIText("VIEW-AT-000"))
	g.completeAt(300)
	g.acknowledge()
	aside := filepath.Join(t.TempDir(), "source")
	g.state.Suppressed = true
	g.saveState()
	g.closeWriter()
	if out, e := exec.Command("cp", "-a", g.dir, aside).CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	sealMarksGUI(t, g)
	sealed := filepath.Join(g.root, g.id+".areel")
	token := visualPinViewer(t, g, 1)
	b, e := g.h.history.binding(context.Background(), g.id, 1, token)
	if e != nil {
		t.Fatal(e)
	}
	f, e := seal.Open(sealed)
	if e != nil {
		t.Fatal(e)
	}
	f.Close()
	if !bytes.Equal(b.seal, f.Digest) {
		t.Fatalf("bound to %x, the file is %x", b.seal, f.Digest)
	}
	for _, restore := range []bool{false, true} {
		g.restart()
		g.h.history.onBuild = func() {
			if e := errors.Join(os.Rename(sealed, sealed+".away"), os.Rename(aside, g.dir)); e != nil {
				t.Fatal(e)
			}
		}
		if restore {
			if e := g.h.history.resolve(context.Background(), g.id, 1, token); !errors.Is(e, ErrHistoryUnavailable) || g.cutoffs() != 0 {
				t.Fatal("a directory was served under a sealed file's token", e)
			}
		} else {
			s, e := g.h.history.pinShared(context.Background(), g.root, g.id, 1)
			if e != nil {
				t.Fatal(e)
			}
			b, e := g.h.history.binding(context.Background(), g.id, 1, s.Token)
			if e != nil || b.seal != nil || s.Token[:16] == token[:16] {
				t.Fatalf("a directory was pinned as sealed: %s, like %s, %v", s.Token, token, e)
			}
		}
		if e := errors.Join(os.Rename(g.dir, aside), os.Rename(sealed+".away", sealed)); e != nil {
			t.Fatal(e)
		}
	}
}

// Two sealed files that differ only in a fidelity finding, which neither the
// views' chain nor any count shows, do not answer for each other.
func TestSealedHistoryTokenNamesTheFile(t *testing.T) {
	sealed := func(detail string) (*visualGUI, libraryHistoryBinding) {
		g := newVisualGUI(t, "stopped")
		g.begin(1, 80, 24)
		g.view(0, visualGUIText("SAME"))
		g.finding(1, fidelity.ClassPalette, fidelity.KindOpen, detail)
		g.completeAt(300)
		g.acknowledge()
		sealMarksGUI(t, g)
		b, e := observeHistory(context.Background(), g.root, g.id, 1)
		if e != nil {
			t.Fatal(e)
		}
		return g, b
	}
	one, a := sealed("one")
	two, b := sealed("two")
	digest := b.seal
	b.seal = a.seal
	first, _ := a.source()
	if second, _ := b.source(); first != second {
		t.Fatal("the files differ in more than their finding")
	}
	b.seal = digest
	token := visualPinViewer(t, one, 1)
	if e := two.h.history.resolve(context.Background(), two.id, 1, token); !errors.Is(e, ErrHistoryUnavailable) {
		t.Fatal("another file answered for the token", e)
	}
}

// A binding lives exactly as long as its cutoff, whatever expires, is evicted or
// restored around it.
func TestHistoryBindingFollowsItsCutoff(t *testing.T) {
	g := restoreFixture(t, true)
	token := visualPinViewer(t, g, 1)
	h := g.h.history
	ctx := context.Background()
	// A slow request that saw the token expired must not undo its restoring.
	g.expireHistory()
	b, e := h.binding(ctx, g.id, 1, token)
	if e != nil {
		t.Fatal(e)
	}
	h.forget(token)
	if kept, ok := h.bindings[token]; !ok || kept.visual != b.visual {
		t.Fatal("a held cutoff lost its binding, or restoring returned another one")
	}
	// A cutoff that is gone is neither bound nor shared.
	key := historySharedKey{g.id, 1}
	h.store.mu.Lock()
	cutoff := h.store.cutoffs[token].cutoff
	delete(h.store.cutoffs, token)
	h.store.mu.Unlock()
	_ = cutoff.Close()
	if _, e := h.bind(token, &b, key, true); !errors.Is(e, ErrHistoryUnavailable) || len(h.bindings) != 0 || len(h.shared) != 0 {
		t.Fatal("bound a cutoff that is gone", e, len(h.bindings), len(h.shared))
	}

	// More recordings than fit, all asked for at once, while cutoffs vanish.
	recordings, tokens := []*visualGUI{g}, []string{token}
	for i := range historyCutoffsMax + 2 {
		r := addRestoreSealed(t, g.root, i)
		s, e := h.pinShared(ctx, g.root, r.id, 1)
		if e != nil {
			t.Fatal(e)
		}
		recordings, tokens = append(recordings, r), append(tokens, s.Token)
	}
	var group sync.WaitGroup
	for worker := range 6 {
		group.Go(func() {
			for i := range 30 {
				n := (worker*7 + i) % len(recordings)
				b, e := h.binding(ctx, recordings[n].id, 1, tokens[n])
				if e != nil || b.recording != recordings[n].id || b.visual == nil {
					t.Errorf("%d: %v", n, e)
				}
				if i%10 == 9 {
					g.expireHistory()
				}
			}
		})
	}
	group.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	if n := len(h.store.cutoffs); n == 0 || n > historyCutoffsMax {
		t.Fatal("cutoffs held", n)
	}
	for token := range h.store.cutoffs {
		if _, ok := h.bindings[token]; !ok {
			t.Error("a held cutoff has no binding")
		}
	}
}

// The digest names the file only if the seal is what seal.Open would accept.
func TestSealDigestIsVerified(t *testing.T) {
	g := restoreFixture(t, true)
	path := filepath.Join(g.root, g.id+".areel")
	original, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	fake := sha256.Sum256([]byte(`{"fake":true}`))
	long := strings.Repeat("x", 64<<10+1)
	sum := sha256.Sum256([]byte(long))
	for name, change := range map[string]struct {
		query string
		args  []any
		valid bool
	}{
		"untouched":          {query: `SELECT 1`, valid: true},
		"matching":           {query: `UPDATE seal SET manifest = ?, digest = ?`, args: []any{`{"fake":true}`, fake[:]}, valid: true},
		"zero digest":        {query: `UPDATE seal SET manifest = ?, digest = zeroblob(32)`, args: []any{`{"fake":true}`}},
		"changed manifest":   {query: `UPDATE seal SET manifest = manifest || ' '`},
		"short digest":       {query: `UPDATE seal SET digest = zeroblob(31)`},
		"oversized digest":   {query: `UPDATE seal SET digest = zeroblob(8 << 20)`},
		"oversized manifest": {query: `UPDATE seal SET manifest = ?, digest = ?`, args: []any{long, sum[:]}},
		"no row":             {query: `DELETE FROM seal`},
	} {
		t.Run(name, func(t *testing.T) {
			copied := filepath.Join(t.TempDir(), g.id+".areel")
			if e := os.WriteFile(copied, original, 0600); e != nil {
				t.Fatal(e)
			}
			db, e := sql.Open("sqlite", "file:"+copied)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = db.Exec(change.query, change.args...); e != nil {
				t.Fatal(e)
			}
			if e = db.Close(); e != nil {
				t.Fatal(e)
			}
			r, e := visualstore.OpenSealed(copied)
			if e != nil {
				t.Fatal(e)
			}
			defer r.Close()
			if digest, e := r.SealDigest(context.Background()); (e == nil) != change.valid || (digest != nil) != change.valid {
				t.Fatalf("%x %v", digest, e)
			}
		})
	}
}

// One observation describes one file, also when another takes its place in the
// middle of it.
func TestObserveHistoryWhileTheFileIsReplaced(t *testing.T) {
	sealed := func(started string) (*visualGUI, string) {
		g := newVisualGUIState(t, State{ID: strings.Repeat("e", 32), Target: fakeTarget("replaced"), Status: "stopped", Context: &RecordingContext{WorkingDirectory: started}})
		restoreFill(t, g, "VIEW", true)
		return g, filepath.Join(g.root, g.id+".areel")
	}
	g, path := sealed("/one")
	_, other := sealed("/two")
	pairs := map[string]string{} // digest to the directory named in the same file
	files := []string{path, other}
	for i, file := range files {
		f, e := seal.Open(file)
		if e != nil {
			t.Fatal(e)
		}
		pairs[string(f.Digest)] = []string{"/one", "/two"}[i]
		f.Close()
		// Keep both beside the library, on its file system.
		files[i] = filepath.Join(g.root, fmt.Sprintf(".file-%d", i))
		if out, e := exec.Command("cp", "-a", file, files[i]).CombinedOutput(); e != nil {
			t.Fatal(e, string(out))
		}
	}
	put := func(file string) {
		if e := errors.Join(os.Link(file, path+".next"), os.Rename(path+".next", path)); e != nil {
			t.Error(e)
		}
		_ = os.Remove(path + ".next") // Left when path was this file already.
	}
	started := time.Now()
	put(files[0])
	if _, e := observeHistory(context.Background(), g.root, g.id, 1); e != nil {
		t.Fatal(e)
	}
	usual := time.Since(started)
	noticed := 0
	for i := range 300 {
		put(files[0])
		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(usual * time.Duration(i%30) / 30)
			put(files[1])
		}()
		b, e := observeHistory(context.Background(), g.root, g.id, 1)
		<-done
		if e != nil {
			noticed++
		} else if want := pairs[string(b.seal)]; b.state.Context.WorkingDirectory != want {
			t.Fatalf("the state of %s with the digest of %s", b.state.Context.WorkingDirectory, want)
		}
	}
	t.Logf("%d of 300 replacements noticed", noticed)
}
