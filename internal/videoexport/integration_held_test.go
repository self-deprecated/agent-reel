//go:build linux && video

package videoexport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// castScript builds an asciicast v3 from events at absolute milliseconds.
type castScript struct {
	b    strings.Builder
	last int
}

func newCastScript() *castScript {
	c := &castScript{}
	c.b.WriteString("{\"version\":3,\"term\":{\"cols\":80,\"rows\":24}}\n")
	return c
}

func (c *castScript) at(ms int, kind, data string) {
	line, _ := jsonJS([]any{float64(ms-c.last) / 1000, kind, data})
	c.last = ms
	c.b.WriteString(line + "\n")
}

// mixedCast is two seconds of what recordings hold: blinking text under a
// spinner, a pause, typing, cursor moves and hiding, a resize that changes the
// letterbox and back, dense scrolling and a change just before the last frame.
func mixedCast() string {
	c := newCastScript()
	c.at(0, "o", "\x1b[0m\x1b[2J\x1b[H\x1b[5mblinking\x1b[0m $ ")
	for i := range 4 {
		c.at(50+i*83, "o", "\x1b[5;1H"+string("|/-\\"[i])+"\x1b[1;12H")
	}
	for i, r := range "go test" {
		c.at(620+i*41, "o", string(r))
	}
	c.at(950, "o", "\x1b[?25l")
	c.at(1000, "o", "\x1b[?25h\x1b[3;7H")
	c.at(1100, "r", "100x24")
	c.at(1101, "o", "\x1b[44mwide\x1b[0m")
	c.at(1300, "r", "80x24")
	for i := range 20 {
		c.at(1500+i*11, "o", fmt.Sprintf("\x1b[%dm%s\x1b[0m\r\n", 31+i%6, strings.Repeat(string(rune('a'+i)), 78)))
	}
	c.at(1990, "o", "\x1b[41mend\x1b[0m")
	c.at(2000, "o", "")
	return c.b.String()
}

