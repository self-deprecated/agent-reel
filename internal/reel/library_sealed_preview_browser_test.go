//go:build linux && browser

package reel

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/self-deprecated/agent-reel/internal/activitystore"
	"github.com/self-deprecated/agent-reel/internal/seal"
	"github.com/self-deprecated/agent-reel/internal/visualstore"
)

// A sealed card is painted once: these tests count its preview requests while
// the page's clock moves past many refreshes.

// sealedPreviewClock lets a test move the page's Date.now forward.
const sealedPreviewClock = `if(window===top){const now=Date.now.bind(Date);window.clockSkew=0;Date.now=()=>now()+clockSkew}`

func addSealedPreview(t *testing.T, root, id, text string) *visualGUI {
	t.Helper()
	g := addVisualGUI(t, root, State{ID: id, Target: fakeTarget("sealed-" + id[:4]), Status: "stopped"})
	g.begin(1, 80, 24)
	g.view(0, visualGUIText(text))
	g.completeAt(1)
	g.acknowledge()
	return sealMarksGUI(t, g)
}

// sealedPreviewWitness is a library holding one paused recording, whose card
// must keep refreshing.
func sealedPreviewWitness(t *testing.T) *visualGUI {
	t.Helper()
	g := newVisualGUI(t, "paused")
	g.begin(1, 80, 24)
	g.view(0, visualGUIText("WITNESS"))
	g.commit(1)
	g.acknowledge()
	return g
}

func (g *visualGUI) stills(id string) int {
	return g.requests.count("/api/recordings/" + id + "/preview-durable")
}

// refreshes moves the clock past n refreshes of the paused card. Each waits for
// a whole batch, in which every other due card had its turn.
func (g *visualGUI) refreshes(ctx context.Context, n int) {
	g.t.Helper()
	idle := chromedp.Poll(`!document.querySelector('[data-preview-state="loading"],.current-preview-renderer')`, nil, chromedp.WithPollingTimeout(15*time.Second))
	runBrowser(g.t, ctx, idle)
	for range n {
		before := g.stills(g.id)
		runBrowser(g.t, ctx, chromedp.Evaluate(`clockSkew+=11000`, nil))
		sealedPreviewEventually(g.t, "the paused card did not refresh", func() bool { return g.stills(g.id) > before })
		runBrowser(g.t, ctx, idle)
	}
}

func sealedPreviewEventually(t *testing.T, failure string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(failure)
		}
	}
}

func sealedPreviewShows(id, text string) chromedp.Action {
	card := visualCard(id)
	return chromedp.Poll(card+`?.dataset.previewState==='ready' && `+card+`.querySelector('.preview-snapshot')?.textContent.includes('`+text+`')`, nil, chromedp.WithPollingTimeout(15*time.Second))
}

// sealedPreviewOpen shows a catalog of the paused card and one sealed card. want
// checks how often the sealed one was fetched.
func sealedPreviewOpen(t *testing.T) (g *visualGUI, ctx context.Context, id string, want func(n int, when string)) {
	t.Helper()
	g, id = sealedPreviewWitness(t), strings.Repeat("a", 32)
	addSealedPreview(t, g.root, id, "SEALED-STILL")
	base := g.serve(nil)
	ctx = libraryBrowser(t)
	runBrowser(t, ctx, previewSafetyScript(sealedPreviewClock), chromedp.Navigate(base), sealedPreviewShows(id, "SEALED-STILL"), sealedPreviewShows(g.id, "WITNESS"))
	return g, ctx, id, func(n int, when string) {
		t.Helper()
		if got := g.stills(id); got != n {
			t.Fatalf("%s: sealed card fetched %d times, want %d", when, got, n)
		}
	}
}

