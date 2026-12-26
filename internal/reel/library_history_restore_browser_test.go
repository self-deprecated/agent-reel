//go:build linux && browser

package reel

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// restoreBrowser serves a recording to a real browser through a server that
// outlives its library handler, so restarting keeps the address. down makes
// the server drop connections.
type restoreBrowser struct {
	*visualGUI
	ctx   context.Context
	base  string
	down  atomic.Bool
	short bool // one-second windows, so that playing soon needs a new one
	now   atomic.Pointer[libraryHandler]
}

func newRestoreBrowser(t *testing.T, sealed, short bool) *restoreBrowser {
	t.Helper()
	status := "recording"
	if sealed {
		status = "stopped"
	}
	b := &restoreBrowser{visualGUI: newVisualGUI(t, status), short: short}
	b.begin(1, 80, 24)
	for _, at := range []float64{0, 30, 31.5, 33, 34.5, 70, 130} {
		b.view(at, visualGUIText(fmt.Sprintf("VIEW-AT-%05.1f", at)))
	}
	if sealed {
		b.completeAt(300)
	} else {
		b.commit(300)
	}
	b.acknowledge()
	if sealed {
		sealMarksGUI(t, b.visualGUI)
	}
	b.use()
	b.base = b.serve(func(w http.ResponseWriter, r *http.Request) bool {
		if b.down.Load() {
			panic(http.ErrAbortHandler)
		}
		b.now.Load().ServeHTTP(w, r)
		return true
	})
	b.ctx = libraryBrowser(t)
	visualBrowserCapture(t, b.ctx)
	return b
}

func (b *restoreBrowser) use() {
	if b.short {
		b.h.history.visual.budgets.WindowSpan = time.Second
	}
	b.now.Store(b.h)
}

func (b *restoreBrowser) die(how string) {
	if how == "expiry" {
		b.expireHistory()
		return
	}
	b.restart()
	b.use()
}

func (b *restoreBrowser) open(at float64) string {
	b.t.Helper()
	runBrowser(b.t, b.ctx, chromedp.Navigate(b.base+viewerURL(b.id, "history", 1, at)))
	dvrSafetyText(b.t, b.ctx, "VIEW-AT-000.0")
	return dvrSafetyToken(b.t, b.ctx)
}

func (b *restoreBrowser) pages() int { return b.requests.count("/recordings/" + b.id) }

// asked counts the requests that open or play a history. The rest of a page
// (marks, links) loads on its own.
func (b *restoreBrowser) asked() (n int) {
	for _, p := range b.requests.all() {
		if strings.HasPrefix(p, "/history/") || strings.HasPrefix(p, "/player/") || strings.HasPrefix(p, "/recordings/") {
			n++
		}
	}
	return n
}

// seekUncached moves the player to a window it cannot have fetched yet: it
// holds the first two of three.
func (b *restoreBrowser) seekUncached() {
	b.t.Helper()
	for _, p := range b.requests.all() {
		if strings.HasPrefix(p, "/history/") && strings.HasSuffix(p, "/2") {
			b.t.Fatal("the last window was fetched already")
		}
	}
	dvrSafetyScrub(b.t, b.ctx, 200.0/300)
}

// playing waits for text in the player of a page that never complained.
func (b *restoreBrowser) playing(text, token string) {
	b.t.Helper()
	dvrSafetyText(b.t, b.ctx, text)
	var fine bool
	runBrowser(b.t, b.ctx, chromedp.Evaluate(`!document.querySelector('#player-status').hasAttribute('data-problem')&&!document.querySelector('[data-history-reopen]')`, &fine))
	if !fine || dvrSafetyToken(b.t, b.ctx) != token {
		b.t.Fatal("playback did not go on under the same cutoff")
	}
}

