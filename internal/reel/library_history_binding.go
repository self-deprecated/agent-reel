package reel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/self-deprecated/agent-reel/internal/activitystore"
	"github.com/self-deprecated/agent-reel/internal/visualstore"
)

// libraryHistoryBinding ties a token to its recording and segment plus the
// frozen visual selection it was built from. It also carries the indexed
// activity selection pinned with it, so the marks/activity join under the
// token never follows later activity, and state.json as read right before the
// visual Snapshot, so an export under the token never follows later lifecycle
// events or wall clocks.
type libraryHistoryBinding struct {
	recording string
	segment   int
	visual    *visualstore.Selection
	activity  *libraryActivityPin
	state     *State
	// seal is the digest of the sealed file the cutoff was built from, nil when
	// it was built from a recording's directory.
	seal []byte
}
type libraryHistory struct {
	root     string
	mu       sync.Mutex
	store    *HistoryStore
	bindings map[string]libraryHistoryBinding
	// shared maps a recording segment to the token pinShared last bound for it,
	// so page loads of an unchanged recording reuse one cutoff.
	shared map[historySharedKey]string
	// visual configures visual/1 cutoffs; tests may lower its budgets or set its
	// probes before pinning. Production uses the defaults.
	visual visualHistoryConfig
	// onBuild, a test probe, runs once per cutoff build.
	onBuild func()
}

func newLibraryHistory(root string) *libraryHistory {
	return &libraryHistory{root: root, store: NewHistoryStore(""), bindings: make(map[string]libraryHistoryBinding), shared: make(map[historySharedKey]string), visual: visualHistoryConfig{budgets: defaultVisualHistoryBudgets()}}
}

type historySharedKey struct {
	recording string
	segment   int
}

// pin binds a frozen visualstore.Selection of the recording. The build reads
// the recording through libraryVisualReader, which refuses any recording that
// is not visual/1.
func (h *libraryHistory) pin(ctx context.Context, root, id string, number int) (HistorySelection, error) {
	return h.pinVisual(ctx, root, id, number)
}

// pinShared is pin for page loads: when the token last pinned for this
// recording segment is still held and the recording's visual selection,
// persisted state and activity selection are unchanged, it returns that token
// (renewing its lease) instead of building another cutoff. The check runs
// under the store's build gate. A sealed recording therefore keeps one cutoff
// per segment however often its pages load; a recording that moved on gets a
// fresh cutoff, and the older one stays valid until evicted or expired.
func (h *libraryHistory) pinShared(ctx context.Context, root, id string, number int) (HistorySelection, error) {
	key := historySharedKey{id, number}
	reuse := func(ctx context.Context) (string, bool) {
		h.mu.Lock()
		token, ok := h.shared[key]
		b, bound := h.bindings[token]
		h.mu.Unlock()
		if !ok || !bound || b.visual == nil || b.state == nil || b.activity == nil || b.activity.err != nil {
			return "", false
		}
		return token, h.unchanged(ctx, root, id, b)
	}
	selection, _, e := h.pinWith(ctx, root, id, number, reuse, "", true)
	return selection, e
}

// unchanged reports whether a fresh observation of the recording equals the
// binding's frozen visual selection, pin-time state and activity selection, and
// still comes from the same sealed file, or from none.
func (h *libraryHistory) unchanged(ctx context.Context, root, id string, b libraryHistoryBinding) bool {
	now, e := observeHistory(ctx, root, id, b.segment)
	return e == nil && bytes.Equal(now.seal, b.seal) && reflect.DeepEqual(*now.visual, *b.visual) && reflect.DeepEqual(*now.state, *b.state) &&
		now.activity.absent == b.activity.absent && reflect.DeepEqual(now.activity.selection.selection, b.activity.selection.selection)
}

// observeHistory reads what a cutoff pinned now would be bound to, without
// building one.
func observeHistory(ctx context.Context, root, id string, segment int) (libraryHistoryBinding, error) {
	g := newLibraryGuard(ctx)
	reader, state, e := libraryVisualReader(ctx, root, id, g)
	if e != nil {
		return libraryHistoryBinding{}, e
	}
	sel, e := reader.Snapshot(ctx)
	digest, de := reader.SealDigest(ctx)
	if e = errors.Join(e, de, reader.Close()); e != nil {
		return libraryHistoryBinding{}, e
	}
	activity := pinActivityIndexed(ctx, root, id, sel)
	// Each of these opened the recording by its path: it must be the same one.
	return libraryHistoryBinding{recording: id, segment: segment, visual: &sel, activity: activity, state: &state, seal: digest}, errors.Join(activity.err, g.check())
}