// decodedFrames is ffmpeg's framemd5 of path: one line per decoded frame with
// its timestamp, duration and pixel hash.
func decodedFrames(t *testing.T, ffmpeg, path string) string {
	t.Helper()
	out, err := exec.Command(ffmpeg, "-v", "error", "-threads", "2", "-i", path, "-map", "0:v:0", "-f", "framemd5", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// marks names what decides which frames are painted: every frame as before, the
// production marks, or none at all, as if every change had been missed.
var marks = []string{"every", "production", "none"}

// countPaints counts painted frames until the test ends, under the given marks.
func countPaints(t *testing.T, mark string) *int {
	t.Helper()
	n := new(int)
	paintHook = func(int) { *n++ }
	changedHook = func(changed []bool) {
		for k := range changed {
			switch mark {
			case "every":
				changed[k] = true
			case "none":
				changed[k] = k == 0
			}
		}
	}
	t.Cleanup(func() { paintHook, changedHook = nil, nil })
	return n
}

// Repeating unchanged frames must decode to exactly what painting every frame
// decodes to, with the same frame count, timestamps and progress, and so must a
// render whose marks miss every change.
func TestVideoFramesHeldEqualsPaintingEveryFrame(t *testing.T) {
	r := integrationRenderer(t)
	for _, c := range []struct {
		codec string
		rate  Rate
	}{{"h264", Rate{1, 1}}, {"h264", Rate{30, 1}}, {"h264", Rate{60, 1}}, {"prores", Rate{30000, 1001}}} {
		t.Run(c.codec+"-"+strings.ReplaceAll(c.rate.String(), "/", "_"), func(t *testing.T) {
			frames := int(2 * c.rate.Num / c.rate.Den)
			decoded, paints := map[string]string{}, map[string]int{}
			for _, mark := range marks {
				n := countPaints(t, mark)
				q := frameReq(t, c.codec, c.rate, frames, mixedCast())
				q.Chapters = []Chapter{{"All", 0, frames}}
				next := 1
				q.Progress = func(done, total int) {
					if done != next || total != frames {
						t.Errorf("progress %d of %d, want %d of %d", done, total, next, frames)
					}
					next++
				}
				if _, err := r.RenderFrames(context.Background(), q); err != nil {
					t.Fatal(err)
				}
				if next != frames+1 {
					t.Fatalf("progress stopped at %d of %d", next-1, frames)
				}
				decoded[mark], paints[mark] = decodedFrames(t, r.config.FFmpeg, q.Output), *n
				if decoded[mark] != decoded["every"] {
					t.Fatalf("marking %s: decoded frames differ from painting every frame:\n%s\n%s", mark, decoded[mark], decoded["every"])
				}
			}
			t.Logf("painted %v of %d frames", paints, frames)
			if paints["every"] != frames || paints["none"] != frames+1 || c.rate.Num/c.rate.Den >= 29 && paints["production"] > frames*3/4 {
				t.Fatalf("painted %v of %d frames", paints, frames)
			}
		})
	}
}

// An idle recording paints its first two frames (its screen at 0 is within the
// slack of both) and, as the check, its last, whatever its length.
func TestVideoFramesIdlePaintsThrice(t *testing.T) {
	r := integrationRenderer(t)
	n := countPaints(t, "production")
	rate := Rate{30, 1}
	q := frameReq(t, "h264", rate, 90, outputClockCast(rate, 90, func(int) shot { return shot{term80, 41} }))
	if _, err := r.RenderFrames(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	if *n != 3 {
		t.Fatalf("painted %d frames of an idle recording", *n)
	}
	for _, k := range []int{0, 45, 89} {
		if got := classify(decodeFrame(t, r.config.FFmpeg, q.Output, k, "1:1")); got != "red" {
			t.Fatalf("frame %d is %s", k, got)
		}
	}
}

// testImage writes a small PNG filled with c.
func testImage(t *testing.T, path string, c color.Color) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 32, 18))
	for i := range 32 * 18 {
		img.Set(i%32, i/32, c)
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A composition that repeats unchanged frames captures byte-identical pictures
// for every output frame: cards, fades, dissolves, chapters, layouts, key chips,
// a callout that moves while it settles at the right edge, screenshots and
// videos. So does one whose marks miss every change where frames may repeat.
func TestVideoComposeHeldEqualsPaintingEveryFrame(t *testing.T) {
	r := integrationRenderer(t)
	dir := t.TempDir()
	rate := Rate{30, 1}
	pres := Presentation{Theme: composeTheme(t, "dracula")}
	light := Presentation{Theme: composeTheme(t, "solarized-light")}
	still := testImage(t, filepath.Join(dir, "still.png"), color.RGBA{200, 40, 40, 255})
	var video []string
	for k := range 15 {
		video = append(video, testImage(t, filepath.Join(dir, fmt.Sprintf("v%d.png", k)), color.RGBA{uint8(k / 5 * 90), 90, 200, 255}))
	}
	left, right := &SlotRect{0, 0, 320, 360}, &SlotRect{320, 0, 320, 360}
	fade := func(k int) ComposeFade {
		return ComposeFade{FadeColor: "#000000", FadeAlpha: []string{"0.8", "0.4", ""}[min(k, 2)]}
	}
	chunks := func() []ComposeChunk {
		clip := ClipChunk(strings.NewReader(mixedCast()), 60, light, nil)
		clip.Dissolve = 6
		clip.Overlays = []ComposeOverlay{
			{Type: "chapter", Text: "Part 1", StartFrame: 0, EndFrame: 20},
			{Type: "callout", Text: "a callout at the right edge that needs several paints to settle", StartFrame: 8, EndFrame: 28, Px: &PixelPoint{560, 40}},
			{Type: "keys", Position: "bottom-right", StartFrame: 0, EndFrame: 60, Keys: []ComposeKey{{Frame: 12, Text: "g", Color: "#ff0000"}, {Frame: 41, Text: "Ctrl+C", Color: "#00ff00"}}},
		}
		quiet := ClipChunk(strings.NewReader(mixedCast()), 60, pres, nil)
		quiet.Dissolve, quiet.Overlays = 4, clip.Overlays[:1]
		return []ComposeChunk{
			{Frames: 12, Presentation: pres, Overlays: []ComposeOverlay{{Type: "title", Text: "Intro", StartFrame: 0, EndFrame: 9}}, Fade: fade},
			clip,
			quiet,
			{Frames: 60, Presentation: pres, Dissolve: 3, Fade: fade, Slots: []ComposeSlot{{Cast: strings.NewReader(mixedCast()), Presentation: pres, Rect: left}, {Cast: strings.NewReader(mixedCast()), Presentation: light, Rect: right}}},
			{Frames: 20, Presentation: pres, Slots: []ComposeSlot{{Cast: strings.NewReader(mixedCast()), Presentation: pres, Rect: left}, {Images: []string{still}, Presentation: light, Rect: right}}},
			{Frames: 15, Presentation: pres, Slots: []ComposeSlot{{Images: video, Presentation: pres, Rect: left}, {Images: []string{still}, Presentation: pres, Rect: right}}},
			{Frames: 5, Presentation: pres, Slots: []ComposeSlot{{Images: []string{still}, Presentation: pres}}},
		}
	}
	const frames = 12 + 60 + 60 + 60 + 20 + 15 + 5
	sums, decoded, paints := map[string]string{}, map[string]string{}, map[string]int{}
	for _, mark := range marks {
		n := countPaints(t, mark)
		if mark == "none" {
			// Keep the marks of dissolves and of layers that never rest; the card
			// is too short for its stretches to be checked.
			changedHook = func(changed []bool) {
				if slices.Contains(changed, false) && len(changed) == 60 {
					for k := range changed {
						changed[k] = k <= 6
					}
				}
			}
		}
		out := filepath.Join(dir, mark+".mp4")
		done := 0
		res, err := r.Compose(context.Background(), ComposeRequest{Output: out, Rate: rate, Width: 640, Height: 360, Codec: "h264", Chunks: chunks(), Draft: true, Progress: func(d, _ int) { done = d }})
		if err != nil {
			t.Fatal(err)
		}
		if res.Frames != frames || done != frames {
			t.Fatalf("%d frames, progress %d", res.Frames, done)
		}
		sums[mark], decoded[mark], paints[mark] = res.FramesSHA256, decodedFrames(t, r.config.FFmpeg, out), *n
		if sums[mark] != sums["every"] || decoded[mark] != decoded["every"] {
			t.Fatalf("marking %s: frames differ from painting every frame: %v", mark, sums)
		}
	}
	t.Logf("painted %v of %d frames", paints, frames)
	if paints["every"] != frames || paints["none"] <= paints["production"] || paints["production"] > 190 {
		t.Fatalf("painted %v of %d frames", paints, frames)
	}
}

// While frames are only repeated nothing asks the browser for anything, so a
// cancellation and a lost browser must still end the render.
func TestVideoFramesHeldStopsOnCancelAndLostBrowser(t *testing.T) {
	r := integrationRenderer(t)
	rate := Rate{30, 1}
	const frames = 6000
	cast := outputClockCast(rate, frames, func(int) shot { return shot{term80, 41} })
	t.Cleanup(func() { processHook, afterFrameHook = nil, nil })
	for _, how := range []string{"cancel", "cancel during a write", "kill"} {
		kill := how == "kill"
		groups := &processGroups{}
		processHook = groups.hook
		ctx, cancel := context.WithCancel(context.Background())
		last := 0
		afterFrameHook = func(k int) {
			last = k
			switch {
			case k == 20 && kill:
				if err := syscall.Kill(-groups.pids[0], syscall.SIGKILL); err != nil {
					t.Error(err)
				}
			case k == 20 && how == "cancel":
				cancel()
			case k == 20:
				time.AfterFunc(5*time.Millisecond, cancel)
			case k > 20 && kill:
				time.Sleep(time.Millisecond)
			}
		}
		q := frameReq(t, "h264", rate, frames, cast)
		_, err := r.RenderFrames(ctx, q)
		cancel()
		if err == nil || last == frames-1 || how == "cancel" && last != 20 || !kill && !errors.Is(err, context.Canceled) {
			t.Fatalf("%s: err %v after frame %d", how, err, last)
		}
		t.Logf("%s: %v after frame %d", how, err, last)
		if entries, _ := os.ReadDir(filepath.Dir(q.Output)); len(entries) != 0 {
			t.Fatalf("%s: retained %v", how, entries)
		}
		groups.assertReaped(t, 2)
	}
}
