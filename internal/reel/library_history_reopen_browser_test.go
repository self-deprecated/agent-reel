//go:build linux && browser

package reel

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// reopenBrowser serves a recording to a real browser through a server that
// outlives its library handler, so a restart keeps the address. down makes the
// server drop connections, busy makes it refuse history for now.
type reopenBrowser struct {
	*visualGUI
	ctx        context.Context
	base       string
	down, busy atomic.Bool
	now        atomic.Pointer[libraryHandler]
}

func newReopenBrowser(t *testing.T, sealed bool) *reopenBrowser {
	t.Helper()
	b := &reopenBrowser{visualGUI: reopenFixture(t, sealed)}
	b.now.Store(b.h)
	b.base = b.serve(func(w http.ResponseWriter, r *http.Request) bool {
		if b.down.Load() {
			panic(http.ErrAbortHandler)
		}
		if b.busy.Load() && strings.HasPrefix(r.URL.Path, "/history/") {
			libraryError(w, http.StatusServiceUnavailable)
			return true
		}
		b.now.Load().ServeHTTP(w, r)
		return true
	})
	b.ctx = libraryBrowser(t)
	visualBrowserCapture(t, b.ctx)
	return b
}

func (b *reopenBrowser) lose(how string) {
	b.loseHistory(how)
	b.now.Store(b.h)
}

func (b *reopenBrowser) open(at float64) string {
	b.t.Helper()
	runBrowser(b.t, b.ctx, chromedp.Navigate(b.base+viewerURL(b.id, "history", 1, at)))
	dvrSafetyText(b.t, b.ctx, "VIEW-AT-000.0")
	return dvrSafetyToken(b.t, b.ctx)
}

// quiet fails when the page asks for a history or itself again. The rest of a
// page (marks, links) loads on its own.
func (b *reopenBrowser) quiet() {
	b.t.Helper()
	asked := func() (n int) {
		for _, p := range b.requests.all() {
			if strings.HasPrefix(p, "/history/") || strings.HasPrefix(p, "/player/") || strings.HasPrefix(p, "/recordings/") {
				n++
			}
		}
		return n
	}
	before := asked()
	runBrowser(b.t, b.ctx, chromedp.Sleep(1200*time.Millisecond))
	if n := asked(); n != before {
		b.t.Fatalf("the page asked %d times more by itself", n-before)
	}
}

// Every way to lose an open history ends in the same place: the page says that
// its view expired and has one button, which goes on from the same position.
func TestBrowserExpiredHistoryOffersToContinue(t *testing.T) {
	for _, kind := range []string{"sealed", "live"} {
		for _, c := range []struct{ how, action string }{{"restart", "play on"}, {"restart", "paused, seek"}, {"restart", "reload"}, {"expiry", "play on"}, {"expiry", "paused, seek"}, {"expiry", "reload"}} {
			t.Run(kind+"/"+c.how+"/"+c.action, func(t *testing.T) {
				b := newReopenBrowser(t, kind == "sealed")
				if c.action == "play on" {
					// Short windows, so that playing soon needs a new one.
					b.h.history.visual.budgets.WindowSpan = time.Second
				}
				token := b.open(28)
				if c.action != "play on" {
					dvrSafetyPause(t, b.ctx)
				}
				b.lose(c.how)
				switch c.action {
				case "paused, seek":
					// To the last of three windows: the player holds the first two.
					dvrSafetyScrub(t, b.ctx, 200.0/300)
				case "reload":
					runBrowser(t, b.ctx, chromedp.Reload())
				}
				runBrowser(t, b.ctx, chromedp.Poll(`!document.querySelector('#terminal-frame')&&document.querySelector('#player-status')?.textContent==='This saved view has expired.'&&document.querySelectorAll('.player-notice a').length===1`, nil))
				b.quiet()
				if n := len(b.h.history.store.cutoffs); n != 0 {
					t.Fatal("a history was opened by itself", n)
				}
				var label string
				runBrowser(t, b.ctx, chromedp.Text(`[data-history-reopen]`, &label))
				if !strings.HasPrefix(label, "Continue from 0:") {
					t.Fatal("button", label)
				}
				dvrSafetyNavigate(t, b.ctx, `document.querySelector('[data-history-reopen]').click()`)
				runBrowser(t, b.ctx, chromedp.Poll(`document.querySelector('#player-status')?.dataset.state==='playing'`, nil))
				var at float64
				runBrowser(t, b.ctx, chromedp.Evaluate(`Number(new URLSearchParams(location.search).get('at'))`, &at))
				if dvrSafetyToken(t, b.ctx) == token || at < 28 || at > 40 {
					t.Fatalf("continued at %gs", at)
				}
			})
		}
	}
}

// With the library gone the page says so once, and the button works when it is
// back.
func TestBrowserHistoryLibraryNotAnswering(t *testing.T) {
	b := newReopenBrowser(t, true)
	b.open(28)
	dvrSafetyPause(t, b.ctx)
	b.down.Store(true)
	dvrSafetyScrub(t, b.ctx, 200.0/300)
	runBrowser(t, b.ctx, chromedp.Poll(`document.querySelector('#player-status')?.textContent==='Playback stopped: the library is not answering.'&&document.querySelector('[data-history-reopen]')?.textContent.startsWith('Try again from 0:2')`, nil))
	b.quiet()
	b.lose("restart")
	b.down.Store(false)
	dvrSafetyNavigate(t, b.ctx, `document.querySelector('[data-history-reopen]').click()`)
	dvrSafetyText(t, b.ctx, "VIEW-AT-000.0")
}

// A busy library is named as such, and the button's target is always a position
// the server accepts, labelled as the server labels it.
func TestBrowserHistoryBusyAndPosition(t *testing.T) {
	b := newReopenBrowser(t, true)
	for at, want := range map[string][2]string{"-0.0004": {"0", "0:00"}, "70.5019": {"70.501", "1:10"}, "3671": {"3671", "1:01:11"}} {
		runBrowser(t, b.ctx, chromedp.Navigate(b.base+viewerURL(b.id, "history", 1, 70)), chromedp.Poll(`document.querySelector('#player-status')?.dataset.state==='playing'`, nil))
		b.busy.Store(true)
		var href, label string
		runBrowser(t, b.ctx,
			chromedp.Evaluate(`document.querySelector('#terminal-frame').contentWindow.eval("parent.postMessage({agentReel:'player',state:'time',time:`+at+`},location.origin);parent.postMessage({agentReel:'player',state:'error'},location.origin)")`, nil),
			chromedp.Poll(`document.querySelector('#player-status').textContent==='Playback stopped: the library is busy.'`, nil),
			chromedp.Evaluate(`document.querySelector('[data-history-reopen]').getAttribute('href')`, &href), chromedp.Text(`[data-history-reopen]`, &label))
		b.busy.Store(false)
		if !strings.HasSuffix(href, "&at="+want[0]) || label != "Try again from "+want[1] {
			t.Errorf("position %s: %s, %q", at, href, label)
		}
		if status, _ := visualGet(t, b.base+href); status != http.StatusOK {
			t.Errorf("position %s: the button leads to %d", at, status)
		}
	}
}