// A sealed recording never changes, so its cutoff's token is derived from what
// the cutoff serves instead of drawn at random. The first half (source) names
// the recording, segment, sealed file by its digest, visual selection with its
// chain, state and activity selection; the second half the planned index, so a
// library that cuts windows differently never answers for an index an open page
// already holds. A token that outlived its cutoff can therefore prove what it
// stood for (restore).
const sealedHistoryTokenVersion = "sealed-history/1"

func (b libraryHistoryBinding) source() (string, bool) {
	if b.seal == nil || b.visual == nil || b.state == nil || b.activity == nil || b.activity.err != nil {
		return "", false
	}
	raw, e := json.Marshal(struct {
		Version, Recording string
		Segment            int
		Seal               []byte
		Visual             *visualstore.Selection
		State              *State
		ActivityAbsent     bool
		Activity           activitystore.Selection
	}{sealedHistoryTokenVersion, b.recording, b.segment, b.seal, b.visual, b.state, b.activity.absent, b.activity.selection.selection})
	if e != nil {
		return "", false
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8]), true
}

// sealedHistoryToken is the token of a cutoff built from a sealed file, or ""
// (a random token) when it was not, or what it serves cannot be named.
func sealedHistoryToken(b libraryHistoryBinding, cutoff *visualHistoryCutoff) string {
	source, ok := b.source()
	if !ok {
		return ""
	}
	index, e := cutoff.index("/history/" + zeroToken + "/1/" + zeroToken + "/")
	if e != nil {
		return ""
	}
	sum := sha256.Sum256(append([]byte(source), index...))
	return source + hex.EncodeToString(sum[:8])
}

// restore pins a dead token again (the library restarted, the lease expired or
// newer cutoffs evicted it), only when the token proves that it stood for
// exactly what the sealed recording holds now. Everything else, always
// including a recording that is not sealed, is refused: reopening it is the
// user's choice, because it may have moved on. A refusal evicts nothing. Only a
// token whose first half is right can cost a build, and none does while the
// recording's cutoff is held under another token, which shows that its windows
// are now cut differently. Requests for one token share one build.
func (h *libraryHistory) restore(ctx context.Context, id string, segment int, token string) (libraryHistoryBinding, error) {
	refused := libraryHistoryBinding{}
	// Cheap refusals first. Whether the cutoff is sealed is decided below, by
	// the file that observeHistory and the build open.
	if !validID.MatchString(token) {
		return refused, ErrHistoryUnavailable
	}
	if location, e := libraryLocate(h.root, id, newLibraryGuard(ctx)); e != nil || location.Kind != "sealed" {
		return refused, ErrHistoryUnavailable
	}
	now, e := observeHistory(ctx, h.root, id, segment)
	if e != nil {
		return refused, ErrHistoryUnavailable
	}
	source, ok := now.source()
	if !ok || !strings.HasPrefix(token, source) {
		return refused, ErrHistoryUnavailable
	}
	h.mu.Lock()
	shared := h.shared[historySharedKey{id, segment}]
	h.mu.Unlock()
	if shared != token && strings.HasPrefix(shared, source) && h.store.holds(shared) {
		return refused, ErrHistoryUnavailable
	}
	held := func(context.Context) (string, bool) { return token, true }
	_, b, e := h.pinWith(ctx, h.root, id, segment, held, token, true)
	return b, e
}

func (h *libraryHistory) pinVisual(ctx context.Context, root, id string, number int) (HistorySelection, error) {
	selection, _, e := h.pinWith(ctx, root, id, number, nil, "", false)
	return selection, e
}

