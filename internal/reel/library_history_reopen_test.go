package reel

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// reopenFixture is one recording of 300 seconds, sealed or still being captured.
// Its screen changes often between 30 and 57 seconds.
func reopenFixture(t *testing.T, sealed bool) *visualGUI {
	t.Helper()
	status := "recording"
	if sealed {
		status = "stopped"
	}
	g := newVisualGUI(t, status)
	g.begin(1, 80, 24)
	views := []float64{0}
	for at := 30.0; at <= 57; at += 1.5 {
		views = append(views, at)
	}
	for _, at := range append(views, 70, 130) {
		g.view(at, visualGUIText(fmt.Sprintf("VIEW-AT-%05.1f", at)))
	}
	if sealed {
		g.completeAt(300)
	} else {
		g.commit(300)
	}
	g.acknowledge()
	if sealed {
		sealMarksGUI(t, g)
	}
	return g
}

// loseHistory drops every open history: how is "restart", a fresh handler on the
// same root, or "expiry", half an hour without a request.
func (g *visualGUI) loseHistory(how string) {
	g.t.Helper()
	if how == "expiry" {
		s := g.h.history.store
		s.mu.Lock()
		defer s.mu.Unlock()
		now := s.now().Add(historyCutoffIdle + time.Minute)
		s.now = func() time.Time { return now }
		return
	}
	h, e := newLibraryHandler(g.root, "127.0.0.1:43210")
	if e != nil {
		g.t.Fatal(e)
	}
	g.t.Cleanup(h.close)
	h.access, h.history.visual = g.h.access, g.h.history.visual
	g.h.close()
	g.h = h
}

// histories counts the open ones.
func (g *visualGUI) histories() int {
	s := g.h.history.store
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.cutoffs)
}

// A page whose history is gone says so and has one button, which keeps the
// position. Loading it, however often, opens no other history by itself.
func TestExpiredHistoryPageOffersToContinue(t *testing.T) {
	for _, sealed := range []bool{true, false} {
		for _, how := range []string{"restart", "expiry"} {
			t.Run(fmt.Sprintf("sealed=%v/%s", sealed, how), func(t *testing.T) {
				g := reopenFixture(t, sealed)
				token := visualPinViewer(t, g, 1)
				playing := libraryRequest(g.h, historyViewerURL(g.id, 1, 70.5, token), nil).Body.String()
				if strings.Contains(playing, "data-history-reopen") || !strings.Contains(playing, `data-reopen="/recordings/`+g.id+`?mode=history&amp;segment=1&amp;at="`) {
					t.Fatal("a playing page shows the button or lacks its target")
				}
				g.loseHistory(how)
				for range 3 {
					w := libraryRequest(g.h, historyViewerURL(g.id, 1, 70.5, token), nil)
					if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, ">This saved view has expired.<") || strings.Contains(body, `id="terminal-frame"`) || strings.Count(body, "data-history-reopen") != 1 ||
						!strings.Contains(body, `href="/recordings/`+g.id+`?mode=history&amp;segment=1&amp;at=70.5" data-history-reopen>Continue from 1:10</a>`) {
						t.Fatal(w.Code, body)
					}
				}
				if n := g.histories(); n != 0 {
					t.Fatal("a page load opened a history by itself", n)
				}
				w := libraryRequest(g.h, viewerURL(g.id, "history", 1, 70.5), nil)
				if to := w.Header().Get("Location"); w.Code != http.StatusSeeOther || !strings.Contains(to, "at=70.5&cutoff=") || strings.Contains(to, token) {
					t.Fatal(w.Code, to)
				}
			})
		}
	}
}