func TestBrowserSealedPreviewPaintsOnce(t *testing.T) {
	g, ctx, id, want := sealedPreviewOpen(t)
	card := visualCard(id)
	runBrowser(t, ctx, chromedp.Evaluate(`window.still=`+card+`.querySelector('.preview-snapshot');true`, nil))
	caption := visualCaption(t, ctx, id)
	g.refreshes(ctx, 3)
	want(1, "idle")

	// Hidden and shown again.
	hide := func(hidden bool) chromedp.Action {
		return chromedp.Evaluate(fmt.Sprintf(`Object.defineProperty(document,'hidden',{configurable:true,value:%t});document.dispatchEvent(new Event('visibilitychange'));true`, hidden), nil)
	}
	runBrowser(t, ctx, hide(true), hide(false))
	g.refreshes(ctx, 1)
	want(1, "after hiding the tab")

	// The page poll adds a card; the form reorders them; a removed one goes.
	other := strings.Repeat("b", 32)
	addSealedPreview(t, g.root, other, "ADDED-STILL")
	runBrowser(t, ctx, sealedPreviewShows(other, "ADDED-STILL"),
		chromedp.Evaluate(`(()=>{const s=document.querySelector('select[name=sort]');s.value='oldest';s.dispatchEvent(new Event('change',{bubbles:true}));return true})()`, nil),
		chromedp.Poll(`location.search==='?sort=oldest'`, nil))
	if e := os.Remove(filepath.Join(g.root, other+".areel")); e != nil {
		t.Fatal(e)
	}
	runBrowser(t, ctx, chromedp.Poll(`!document.querySelector('[data-recording-card="`+other+`"]')`, nil, chromedp.WithPollingTimeout(15*time.Second)))
	g.refreshes(ctx, 1)
	want(1, "after cards were added, reordered and removed")
	var same bool
	runBrowser(t, ctx, chromedp.Evaluate(card+`.querySelector('.preview-snapshot')===still`, &same))
	if !same || visualCaption(t, ctx, id) != caption {
		t.Fatal("sealed still or its observation time was replaced")
	}
}

// What a sealed still was painted for can change: colours, size, visibility.
func TestBrowserSealedPreviewRepaintsWhenItsLookChanges(t *testing.T) {
	g, ctx, id, want := sealedPreviewOpen(t)
	card := visualCard(id)
	// Another tab chose other colours: painted once more, in those.
	runBrowser(t, ctx, chromedp.Evaluate(`localStorage.setItem('agentReel.theme','nord,bg=#5b2a86');true`, nil))
	g.refreshes(ctx, 2)
	runBrowser(t, ctx, chromedp.Poll(card+`.querySelector('.preview-snapshot')?.style.getPropertyValue('--term-color-background').trim()==='#5b2a86'`, nil))
	g.refreshes(ctx, 2)
	want(2, "after a theme change")

	// The crop fits the card's height, so a resized card is painted again.
	runBrowser(t, ctx, chromedp.Evaluate(card+`.closest('.card-thumb').style.width='50%';true`, nil))
	g.refreshes(ctx, 2)
	want(3, "after a resize")

	// Out of view releases the still; back in view paints it again.
	runBrowser(t, ctx, chromedp.Evaluate(card+`.closest('.card').style.display='none';true`, nil), chromedp.Poll(`!`+card+`.querySelector('.preview-snapshot')`, nil),
		chromedp.Evaluate(card+`.closest('.card').style.display='';true`, nil), sealedPreviewShows(id, "SEALED-STILL"))
	g.refreshes(ctx, 2)
	want(4, "after scrolling out and back")
}