// pinWith builds and binds a cutoff unless reuse names a held one, and returns
// it with its binding. want, when set, is the only token it may have. share
// makes it the cutoff that page loads of the segment reuse.
func (h *libraryHistory) pinWith(ctx context.Context, root, id string, number int, reuse func(context.Context) (string, bool), want string, share bool) (HistorySelection, libraryHistoryBinding, error) {
	config := h.visual
	var built *libraryHistoryBinding
	var token string
	var bound libraryHistoryBinding
	selection, e := h.store.pinNamed(ctx, reuse, func(ctx context.Context) (historyCutoff, error) {
		if h.onBuild != nil {
			h.onBuild()
		}
		cutoff, e := buildVisualHistory(ctx, h.store.tempParent, root, id, number, config)
		if e != nil {
			return nil, e
		}
		sel, state := cutoff.Selection(), cutoff.State()
		// Sealed or not is asked of the file the cutoff reads, never of the path.
		digest, e := cutoff.reader.SealDigest(ctx)
		if e != nil {
			return nil, errors.Join(e, cutoff.Close())
		}
		// The activity selection is frozen now, under the same build admission
		// and right after the visual one, never lazily at a first read.
		activity := pinActivityIndexed(ctx, root, id, sel)
		// Marks on the timeline come from that same activity selection; they
		// are optional, so a failure leaves the index without them.
		_ = cutoff.addActivityMarks(ctx, root, id, activity)
		built = &libraryHistoryBinding{recording: id, segment: number, visual: &sel, activity: activity, state: &state, seal: digest}
		token = sealedHistoryToken(*built, cutoff)
		if want != "" && token != want {
			return nil, errors.Join(ErrHistoryUnavailable, cutoff.Close())
		}
		return cutoff, nil
	}, func() string { return token }, func(selection HistorySelection) (e error) {
		bound, e = h.bind(selection.Token, built, historySharedKey{id, number}, share)
		return e
	})
	if e != nil {
		return HistorySelection{}, libraryHistoryBinding{}, e
	}
	return selection, bound, nil
}

// bind records what a held cutoff is bound to, or finds it when built is nil (a
// reused cutoff). It runs under the store's build gate, where nothing evicts; a
// cutoff that is gone all the same (the store closed) is not bound.
func (h *libraryHistory) bind(token string, built *libraryHistoryBinding, key historySharedKey, share bool) (libraryHistoryBinding, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	for token := range h.bindings {
		if _, ok := h.store.cutoffs[token]; !ok {
			delete(h.bindings, token)
		}
	}
	for key, token := range h.shared {
		if _, ok := h.store.cutoffs[token]; !ok {
			delete(h.shared, key)
		}
	}
	if _, ok := h.store.cutoffs[token]; !ok {
		return libraryHistoryBinding{}, ErrHistoryUnavailable
	}
	if built != nil {
		h.bindings[token] = *built
	}
	b, ok := h.bindings[token]
	if !ok {
		return libraryHistoryBinding{}, ErrHistoryUnavailable
	}
	if share {
		h.shared[key] = token
	}
	return b, nil
}

// forget drops a binding whose cutoff is gone. One that another request has
// restored meanwhile stays.
func (h *libraryHistory) forget(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	if _, ok := h.store.cutoffs[token]; !ok {
		delete(h.bindings, token)
	}
}

func (h *libraryHistory) binding(ctx context.Context, id string, segment int, token string) (libraryHistoryBinding, error) {
	if e := ctx.Err(); e != nil {
		return libraryHistoryBinding{}, e
	}
	h.mu.Lock()
	b, ok := h.bindings[token]
	h.mu.Unlock()
	if ok {
		if b.recording != id || b.segment != segment {
			return libraryHistoryBinding{}, ErrHistoryUnavailable
		}
		if _, e := h.store.Selection(token); e == nil {
			return b, nil
		}
		h.forget(token)
	}
	return h.restore(ctx, id, segment, token)
}

// resolve reports whether a token is live, or restored, and bound to this
// recording and segment.
func (h *libraryHistory) resolve(ctx context.Context, id string, segment int, token string) error {
	_, e := h.binding(ctx, id, segment, token)
	return e
}

// resolveVisual returns the frozen visual selection a token is bound to.
func (h *libraryHistory) resolveVisual(ctx context.Context, id string, segment int, token string) (visualstore.Selection, bool, error) {
	b, e := h.binding(ctx, id, segment, token)
	if e != nil || b.visual == nil {
		return visualstore.Selection{}, false, e
	}
	return *b.visual, true, nil
}