// A sealed recording plays on, in the same document, after its cutoff died.
func TestBrowserSealedHistorySurvivesDeadCutoff(t *testing.T) {
	for _, how := range []string{"restart", "expiry"} {
		t.Run(how+"/playing", func(t *testing.T) {
			b := newRestoreBrowser(t, true, true)
			token := b.open(28)
			pages := b.pages()
			b.die(how)
			b.playing("VIEW-AT-034.5", token)
			if b.pages() != pages {
				t.Fatal("the page was reloaded")
			}
		})
		t.Run(how+"/paused", func(t *testing.T) {
			b := newRestoreBrowser(t, true, false)
			token := b.open(28)
			dvrSafetyPause(t, b.ctx)
			b.die(how)
			b.seekUncached()
			b.playing("VIEW-AT-130.0", token)
			b.die(how)
			runBrowser(t, b.ctx, chromedp.Reload())
			b.playing("VIEW-AT-000.0", token)
		})
	}
}

// A recording still being captured may have moved on: the page says that its
// view expired and offers one button, which opens the saved footage at the same
// position. Nothing happens until it is clicked.
func TestBrowserLiveHistoryOffersToContinue(t *testing.T) {
	for _, c := range []struct{ how, action string }{{"restart", "play"}, {"restart", "seek"}, {"restart", "reload"}, {"expiry", "seek"}, {"expiry", "reload"}} {
		t.Run(c.how+"/"+c.action, func(t *testing.T) {
			b := newRestoreBrowser(t, false, c.action == "play")
			token := b.open(28)
			if c.action != "play" {
				dvrSafetyPause(t, b.ctx)
			}
			b.view(310, visualGUIText("GROWN"))
			b.commit(400)
			b.acknowledge()
			b.die(c.how)
			switch c.action {
			case "seek":
				b.seekUncached()
			case "reload":
				runBrowser(t, b.ctx, chromedp.Reload())
			}
			runBrowser(t, b.ctx, chromedp.Poll(`!document.querySelector('#terminal-frame')&&document.querySelector('#player-status')?.textContent.startsWith('This saved view has expired.')&&document.querySelectorAll('.player-notice a').length===1`, nil))
			before := b.asked()
			var label string
			runBrowser(t, b.ctx, chromedp.Sleep(1500*time.Millisecond), chromedp.Text(`[data-history-reopen]`, &label))
			if n := b.asked(); n != before || b.cutoffs() != 0 {
				t.Fatalf("the dead page kept asking: %d requests, %d cutoffs", n-before, b.cutoffs())
			}
			if !strings.HasPrefix(label, "Continue from ") {
				t.Fatal("button", label)
			}
			dvrSafetyNavigate(t, b.ctx, `document.querySelector('[data-history-reopen]').click()`)
			runBrowser(t, b.ctx, chromedp.Poll(`document.querySelector('#player-status')?.dataset.state==='playing'`, nil))
			if dvrSafetyToken(t, b.ctx) == token || b.cutoffs() != 1 {
				t.Fatal("no fresh history")
			}
			var at, duration float64
			runBrowser(t, b.ctx, chromedp.Evaluate(`Number(new URLSearchParams(location.search).get('at'))`, &at))
			visualPlayerCall(t, b.ctx, `player.getDuration()`, &duration)
			if at < 28 || at > 40 || duration != 400 {
				t.Fatalf("continued at %gs of %gs", at, duration)
			}
		})
	}
}

// With the library gone the page says so once, and the button works when it is
// back.
func TestBrowserHistoryLibraryNotAnswering(t *testing.T) {
	b := newRestoreBrowser(t, true, false)
	token := b.open(28)
	dvrSafetyPause(t, b.ctx)
	b.down.Store(true)
	b.seekUncached()
	runBrowser(t, b.ctx, chromedp.Poll(`document.querySelector('#player-status')?.textContent==='Playback stopped: the library is not answering.'&&document.querySelector('[data-history-reopen]')?.textContent.startsWith('Try again from 00:2')`, nil))
	before := b.asked()
	runBrowser(t, b.ctx, chromedp.Sleep(time.Second))
	if n := b.asked(); n != before {
		t.Fatal("the page kept asking", n-before)
	}
	b.die("restart")
	b.down.Store(false)
	dvrSafetyNavigate(t, b.ctx, `document.querySelector('[data-history-reopen]').click()`)
	b.playing("VIEW-AT-000.0", token)
}