// Only a completed paint observed after the seal is final: a refused one, one
// cut off mid-body and a still observed before the catalog all try again.
func TestBrowserSealedPreviewRetriesUntilPainted(t *testing.T) {
	g := sealedPreviewWitness(t)
	id := strings.Repeat("a", 32)
	addSealedPreview(t, g.root, id, "SEALED-STILL")
	var tries atomic.Int32
	base := g.serve(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/recordings/"+id+"/preview-durable" {
			return false
		}
		n := tries.Add(1)
		if n > 3 {
			return false
		}
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		w.Header().Set("AgentReel-Preview-Source", visualPreviewSource)
		w.Header().Set("AgentReel-Preview-Last-Change", "segment=1;at=0.000")
		w.Header().Set("AgentReel-Preview-Observed-At", "2026-01-01T00:00:00Z")
		if n == 2 {
			w.Header().Set("Content-Length", "4096")
			_, _ = w.Write([]byte(currentPreviewFixture))
			w.(http.Flusher).Flush() // Chromium itself retries an empty reply.
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write([]byte(currentPreviewFixture))
		return true
	})
	ctx, card := libraryBrowser(t), visualCard(id)
	unavailable := chromedp.Poll(card+`?.dataset.previewState==='unavailable'`, nil, chromedp.WithPollingTimeout(15*time.Second))
	runBrowser(t, ctx, previewSafetyScript(sealedPreviewClock), chromedp.Navigate(base), unavailable, sealedPreviewShows(g.id, "WITNESS"))
	g.refreshes(ctx, 1)
	sealedPreviewEventually(t, "no retry after a refusal", func() bool { return tries.Load() == 2 })
	runBrowser(t, ctx, unavailable)
	g.refreshes(ctx, 1)
	runBrowser(t, ctx, sealedPreviewShows(id, "CURRENT-SCREEN"))
	g.refreshes(ctx, 1)
	runBrowser(t, ctx, sealedPreviewShows(id, "SEALED-STILL"))
	g.refreshes(ctx, 3)
	if n := tries.Load(); n != 4 {
		t.Fatalf("sealed card fetched %d times, want 4", n)
	}
}

// Cards open while their recordings are sealed end on the final still: a live
// one changes its preview URL, a paused one only gains the sealed mark.
func TestBrowserSealedPreviewLiveCardGetsFinalStill(t *testing.T) {
	g := sealedPreviewWitness(t)
	var open []*visualGUI
	for i, status := range []string{"recording", "paused"} {
		r := addVisualGUI(t, g.root, State{ID: strings.Repeat(string(rune('a'+i)), 32), Target: fakeTarget(status), Status: status})
		r.begin(1, 80, 24)
		r.view(0, visualGUIText("BEFORE-SEAL"))
		r.commit(1)
		r.acknowledge()
		open = append(open, r)
	}
	base, ctx := g.serve(nil), libraryBrowser(t)
	runBrowser(t, ctx, previewSafetyScript(sealedPreviewClock), chromedp.Navigate(base), sealedPreviewShows(open[0].id, "BEFORE-SEAL"), sealedPreviewShows(open[1].id, "BEFORE-SEAL"))
	for _, r := range open {
		r.view(2, visualGUIText("FINAL-STILL"))
		r.completeAt(3)
		r.acknowledge()
		r.state.Status = "stopped"
		sealMarksGUI(t, r)
	}
	for _, r := range open {
		runBrowser(t, ctx, chromedp.Poll(visualCard(r.id)+`?.hasAttribute('data-preview-sealed')`, nil, chromedp.WithPollingTimeout(15*time.Second)))
	}
	g.refreshes(ctx, 2)
	for _, r := range open {
		runBrowser(t, ctx, sealedPreviewShows(r.id, "FINAL-STILL"))
	}
	g.refreshes(ctx, 2)
	before := []int{g.stills(open[0].id), g.stills(open[1].id)}
	g.refreshes(ctx, 2)
	for i, r := range open {
		if got := g.stills(r.id); got != before[i] {
			t.Fatalf("sealed card %s kept refreshing: %d -> %d", r.id[:4], before[i], got)
		}
	}
}

