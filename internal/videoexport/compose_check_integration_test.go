//go:build linux && video

package videoexport

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sizedCast is a blank cast of cols x rows held for a second, resized halfway
// when resize is set.
func sizedCast(size, resize string) string {
	cols, rows, _ := strings.Cut(size, "x")
	s := `{"version":3,"term":{"cols":` + cols + `,"rows":` + rows + "}}\n[0,\"o\",\"$ \"]\n"
	if resize != "" {
		return s + `[0.5,"r","` + resize + "\"]\n[0.5,\"o\",\"\"]\n"
	}
	return s + "[1,\"o\",\"\"]\n"
}

// A chunk the renderer refuses is refused before any chunk is painted, wherever
// it stands, with the same reason as when it is reached.
func TestVideoComposeRefusesBeforeTheFirstFrame(t *testing.T) {
	r := integrationRenderer(t)
	dir := t.TempDir()
	pres := Presentation{Theme: composeTheme(t, "dracula")}
	broken := filepath.Join(dir, "broken.png")
	if err := os.WriteFile(broken, []byte("not an image"), 0600); err != nil {
		t.Fatal(err)
	}
	clip := func(cast string, view *ViewCells, overlays ...ComposeOverlay) ComposeChunk {
		c := ClipChunk(strings.NewReader(cast), 10, pres, view)
		c.Overlays = overlays
		return c
	}
	layout := func(slots ...ComposeSlot) ComposeChunk {
		for i := range slots {
			slots[i].Presentation, slots[i].Rect = pres, &SlotRect{X: 320 * i, W: 320, H: 360}
		}
		return ComposeChunk{Frames: 10, Presentation: pres, Slots: slots}
	}
	cast := func(size, resize string) ComposeSlot {
		return ComposeSlot{Cast: strings.NewReader(sizedCast(size, resize))}
	}
	view := func(s ComposeSlot, v ViewCells) ComposeSlot { s.View = &v; return s }
	t.Cleanup(func() { afterFrameHook = nil })
	for name, c := range map[string]struct {
		last         ComposeChunk
		want         string
		measurements int // of a *PreflightError
	}{
		"illegible":          {clip(sizedCast("200x60", ""), nil), "chunk 3: 200x60 terminal font", 1},
		"illegible resize":   {clip(sizedCast("80x24", "200x60"), nil), "chunk 3: 200x60 terminal font", 2},
		"small view":         {clip(sizedCast("200x60", ""), &ViewCells{Cols: 190, Rows: 50}), "chunk 3: cells view text", 1},
		"large view":         {clip(sizedCast("80x24", ""), &ViewCells{Cols: 2, Rows: 1}), "exceeds 96 px", 0},
		"view outside":       {clip(sizedCast("80x24", ""), &ViewCells{X: 70, Cols: 20, Rows: 5}), "chunk 3: view cells 70,0 20x5 exceed the 80x24 terminal", 0},
		"view of two sizes":  {clip(sizedCast("80x24", "100x30"), &ViewCells{Cols: 40, Rows: 10}), "chunk 3: a cells view needs one terminal size in the segment; it has 2", 0},
		"callout outside":    {clip(sizedCast("80x24", ""), nil, ComposeOverlay{Type: "callout", Text: "x", EndFrame: 5, Cell: &PixelPoint{80, 1}}), "chunk 3: callout cell 80,1 is outside the 80x24 terminal", 0},
		"slots":              {layout(cast("120x30", ""), cast("80x24", "200x60")), "chunk 3 slot 2 (320x360 px): 200x60 terminal font", 3},
		"small slot view":    {layout(cast("40x12", ""), view(cast("200x60", ""), ViewCells{Cols: 150, Rows: 40})), "chunk 3 slot 2: cells view text", 1},
		"large slot view":    {layout(cast("40x12", ""), view(cast("80x24", ""), ViewCells{Cols: 2, Rows: 1})), "chunk 3 slot 2: cells view text", 0},
		"unreadable picture": {layout(cast("40x12", ""), ComposeSlot{Images: []string{broken}}), "chunk 3 slot 2: the image could not be loaded", 0},
	} {
		t.Run(name, func(t *testing.T) {
			painted := 0
			afterFrameHook = func(int) { painted++ }
			req := ComposeRequest{Output: filepath.Join(t.TempDir(), "out.mp4"), Rate: Rate{10, 1}, Width: 640, Height: 360, Codec: "h264",
				Chunks: []ComposeChunk{clip(sizedCast("80x24", ""), nil), {Frames: 5, Presentation: pres}, c.last}}
			_, err := r.Compose(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			var refused *PreflightError
			if errors.As(err, &refused) != (c.measurements > 0) || refused != nil && len(refused.Measurements) != c.measurements {
				t.Fatalf("measurements %+v, want %d", refused, c.measurements)
			}
			t.Logf("painted %d: %v %+v", painted, err, refused)
			if painted != 0 {
				t.Errorf("painted %d frames before the refusal", painted)
			}
			if entries, _ := os.ReadDir(filepath.Dir(req.Output)); len(entries) != 0 {
				t.Errorf("retained %v", entries)
			}
		})
	}
}

// A cancellation while the chunks are checked says so and leaves nothing.
func TestVideoComposeCancelDuringCheck(t *testing.T) {
	r := integrationRenderer(t)
	pres := Presentation{Theme: composeTheme(t, "dracula")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	groups := &processGroups{}
	processHook = func(pid int) {
		groups.hook(pid)
		if len(groups.pids) == 2 { // the encoder: the checks come next
			time.AfterFunc(300*time.Millisecond, cancel)
		}
	}
	painted := 0
	afterFrameHook = func(int) { painted++ }
	t.Cleanup(func() { processHook, afterFrameHook = nil, nil })
	req := ComposeRequest{Output: filepath.Join(t.TempDir(), "out.mp4"), Rate: Rate{10, 1}, Width: 640, Height: 360, Codec: "h264"}
	for i := range 40 {
		// Every chunk has a size of its own to measure.
		req.Chunks = append(req.Chunks, ClipChunk(strings.NewReader(sizedCast(itoa64(int64(40+i))+"x12", "")), 1, pres, nil))
	}
	if _, err := r.Compose(ctx, req); !errors.Is(err, context.Canceled) || painted != 0 {
		t.Fatalf("canceled check: %v after %d frames", err, painted)
	}
	if entries, _ := os.ReadDir(filepath.Dir(req.Output)); len(entries) != 0 {
		t.Fatalf("retained %v", entries)
	}
	groups.assertReaped(t, 2)
}

// Cuts of the same terminal size, theme and padding are measured once, and every
// chunk still reports its measurement.
func TestVideoComposeMeasuresEachSizeOnce(t *testing.T) {
	r := integrationRenderer(t)
	dracula, light := Presentation{Theme: composeTheme(t, "dracula")}, Presentation{Theme: composeTheme(t, "solarized-light"), Padding: 20}
	req := ComposeRequest{Output: filepath.Join(t.TempDir(), "out.mp4"), Rate: Rate{10, 1}, Width: 640, Height: 360, Codec: "h264"}
	for i := range 8 {
		req.Chunks = append(req.Chunks, ClipChunk(strings.NewReader(sizedCast([]string{"60x20", "40x12"}[i/4], "")), 1, dracula, nil))
	}
	req.Chunks = append(req.Chunks, ClipChunk(strings.NewReader(sizedCast("60x20", "")), 1, light, nil))
	j, ctx, cancel, dir, release, err := r.composeStart(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := j.open(ctx, cancel, dir, nil); err != nil {
		t.Fatal(err)
	}
	defer j.page.close()
	j.sink = func(int, []byte) error { return nil }
	if err := j.render(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(j.measured) != 3 {
		t.Fatalf("measured %d sizes, want 3", len(j.measured))
	}
	for i, c := range j.result.Chunks {
		want := []int{60, 40, 60}[i/4]
		if g := c.Slots[0].Geometries; len(g) != 1 || g[0].Cols != want || g[0].FontPx != c.Clip.FontPx || c.Slots[0].SourceSHA256 == "" {
			t.Errorf("chunk %d: %+v", i+1, c)
		}
	}
	if a, b := j.result.Chunks[0].Clip.FontPx, j.result.Chunks[8].Clip.FontPx; a <= b {
		t.Errorf("padding did not change the measured font: %v and %v", a, b)
	}
}
