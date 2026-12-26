//go:build linux && browser

package reel

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/chromedp"
)

// manyMarksFixture is a sealed hour with n marks by you, the agent and tools in
// turn, and a screen that changes ten times a second for its first half minute.
func manyMarksFixture(t *testing.T, n int) *visualGUI {
	t.Helper()
	g := newVisualGUI(t, "stopped")
	g.begin(1, 80, 24)
	for i := range 300 {
		g.view(float64(i)/10, visualGUIText(fmt.Sprintf("BUSY-%03d", i)))
	}
	g.completeAt(3600)
	g.acknowledge()
	a := newVisualActivity(t, g.dir, g.state)
	for i := range n {
		at := 40 + 3500*float64(i)/float64(n)
		a.add(roleEnvelope(fmt.Sprintf("mark-%d", i), []string{"user", "assistant", "toolResult"}[i%3]), true, nil, estimatedAt(1, 300, 29.9, at))
	}
	a.commit()
	a.close()
	return sealMarksGUI(t, g)
}

// Thousands of ticks cost the page once, when they appear. This counts the work
// that made them slow: reading every tick's label at each change of the screen,
// laying out a hidden tooltip for each, and inheriting box-sizing explicitly,
// which takes Chromium time quadratic in their number.
func TestBrowserManyMarksCostOnce(t *testing.T) {
	const marks = 3000
	g := manyMarksFixture(t, marks)
	base := g.serve(nil)
	ctx := libraryBrowser(t)
	addScript(t, ctx, `if(location.pathname.startsWith('/player/')){const find=Element.prototype.querySelector;window.labelReads=0;Element.prototype.querySelector=function(s){if(s==='.ap-tooltip')window.labelReads++;return find.call(this,s)}}`)
	const frame = `document.querySelector('#terminal-frame')`
	const ticks = `[...` + frame + `.contentDocument.querySelectorAll('.ap-marker-container')]`
	tagged := chromedp.Poll(fmt.Sprintf(`document.querySelector('#player-status')?.dataset.state==='playing'&&%s.contentDocument.querySelectorAll('.ap-marker-container[data-who]').length===%d`, frame, marks), nil, chromedp.WithPollingTimeout(30*time.Second))
	type work struct{ Reads, Tooltips, Inheriting, Wrong int }
	count := func() (w work) {
		t.Helper()
		runBrowser(t, ctx, chromedp.Evaluate(`(()=>{const w=`+frame+`.contentWindow,ticks=`+ticks+`,bar=w.document.querySelector('.ap-control-bar'),who={You:'you',Agent:'agent',Tool:'tool'};
 bar.style.boxSizing='content-box';
 const Inheriting=ticks.flatMap(t=>[t,...t.children]).filter(e=>w.getComputedStyle(e).boxSizing!=='border-box').length;
 bar.style.boxSizing='';
 return {Reads:w.labelReads,Inheriting,Tooltips:ticks.filter(t=>t.lastElementChild.getClientRects().length).length,Wrong:ticks.filter(t=>who[t.lastElementChild.textContent.split(' - ')[1]]!==t.dataset.who).length}})()`, &w))
		return w
	}
	runBrowser(t, ctx, chromedp.Navigate(base+viewerURL(g.id, "history", 1, 0)), tagged)
	if w := count(); w != (work{Reads: marks}) {
		t.Fatalf("opening: %+v", w)
	}
	// Twenty changes of the screen later.
	runBrowser(t, ctx, chromedp.Poll(`Number(`+frame+`.contentDocument.querySelector('.ap-term').textContent.match(/BUSY-(\d+)/)?.[1])>=20`, nil))
	if w := count(); w != (work{Reads: marks}) {
		t.Fatalf("playing: %+v", w)
	}

	// A tooltip still shows under the pointer, and only that one.
	dvrSafetyPause(t, ctx)
	var at struct{ X, Y float64 }
	runBrowser(t, ctx, chromedp.Evaluate(`(()=>{const f=`+frame+`.getBoundingClientRect(),r=`+ticks+`[1500].getBoundingClientRect();return {X:f.left+r.left+r.width/2,Y:f.top+r.top+r.height/2}})()`, &at))
	move := func(x, y float64) chromedp.Action {
		return chromedp.ActionFunc(func(c context.Context) error { return input.DispatchMouseEvent(input.MouseMoved, x, y).Do(c) })
	}
	const shown = ticks + `.map(t=>t.lastElementChild).filter(e=>e.getClientRects().length&&getComputedStyle(e).visibility==='visible')`
	runBrowser(t, ctx, move(at.X, at.Y), chromedp.Poll(shown+`.length===1&&/^\d\d:\d\d - (You|Agent|Tool)$/.test(`+shown+`[0].textContent)`, nil),
		move(at.X, 5), chromedp.Poll(shown+`.length===0`, nil))

	// Another speed makes another player, whose ticks are tagged once too.
	runBrowser(t, ctx, chromedp.Evaluate(frame+`.contentDocument.querySelector('.ap-playback-button').click()`, nil), chromedp.Poll(`document.querySelector('#player-status').dataset.state==='playing'`, nil),
		chromedp.Evaluate(ticks+`.forEach(t=>{t.dataset.old=''})`, nil), chromedp.Evaluate(frame+`.contentDocument.querySelector('.reel-speed').click()`, nil),
		chromedp.Poll(fmt.Sprintf(`%s.contentDocument.querySelectorAll('.ap-marker-container[data-who]:not([data-old])').length===%d`, frame, marks), nil, chromedp.WithPollingTimeout(30*time.Second)))
	if w := count(); w != (work{Reads: 2 * marks}) {
		t.Fatalf("another speed: %+v", w)
	}
}