// sealedPreviewFile seals a recording of id, showing text, in a library of its
// own and returns the file.
func sealedPreviewFile(t *testing.T, id, text, status string) string {
	t.Helper()
	g := newVisualGUIState(t, State{ID: id, Target: fakeTarget("sealed-" + id[:4]), Status: status})
	g.begin(1, 80, 24)
	g.view(0, visualGUIText(text))
	g.completeAt(1)
	g.acknowledge()
	g.state.Suppressed = true
	g.saveState()
	g.closeWriter()
	path := filepath.Join(g.root, id+".areel")
	opts := seal.Options{Limits: visualstore.DefaultLimits(), ActivityLimits: activitystore.DefaultLimits(), Sealer: "test"}
	if status == "interrupted" {
		opts.Kind = seal.KindInterrupted
		opts.Recovery = seal.RecoveryInput{SourceStatus: "recording", RecoveredAt: time.Now(), Recoverer: "test"}
	}
	if _, e := seal.Seal(context.Background(), seal.Source{RecordingDir: g.dir}, seal.Destination{Path: path}, opts); e != nil {
		t.Fatal(e)
	}
	return path
}

// A card on show that stops being sealed and stopped refreshes again, under
// the same preview URL: its sealed file is deleted beside the retained source,
// or replaced by an interrupted one, also while the card is being painted.
func TestBrowserSealedPreviewResumesWhenNoLongerFinal(t *testing.T) {
	for _, test := range []struct {
		name               string
		interrupted, paint bool
	}{{name: "deleted"}, {name: "interrupted", interrupted: true}, {name: "deleted during a paint", paint: true}} {
		t.Run(test.name, func(t *testing.T) {
			g := sealedPreviewWitness(t)
			id := strings.Repeat("a", 32)
			source := addVisualGUI(t, g.root, State{ID: id, Target: fakeTarget("sealed-" + id[:4]), Status: "stopped"})
			source.begin(1, 80, 24)
			source.view(0, visualGUIText("NEXT-STILL"))
			source.completeAt(1)
			source.acknowledge()
			path := filepath.Join(g.root, id+".areel")
			if e := os.Rename(sealedPreviewFile(t, id, "SEALED-STILL", "stopped"), path); e != nil {
				t.Fatal(e)
			}
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(release)
			if !test.paint {
				release()
			}
			base := g.serve(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/api/recordings/"+id+"/preview-durable" {
					select {
					case <-gate:
					case <-r.Context().Done():
						return true
					}
				}
				return false
			})
			ctx, card := libraryBrowser(t), visualCard(id)
			runBrowser(t, ctx, previewSafetyScript(sealedPreviewClock), chromedp.Navigate(base))
			if test.paint {
				runBrowser(t, ctx, chromedp.Poll(card+`?.dataset.previewState==='loading'`, nil, chromedp.WithPollingTimeout(15*time.Second)))
			} else {
				runBrowser(t, ctx, sealedPreviewShows(id, "SEALED-STILL"))
				g.refreshes(ctx, 1)
				before := g.stills(id)
				g.refreshes(ctx, 1)
				if got := g.stills(id); got != before {
					t.Fatalf("sealed card kept refreshing: %d -> %d", before, got)
				}
			}
			var e error
			if test.interrupted {
				e = os.Rename(sealedPreviewFile(t, id, "NEXT-STILL", "interrupted"), path)
			} else {
				e = os.Remove(path)
			}
			if e != nil {
				t.Fatal(e)
			}
			// Sorting reads the catalog again now, within the paint's deadline.
			g.h.catalog.Invalidate()
			runBrowser(t, ctx, chromedp.Evaluate(`(()=>{const s=document.querySelector('select[name=sort]');s.value='oldest';s.dispatchEvent(new Event('change',{bubbles:true}));return true})()`, nil),
				chromedp.Poll(card+`?.dataset.previewUrl.endsWith('/preview-durable') && !`+card+`.hasAttribute('data-preview-sealed')`, nil, chromedp.WithPollingTimeout(15*time.Second)))
			release()
			g.refreshes(ctx, 2)
			before := g.stills(id)
			g.refreshes(ctx, 2)
			if got := g.stills(id); got <= before {
				t.Fatalf("card is no longer final but stays frozen after %d fetches", got)
			}
			runBrowser(t, ctx, sealedPreviewShows(id, "NEXT-STILL"))
		})
	}
}
