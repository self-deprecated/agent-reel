//go:build linux && browser

package reel

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// reopenBrowser serves a recording to a real browser through a server that
// outlives its library handler, so a restart keeps the address. down makes the
// server drop connections, busy makes it refuse history for now. Before either,
// a history request waits for held, if there is one, to close.
type reopenBrowser struct {
	*visualGUI
	ctx        context.Context
	base       string
	down, busy atomic.Bool
	held       atomic.Pointer[chan struct{}]
	now        atomic.Pointer[libraryHandler]
}

func newReopenBrowser(t *testing.T, sealed bool) *reopenBrowser {
	t.Helper()
	b := &reopenBrowser{visualGUI: reopenFixture(t, sealed)}
	b.now.Store(b.h)
	b.base = b.serve(func(w http.ResponseWriter, r *http.Request) bool {
		if held := b.held.Load(); held != nil && strings.HasPrefix(r.URL.Path, "/history/") {
			<-*held
		}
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
	dvrSafetyText(b.t, b.ctx, "VIEW-AT-")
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
				// Paused cases start early: whatever the machine, the position stays
				// well before the views that end them.
				from := 28.0
				if c.action != "play on" {
					from = 5
				}
				token := b.open(from)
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
				if n := b.histories(); n != 0 {
					t.Fatal("a history was opened by itself", n)
				}
				var label string
				runBrowser(t, b.ctx, chromedp.Text(`[data-history-reopen]`, &label))
				if !strings.HasPrefix(label, "Continue from ") {
					t.Fatal("button", label)
				}
				dvrSafetyNavigate(t, b.ctx, `document.querySelector('[data-history-reopen]').click()`)
				runBrowser(t, b.ctx, chromedp.Poll(`document.querySelector('#player-status')?.dataset.state==='playing'`, nil))
				var at float64
				runBrowser(t, b.ctx, chromedp.Evaluate(`Number(new URLSearchParams(location.search).get('at'))`, &at))
				if dvrSafetyToken(t, b.ctx) == token || at < from || at > 70 {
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
	b.open(5)
	dvrSafetyPause(t, b.ctx)
	b.down.Store(true)
	dvrSafetyScrub(t, b.ctx, 200.0/300)
	runBrowser(t, b.ctx, chromedp.Poll(`document.querySelector('#player-status')?.textContent==='Playback stopped: the library is not answering.'&&document.querySelector('[data-history-reopen]')?.textContent.startsWith('Try again from 0:')`, nil))
	b.quiet()
	b.lose("restart")
	b.down.Store(false)
	dvrSafetyNavigate(t, b.ctx, `document.querySelector('[data-history-reopen]').click()`)
	dvrSafetyText(t, b.ctx, "VIEW-AT-")
}

// report has the player frame say, as the player does, how long its view is and
// where it stands, and then fail.
func (b *reopenBrowser) report(duration, at string) {
	b.t.Helper()
	// The player's own duration comes first, so that the one given here stays.
	runBrowser(b.t, b.ctx,
		chromedp.Poll(`!!document.querySelector('#terminal-frame')?.contentDocument?.querySelector('.ap-time-elapsed')?.dataset.duration`, nil),
		chromedp.Evaluate(`document.querySelector('#terminal-frame').contentWindow.eval("for(const m of [{state:'duration',duration:`+duration+`},{state:'time',time:`+at+`},{state:'error'}])parent.postMessage({agentReel:'player',...m},location.origin)")`, nil),
		chromedp.Poll(`!document.querySelector('#terminal-frame')&&!!document.querySelector('[data-history-reopen]')`, nil))
}

func (b *reopenBrowser) button() (href, label string) {
	b.t.Helper()
	runBrowser(b.t, b.ctx, chromedp.Evaluate(`document.querySelector('[data-history-reopen]').getAttribute('href')`, &href), chromedp.Text(`[data-history-reopen]`, &label))
	return href, label
}

// The button's target is always a position the server plays, labelled as the
// server labels it, also when the player reports a time outside its view.
func TestBrowserHistoryButtonPosition(t *testing.T) {
	for _, kind := range []string{"sealed", "live"} {
		t.Run(kind, func(t *testing.T) {
			b := newReopenBrowser(t, kind == "sealed")
			for _, c := range []struct{ duration, at, target, label string }{
				{"300", "-0.0004", "0", "0:00"},
				{"300", "70.5019", "70.501", "1:10"},
				{"300", "300.0196", "300", "5:00"}, // Past the end, as after a stall.
				{"undefined", "300.0196", "300", "5:00"},
				{"NaN", "300.0196", "300", "5:00"},
				{"7200", "3671", "3671", "1:01:11"},
			} {
				b.open(70)
				b.report(c.duration, c.at)
				href, label := b.button()
				if !strings.HasSuffix(href, "&at="+c.target) || !strings.HasSuffix(label, " from "+c.label) {
					t.Errorf("%s of %s: %s, %q", c.at, c.duration, href, label)
				}
				if status, page := visualGet(t, b.base+href); status != http.StatusOK || strings.Contains(string(page), `id="terminal-frame"`) != (c.duration != "7200") {
					t.Errorf("%s of %s: the button leads to a page without a player (%d)", c.at, c.duration, status)
				}
			}
			if kind == "sealed" {
				return
			}
			// The recording grows while its view stands at the end.
			b.open(70)
			b.commit(400)
			b.acknowledge()
			b.report("300", "300.0196")
			b.lose("restart")
			href, _ := b.button()
			if status, page := visualGet(t, b.base+href); !strings.HasSuffix(href, "&at=300") || status != http.StatusOK || !strings.Contains(string(page), `id="terminal-frame"`) {
				t.Errorf("after growing: %s, %d", href, status)
			}
		})
	}
}

// A busy library is named as such. A player that never told its length leaves
// the position the page was opened at.
func TestBrowserHistoryBusyLibrary(t *testing.T) {
	b := newReopenBrowser(t, true)
	b.busy.Store(true)
	runBrowser(t, b.ctx, chromedp.Navigate(b.base+viewerURL(b.id, "history", 1, 70)), chromedp.Poll(`document.querySelector('#player-status')?.textContent==='Playback stopped: the library is busy.'`, nil))
	if href, label := b.button(); !strings.HasSuffix(href, "&at=70") || label != "Try again from 1:10" {
		t.Fatal(href, label)
	}
	b.quiet()
}

// The player reads 0 while its first load runs. Nobody takes that for its
// position: not the page when the load fails, however late, nor a speed switch
// made meanwhile. The load is held until the frame has had two chances to report.
func TestBrowserHistorySlowFirstLoadKeepsPosition(t *testing.T) {
	for _, c := range []struct{ outcome, status, label string }{
		{"busy", "Playback stopped: the library is busy.", "Try again from 1:10"},
		{"expired", "This saved view has expired.", "Continue from 1:10"},
		{"down", "Playback stopped: the library is not answering.", "Try again from 1:10"},
		{"plays", "Playing", ""},
		{"speed switch", "Playing", ""},
		{"seek", "Playing", ""},
	} {
		t.Run(c.outcome, func(t *testing.T) {
			b := newReopenBrowser(t, true)
			// The frame's one 500 ms interval reports the position.
			addScript(t, b.ctx, `if(location.pathname.startsWith('/player/')){const set=window.setInterval;window.ticks=0;window.setInterval=(f,ms,...a)=>set(ms===500?()=>{void f();window.ticks++}:f,ms,...a)}`)
			held := make(chan struct{})
			release := sync.OnceFunc(func() { close(held) })
			t.Cleanup(release)
			b.held.Store(&held)
			const frame = `document.querySelector('#terminal-frame')`
			ticked := chromedp.Poll(frame+`?.contentWindow?.ticks>=2`, nil)
			runBrowser(t, b.ctx, chromedp.Navigate(b.base+viewerURL(b.id, "history", 1, 70)), ticked)
			switch c.outcome {
			case "busy":
				b.busy.Store(true)
			case "expired":
				b.lose("restart")
			case "down":
				b.down.Store(true)
			case "seek":
				runBrowser(t, b.ctx, chromedp.Evaluate(frame+`.contentWindow.postMessage({agentReel:'seek',at:150},location.origin)`, nil))
			case "speed switch":
				runBrowser(t, b.ctx, chromedp.Evaluate(frame+`.contentDocument.querySelector('.reel-speed').click()`, nil))
			}
			release()
			runBrowser(t, b.ctx, chromedp.Poll(`document.querySelector('#player-status')?.textContent===`+strconv.Quote(c.status), nil))
			if c.label != "" {
				if href, label := b.button(); !strings.HasSuffix(href, "&at=70") || label != c.label {
					t.Fatal(href, label)
				}
				return
			}
			if c.outcome == "seek" {
				dvrSafetyText(t, b.ctx, "VIEW-AT-130.0")
				return
			}
			dvrSafetyText(t, b.ctx, "VIEW-AT-070.0")
			if c.outcome == "speed switch" {
				runBrowser(t, b.ctx, chromedp.Poll(frame+`.contentDocument.querySelector('.reel-speed')?.textContent==='1.5×'`, nil))
			}
		})
	}
}

// The button takes the keyboard focus over from the player it replaces, and
// from nothing else.
func TestBrowserHistoryButtonFocus(t *testing.T) {
	b := newReopenBrowser(t, true)
	for focus, want := range map[string]bool{"#terminal-frame": true, "a.brand,.viewer-bar a": false} {
		b.open(70)
		var focused, moved bool
		runBrowser(t, b.ctx, chromedp.Evaluate(`(()=>{const e=document.querySelector('`+focus+`');e.focus();return document.activeElement===e})()`, &focused))
		b.report("300", "70")
		runBrowser(t, b.ctx, chromedp.Evaluate(`document.activeElement===document.querySelector('[data-history-reopen]')`, &moved))
		if !focused || moved != want {
			t.Errorf("focus on %s: %v, moved to the button: %v", focus, focused, moved)
		}
	}
}
