package reel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ensureShims puts fake capture tools on PATH. Each run appends its name to
// the returned log, so a test counts the processes a command started.
func ensureShims(t *testing.T, root string) (dir string, runs func() string) {
	t.Helper()
	dir = filepath.Join(root, "bin")
	if e := os.Mkdir(dir, 0700); e != nil {
		t.Fatal(e)
	}
	log := filepath.Join(root, "runs")
	for name, answer := range map[string]string{"zellij": "zellij 0.45.1", "asciinema": "asciinema 3.2.1", "jj": root} {
		script := "#!/bin/sh\necho " + name + " >> '" + log + "'\necho '" + answer + "'\n"
		if e := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); e != nil {
			t.Fatal(e)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("ZELLIJ_SOCKET_DIR", root)
	for _, name := range []string{"ZELLIJ_SESSION_NAME", "TMUX", "TMUX_PANE", "AREEL_RECORDING", "AREEL_BACKEND", "AREEL_SEAL_NAME"} {
		t.Setenv(name, "")
	}
	t.Setenv("AREEL_CONFIG", filepath.Join(root, "no-config.json"))
	return dir, func() string {
		b, e := os.ReadFile(log)
		if e != nil && !os.IsNotExist(e) {
			t.Fatal(e)
		}
		_ = os.Remove(log)
		return strings.Join(strings.Fields(string(b)), " ")
	}
}

// ensure starts no tool while the current recording stays as it is, and needs
// none of them. Every state that may still start capture keeps the check and
// its error.
func TestEnsureChecksToolsOnlyBeforeCapture(t *testing.T) {
	for _, tc := range []struct {
		status string // "" is a target without a recording
		gated  bool
	}{{"", true}, {"starting", true}, {"recording", false}, {"paused", false}, {"failed", false}, {"interrupted", false}, {"stopped", false}} {
		t.Run("status="+tc.status, func(t *testing.T) {
			store := testStore(t)
			dir, runs := ensureShims(t, store.Root)
			target := namedTarget(t, store.Root, "work")
			if tc.status != "" {
				v, e := store.create(target)
				if e != nil {
					t.Fatal(e)
				}
				v.Status, v.Suppressed = tc.status, tc.status != "starting" && tc.status != "recording"
				if e = store.save(v); e != nil {
					t.Fatal(e)
				}
			}
			ensure := func() (string, error) {
				out, _, e := cliRun(t, "ensure", "work", "--backend", "zellij", "--library", store.Root)
				return out, e
			}
			if !tc.gated {
				// No holder answers: `recording` is reported as interrupted.
				out, e := ensure()
				if got := runs(); e != nil || got != "" || !strings.Contains(out, `"status"`) {
					t.Fatalf("ran %q: %s %v", got, out, e)
				}
				if e = os.RemoveAll(dir); e != nil {
					t.Fatal(e)
				}
				if again, e := ensure(); e != nil || !strings.Contains(again, `"status"`) {
					t.Fatalf("without tools: %s %v", again, e)
				}
				return
			}
			if e := os.WriteFile(filepath.Join(dir, "asciinema"), []byte("#!/bin/sh\necho asciinema 2.0.0\n"), 0700); e != nil {
				t.Fatal(e)
			}
			if out, e := ensure(); e == nil || out != "" || !strings.Contains(e.Error(), `unverified tool version "asciinema 2.0.0"`) {
				t.Fatalf("old asciinema: %s %v", out, e)
			}
			if e := os.RemoveAll(dir); e != nil {
				t.Fatal(e)
			}
			if out, e := ensure(); e == nil || out != "" || !strings.Contains(e.Error(), "zellij required (Zellij; validated") {
				t.Fatalf("missing tools: %s %v", out, e)
			}
			if tc.status == "" && countDir(t, filepath.Join(store.Root, "recordings")) != 0 {
				t.Fatal("refused ensure created a recording")
			}
		})
	}
}

// What the caller saw before taking the library lock can be stale: Control
// decides under the lock whether capture may start.
func TestControlGateUnderLock(t *testing.T) {
	refused := errors.New("tools refused")
	for _, tc := range []struct {
		status, command string
		gated           bool
	}{{"", "ensure", true}, {"", "start", true}, {"starting", "ensure", true}, {"stopped", "start", true}, {"paused", "resume", true}, {"paused", "ensure", false}, {"stopped", "ensure", false}} {
		t.Run(tc.status+"/"+tc.command, func(t *testing.T) {
			store := testStore(t)
			if tc.status != "" {
				lostHolderRecording(t, store, "gate", tc.status)
			}
			before := countDir(t, filepath.Join(store.Root, "recordings"))
			calls := 0
			store.Gate = func() error { calls++; return refused }
			store.Launch = func(string, string) error { t.Error("launched past the gate"); return refused }
			_, e := store.Control(context.Background(), fakeTarget("gate"), tc.command, "", "")
			if tc.gated != errors.Is(e, refused) || tc.gated != (calls == 1) {
				t.Fatalf("gate calls %d: %v", calls, e)
			}
			if after := countDir(t, filepath.Join(store.Root, "recordings")); after != before {
				t.Fatalf("recordings %d -> %d", before, after)
			}
		})
	}
}
