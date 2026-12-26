package transcriptcast

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/self-deprecated/agent-reel/internal/transcript"
)

// gated is a source whose first Read looks at what has been written so far.
type gated struct {
	fixed
	first func()
	err   error
	stop  func() // called by the second Read
}

func (g *gated) Read() ([]transcript.Event, error) {
	if g.first != nil {
		g.first()
		g.first = nil
		if g.err != nil {
			return nil, g.err
		}
	} else if g.stop != nil {
		g.stop()
	}
	return g.fixed.Read()
}

// record draws src as a recorder would have it, with Render or Follow, and
// returns the cast and what of it was there before the source was read.
func record(t *testing.T, follow bool, src *gated, s Settings) (early, cast string, err error) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var b bytes.Buffer
	w, err := Open(&b, s, "t")
	if err != nil {
		t.Fatal(err)
	}
	src.first = func() { early = b.String() }
	if follow {
		src.stop = stop
		err = Follow(ctx, src, w, s, "t", time.Millisecond)
	} else {
		err = Render(ctx, src, w, s, "t", stop)
	}
	return early, b.String(), err
}

// A recorder needs output within seconds, however long its source takes to
// read. Only the header may differ from what --cast writes, and only in its time.
func TestRecordedCastOpensBeforeItsSourceIsRead(t *testing.T) {
	s, _ := Default("claude-code")
	var b bytes.Buffer
	src := gated{fixed: conversation(), first: func() {
		if b.Len() > 0 {
			t.Errorf("--cast wrote %q before the source was read", b.String())
		}
	}}
	if e := Render(context.Background(), &src, &b, s, "t", nil); e != nil {
		t.Fatal(e)
	}
	wantHeader, want, _ := strings.Cut(b.String(), "\n")
	if h, e := ReadCastHeader(strings.NewReader(wantHeader)); e != nil || h.Timestamp != t0.Unix() {
		t.Fatalf("--cast header %s: want the conversation's time (%v)", wantHeader, e)
	}
	for _, follow := range []bool{false, true} {
		early, cast, e := record(t, follow, &gated{fixed: conversation()}, s)
		if e != nil {
			t.Fatal(e)
		}
		if !strings.Contains(early, `"o"`) {
			t.Errorf("follow %v: no output before the source was read: %q", follow, early)
		}
		header, body, _ := strings.Cut(cast, "\n")
		if body != want {
			t.Errorf("follow %v: the footage is not what --cast writes", follow)
		}
		h, e := ReadCastHeader(strings.NewReader(header))
		w, _ := ReadCastHeader(strings.NewReader(wantHeader))
		w.Timestamp = h.Timestamp
		if e != nil || h != w {
			t.Errorf("follow %v: header %s, want %s but for the time (%v)", follow, header, wantHeader, e)
		}
	}
}

// A cast without an exit event is no complete recording.
func TestRecordedCastOfABadSourceDoesNotEnd(t *testing.T) {
	s, _ := Default("claude-code")
	bad := errors.New("line 7: not JSON")
	for _, follow := range []bool{false, true} {
		_, cast, e := record(t, follow, &gated{err: bad}, s)
		if !errors.Is(e, bad) || strings.Contains(cast, `"x"`) {
			t.Errorf("follow %v: error %v, cast %q", follow, e, cast)
		}
	}
	if _, cast, e := record(t, false, &gated{}, s); e == nil || strings.Contains(cast, `"x"`) {
		t.Errorf("empty source: error %v, cast %q", e, cast)
	}
	if _, cast, e := record(t, true, &gated{}, s); e != nil || !strings.Contains(cast, `"x"`) {
		t.Errorf("empty source of a live import: error %v, cast %q", e, cast)
	}
}