// exportPin resolves a live visual token to the export's frozen input: the
// bound visual selection, the activity selection pinned with it and state.json
// as read at pin time. It never refreshes a mismatched one, nor an expired one
// that cannot be restored to exactly that input.
func (h *libraryHistory) exportPin(ctx context.Context, id string, segment int, token string) (*visualExportPin, bool, error) {
	b, e := h.binding(ctx, id, segment, token)
	if e != nil || b.visual == nil {
		return nil, false, e
	}
	if b.state == nil {
		return nil, false, ErrHistoryUnavailable
	}
	return &visualExportPin{sel: *b.visual, activity: b.activity, state: b.state}, true, nil
}

func (h *libraryHistory) close() {
	_ = h.store.Close()
	h.mu.Lock()
	clear(h.bindings)
	clear(h.shared)
	h.mu.Unlock()
}
func historyViewerURL(id string, segment int, at float64, token string) string {
	u := viewerURL(id, "history", segment, at)
	if token != "" {
		u += "&cutoff=" + token
	}
	return u
}
func historyCarry(raw string, q libraryViewerQuery) string {
	if raw == "" || q.Cutoff == "" {
		return raw
	}
	sep := "?"
	if strings.Contains(raw, "?") {
		sep = "&"
	}
	return raw + sep + "segment=" + strconv.Itoa(q.Segment) + "&cutoff=" + q.Cutoff
}
func historyLink(raw string, segment int, q libraryViewerQuery) string {
	if q.Cutoff != "" && segment == q.Segment {
		return raw + "&cutoff=" + q.Cutoff
	}
	return raw
}

// errHistoryPermit is a window render that found no free permit in time.
var errHistoryPermit = errors.New("no window permit")

// admitHistory resolves a history request's token and, for a window that has to
// be rendered, takes one of the permits that bound renders. The player fetches a
// selected window and its neighbours together, so a render waits briefly
// (windowWait, not the request deadline) instead of refusing at once, and then
// answers 503 so it never holds a handler slot for long. An index and a window
// already in the cutoff's cache take no permit. Whether the window is cached is
// asked only of the cutoff that will serve it: a restored one starts empty.
func (h *libraryHandler) admitHistory(ctx context.Context, route libraryRoute) (release func(), e error) {
	release = func() {}
	resolve := func() error { return h.history.resolve(ctx, route.id, route.number, route.token) }
	if e = resolve(); e != nil || route.kind != "history-window" || h.history.store.windowCached(route.token, route.from) {
		return release, e
	}
	wait := time.NewTimer(h.windowWait)
	defer wait.Stop()
	select {
	case h.window <- struct{}{}:
		// The cutoff may be gone after the wait.
		return func() { <-h.window }, resolve()
	case <-wait.C:
	case <-ctx.Done():
	}
	return release, errHistoryPermit
}
func (h *libraryHandler) serveHistory(ctx context.Context, w http.ResponseWriter, r *http.Request, route libraryRoute) {
	release, e := h.admitHistory(ctx, route)
	defer release()
	if e != nil {
		status := http.StatusGone
		if errors.Is(e, ErrHistoryBusy) || errors.Is(e, errHistoryPermit) {
			status = http.StatusServiceUnavailable
		}
		libraryError(w, status)
		return
	}
	prefix := fmt.Sprintf("/history/%s/%d/%s/", route.id, route.number, route.token)
	var raw []byte
	if route.kind == "history-index" {
		raw, e = h.history.store.IndexContext(ctx, route.token, prefix)
	} else {
		raw, e = h.history.store.Window(ctx, route.token, route.from)
	}
	if e != nil {
		// A render-budget refusal is visible and final for this window; every
		// other failure, including a selection that no longer verifies, is the
		// expiry answer.
		status := http.StatusGone
		if errors.Is(e, errHistoryWindowBudget) {
			status = http.StatusUnprocessableEntity
		}
		libraryError(w, status)
		return
	}
	if libraryWantsGzip(w, r) {
		if body := libraryHistoryGzip(raw); body != nil {
			w.Header().Set("Content-Encoding", "gzip")
			raw = body
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(raw)
	}
}
