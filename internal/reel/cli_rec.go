package reel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/self-deprecated/agent-reel/internal/seal"
)

// Recording arguments (REC): a full 32-hex ID, a unique prefix of at least 4
// hex characters, "@" (the recording bound to the current target, resolved by
// the caller's context as `areel status` does) or "latest" (the most recently
// started recording). Resolution only reads the library.

const (
	recCurrent       = "@"
	recLatest        = "latest"
	recPrefixMin     = 4
	recScanMax       = 1 << 16 // recording directories inspected by one resolution
	recCandidatesMax = 8
)

var recPrefix = regexp.MustCompile(`^[a-f0-9]{4,31}$`)

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// checkREC validates the syntax of a REC argument.
func checkREC(arg string) error {
	if arg == recCurrent || arg == recLatest || validID.MatchString(arg) || recPrefix.MatchString(arg) {
		return nil
	}
	return usageErr("REC must be a recording ID, a unique prefix of at least %d hex characters, @ or latest (got %q)", recPrefixMin, arg)
}

// resolveREC resolves REC to a full recording ID in library root. current is
// called for "@" only.
func resolveREC(root, arg string, current func() (string, error), templates ...string) (string, error) {
	if e := checkREC(arg); e != nil {
		return "", e
	}
	switch {
	case validID.MatchString(arg):
		return arg, nil
	case arg == recCurrent:
		if current == nil {
			return "", fmt.Errorf("@ is not available here; pass a recording ID")
		}
		return current()
	}
	ids, e := recordingIDs(root, templates...)
	if e != nil {
		return "", e
	}
	if arg == recLatest {
		return latestRecording(root, ids, templates...)
	}
	var matches []string
	for _, id := range ids {
		if strings.HasPrefix(id, arg) {
			matches = append(matches, id)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("no recording matches %q in %s (see areel ls)", arg, root)
	case 1:
		return matches[0], nil
	}
	shown := matches
	if len(shown) > recCandidatesMax {
		shown = shown[:recCandidatesMax]
	}
	more := ""
	if len(matches) > len(shown) {
		more = fmt.Sprintf(" and %d more", len(matches)-len(shown))
	}
	return "", usageErr("recording prefix %q is ambiguous: %s%s; use more characters", arg, strings.Join(shown, ", "), more)
}

// recordingIDs lists the recording directory names of a library, sorted.
func firstSealName(templates []string) string {
	if len(templates) > 0 && templates[0] != "" {
		return templates[0]
	}
	return "{id}"
}

func recordingIDs(root string, templates ...string) ([]string, error) {
	g := newLibraryGuard(withSealName(context.Background(), firstSealName(templates)))
	names, _, _, e := libraryNames(root, g, recScanMax)
	if e != nil {
		if os.IsNotExist(e) {
			return nil, nil
		}
		return nil, e
	}
	var ids []string
	for id := range names {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

// recordingStarted is when a recording started: its first segment, else its
// first lifecycle event. Zero when unknown.
func recordingStarted(v State) time.Time {
	var t time.Time
	for _, s := range v.Segments {
		if !s.Started.IsZero() && (t.IsZero() || s.Started.Before(t)) {
			t = s.Started
		}
	}
	if t.IsZero() {
		for _, ev := range v.Events {
			if !ev.At.IsZero() && (t.IsZero() || ev.At.Before(t)) {
				t = ev.At
			}
		}
	}
	return t
}

// latestRecording is the recording with the latest start (the first of ids
// among equals), skipping those that cannot be read.
func latestRecording(root string, ids []string, templates ...string) (string, error) {
	store := &Store{Root: root, SealName: firstSealName(templates)}
	return store.newest(store.rank(ids))
}

// rankedRecording is a recording and its start. Only one read by Store.read
// may be selected.
type rankedRecording struct {
	id   string
	at   time.Time
	read bool
}

func (s *Store) readRanked(id string) (rankedRecording, bool) {
	v, e := s.read(id)
	return rankedRecording{id, recordingStarted(v), true}, e == nil
}

// rank reads the start of every recording in ids, in order: of a sealed file by
// a cheap read of its embedded state, of any other by Store.read.
func (s *Store) rank(ids []string) []rankedRecording {
	g := newLibraryGuard(withSealName(context.Background(), s.SealName))
	// One listing serves every lookup by a custom seal name.
	g.rootEntries, _ = boundedLibraryEntries(s.Root, g, recScanMax)
	rows := make([]rankedRecording, 0, len(ids))
	for _, id := range ids {
		at, ok := peekStarted(s.Root, id, g)
		row := rankedRecording{id: id, at: at}
		if !ok {
			row, ok = s.readRanked(id)
		}
		if ok {
			rows = append(rows, row)
		}
	}
	return rows
}

// newest is the first of the latest rows that Store.read confirms. A row it
// refuses is dropped; one it reads differently is ranked again.
func (s *Store) newest(rows []rankedRecording) (string, error) {
	for len(rows) > 0 {
		best := 0
		for i, row := range rows {
			if row.at.After(rows[best].at) {
				best = i
			}
		}
		if rows[best].read {
			return rows[best].id, nil
		}
		if row, ok := s.readRanked(rows[best].id); ok {
			rows[best] = row
		} else {
			rows = slices.Delete(rows, best, best+1)
		}
	}
	return "", fmt.Errorf("no recordings in %s", s.Root)
}

// peekStarted is a sealed recording's start by seal.PeekState; ok is false when
// the recording needs store.read.
func peekStarted(root, id string, g *libraryGuard) (at time.Time, ok bool) {
	loc, e := libraryLocate(root, id, g)
	if e != nil || loc.Kind != "sealed" {
		return at, false
	}
	raw, e := seal.PeekState(loc.Path)
	if e != nil {
		return at, false
	}
	// Plain decoding is enough to rank: Store.read, which selects, decodes the
	// same bytes strictly into the same type. It also bounds their tokens, which
	// outnumber the commas outside strings, so leave it any state past that.
	if bytes.Count(raw, []byte{','}) >= activityListTokensMax {
		return at, false
	}
	var v State
	if json.Unmarshal(raw, &v) != nil || v.ID != id {
		return at, false
	}
	return recordingStarted(v), true
}

// currentRecording resolves "@" read-only: the backend target of the caller's
// context (or the configured target) and its target index entry.
func currentRecording(root string, s *settings) func() (string, error) {
	return func() (string, error) {
		selection := contextSelection(s, "")
		if selection.Configured == "" {
			if config, e := readLibraryConfig(root); e == nil {
				selection.Configured = config.Backend
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		t, e := Resolve(ctx, selection, captureBackends())
		if e != nil {
			return "", fmt.Errorf("@: %w", e)
		}
		var id string
		if e = readJSON((&Store{Root: root}).targetPath(t), &id); e != nil {
			if os.IsNotExist(e) {
				return "", fmt.Errorf("@: no recording for target %s", t.Name)
			}
			return "", fmt.Errorf("@: %w", e)
		}
		if !validID.MatchString(id) {
			return "", fmt.Errorf("@: invalid target index for %s", t.Name)
		}
		return id, nil
	}
}

// contextSelection builds the backend selection of lifecycle commands: an
// explicit TARGET, else the caller's context, else the configured target.
func contextSelection(s *settings, target string) Selection {
	env := callerEnvironment()
	if target == "" && env["ZELLIJ_SESSION_NAME"] == "" && env["TMUX"] == "" {
		target = s.Target
	}
	// A --backend flag is an explicit assertion (it conflicts with a recording
	// binding of another backend); AREEL_BACKEND and the config file only
	// configure the default, which outranks the library config.
	explicit, configured := "", s.Backend
	if s.source("backend") == sourceFlag {
		explicit, configured = s.Backend, ""
	}
	return Selection{ExplicitBackend: explicit, Configured: configured, Target: target, Environment: env}
}
