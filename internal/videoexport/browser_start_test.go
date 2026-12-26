//go:build linux && video

package videoexport

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// startingWith is a renderer whose Chromium runs script first; "$CHROMIUM" in it
// is the real one.
func startingWith(t *testing.T, script string) *Renderer {
	t.Helper()
	r := integrationRenderer(t)
	path := filepath.Join(t.TempDir(), "chromium")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("#!/bin/sh\nCHROMIUM='%s'\n%s\n", r.config.Chromium, script)), 0700); err != nil {
		t.Fatal(err)
	}
	slow := *r
	slow.config.Chromium = path
	return &slow
}

// A Chromium slower than chromedp's own 20 s limit still serves the job.
func TestVideoSlowBrowserStart(t *testing.T) {
	r := startingWith(t, `sleep 21; exec "$CHROMIUM" "$@"`)
	if _, err := r.Preflight(context.Background(), PreflightRequest{Geometries: []Geometry{term80}, Width: 1280, Height: 720}); err != nil {
		t.Fatal(err)
	}
}

// The longer limit is not a longer wait for a Chromium that fails, or for a job
// canceled while Chromium starts.
func TestVideoBrowserStartEndsEarly(t *testing.T) {
	for name, script := range map[string]string{"exits": "exit 1", "canceled": "exec sleep 300"} {
		t.Run(name, func(t *testing.T) {
			r := startingWith(t, script)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if name == "canceled" {
				time.AfterFunc(time.Second, cancel)
			}
			started := time.Now()
			_, err := r.Preflight(ctx, PreflightRequest{Geometries: []Geometry{term80}, Width: 1280, Height: 720})
			if took := time.Since(started); err == nil || took > 15*time.Second {
				t.Fatalf("preflight took %v: %v", took, err)
			}
		})
	}
}
