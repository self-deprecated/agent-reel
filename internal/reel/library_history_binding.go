package reel

import (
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
	selection, e := h.pinWith(ctx, root, id, number, reuse, "")
	if e == nil {
		h.mu.Lock()
		h.shared[key] = selection.Token
		h.mu.Unlock()
	}
	return selection, e
}

// unchanged reports whether a fresh observation of the recording equals the
// binding's frozen visual selection, pin-time state and activity selection.
func (h *libraryHistory) unchanged(ctx context.Context, root, id string, b libraryHistoryBinding) bool {
	now, e := observeHistory(ctx, root, id, b.segment)
	return e == nil && reflect.DeepEqual(*now.visual, *b.visual) && reflect.DeepEqual(*now.state, *b.state) &&
		now.activity.absent == b.activity.absent && reflect.DeepEqual(now.activity.selection.selection, b.activity.selection.selection)
}

// observeHistory reads what a cutoff pinned now would be bound to, without
// building one.
func observeHistory(ctx context.Context, root, id string, segment int) (libraryHistoryBinding, error) {
	reader, state, e := libraryVisualReader(ctx, root, id, newLibraryGuard(ctx))
	if e != nil {
		return libraryHistoryBinding{}, e
	}
	sel, e := reader.Snapshot(ctx)
	if e = errors.Join(e, reader.Close()); e != nil {
		return libraryHistoryBinding{}, e
	}
	activity := pinActivityIndexed(ctx, root, id, sel)
	return libraryHistoryBinding{recording: id, segment: segment, visual: &sel, activity: activity, state: &state}, activity.err
}

// A sealed recording never changes, so its cutoff's token is derived from what
// the cutoff serves instead of drawn at random. The first half (source) names
// the recording, segment, visual selection with its chain, state and activity
// selection; the second half the planned index, so a library that cuts windows
// differently never answers for an index an open page already holds. A token
// that outlived its cutoff can therefore prove what it stood for (restore).
const sealedHistoryTokenVersion = "sealed-history/1"

func (b libraryHistoryBinding) source() (string, bool) {
	if b.visual == nil || b.state == nil || b.activity == nil || b.activity.err != nil {
		return "", false
	}
	raw, e := json.Marshal(struct {
		Version, Recording string
		Segment            int
		Visual             *visualstore.Selection
		State              *State
		ActivityAbsent     bool
		Activity           activitystore.Selection
	}{sealedHistoryTokenVersion, b.recording, b.segment, b.visual, b.state, b.activity.absent, b.activity.selection.selection})
	if e != nil {
		return "", false
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8]), true
}

// sealedHistoryToken is the token of a sealed recording's cutoff, or "" (a
// random token) when what it serves cannot be named.
func sealedHistoryToken(b libraryHistoryBinding, cutoff *visualHistoryCutoff) string {
	source, ok := b.source()
	index, e := cutoff.index("/history/" + zeroToken + "/1/" + zeroToken + "/")
	if !ok || e != nil {
		return ""
	}
	sum := sha256.Sum256(append([]byte(source), index...))
	return source + hex.EncodeToString(sum[:8])
}

func historySealed(ctx context.Context, root, id string) bool {
	location, e := libraryLocate(root, id, newLibraryGuard(ctx))
	return e == nil && location.Kind == "sealed"
}

// restore pins a dead token again (the library restarted, the lease expired or
// newer cutoffs evicted it), only when the token proves that it stood for
// exactly what the sealed recording holds now. Everything else, always
// including a recording that is not sealed, is refused: reopening it is the
// user's choice, because it may have moved on. The proof is checked before a
// build, so a token that fails it costs no pin and evicts nothing; requests for
// one token share one build.
func (h *libraryHistory) restore(ctx context.Context, id string, segment int, token string) (libraryHistoryBinding, error) {
	if !historySealed(ctx, h.root, id) {
		return libraryHistoryBinding{}, ErrHistoryUnavailable
	}
	b, e := observeHistory(ctx, h.root, id, segment)
	if e != nil {
		return libraryHistoryBinding{}, ErrHistoryUnavailable
	}
	if source, ok := b.source(); !ok || !strings.HasPrefix(token, source) {
		return libraryHistoryBinding{}, ErrHistoryUnavailable
	}
	held := func(context.Context) (string, bool) { return token, true }
	selection, e := h.pinWith(ctx, h.root, id, segment, held, token)
	if e == nil {
		_, e = h.bind(selection, b)
	}
	if e == nil {
		// Page loads of the recording share it (pinShared).
		h.mu.Lock()
		h.shared[historySharedKey{id, segment}] = token
		h.mu.Unlock()
	}
	return b, e
}

func (h *libraryHistory) pinVisual(ctx context.Context, root, id string, number int) (HistorySelection, error) {
	return h.pinWith(ctx, root, id, number, nil, "")
}

// pinWith builds and binds a cutoff unless reuse names a held one. want, when
// set, is the only token the cutoff may have.
func (h *libraryHistory) pinWith(ctx context.Context, root, id string, number int, reuse func(context.Context) (string, bool), want string) (HistorySelection, error) {
	config := h.visual
	var binding libraryHistoryBinding
	var token string
	reused := false
	probe := reuse
	if reuse != nil {
		probe = func(ctx context.Context) (string, bool) {
			token, ok := reuse(ctx)
			reused = ok
			return token, ok
		}
	}
	selection, e := h.store.pinNamed(ctx, probe, func(ctx context.Context) (historyCutoff, error) {
		reused = false
		if h.onBuild != nil {
			h.onBuild()
		}
		// Sealing is final: sealed before the build means built from the file.
		sealed := historySealed(ctx, root, id)
		cutoff, e := buildVisualHistory(ctx, h.store.tempParent, root, id, number, config)
		if e != nil {
			return nil, e
		}
		sel, state := cutoff.Selection(), cutoff.State()
		// The activity selection is frozen now, under the same build admission
		// and right after the visual one, never lazily at a first read.
		activity := pinActivityIndexed(ctx, root, id, sel)
		// Marks on the timeline come from that same activity selection; they
		// are optional, so a failure leaves the index without them.
		_ = cutoff.addActivityMarks(ctx, root, id, activity)
		binding = libraryHistoryBinding{recording: id, segment: number, visual: &sel, activity: activity, state: &state}
		if sealed {
			token = sealedHistoryToken(binding, cutoff)
		}
		if want != "" && token != want {
			return nil, errors.Join(ErrHistoryUnavailable, cutoff.Close())
		}
		return cutoff, nil
	}, func() string { return token })
	if e != nil || reused {
		return selection, e
	}
	return h.bind(selection, binding)
}
func (h *libraryHistory) bind(selection HistorySelection, binding libraryHistoryBinding) (HistorySelection, error) {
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
	if h.store.closed {
		return HistorySelection{}, ErrHistoryUnavailable
	}
	h.bindings[selection.Token] = binding
	return selection, nil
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
		h.mu.Lock()
		delete(h.bindings, token)
		h.mu.Unlock()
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
func (h *libraryHandler) serveHistory(ctx context.Context, w http.ResponseWriter, r *http.Request, route libraryRoute) {
	if e := h.history.resolve(ctx, route.id, route.number, route.token); e != nil {
		status := http.StatusGone
		if errors.Is(e, ErrHistoryBusy) {
			status = http.StatusServiceUnavailable
		}
		libraryError(w, status)
		return
	}
	prefix := fmt.Sprintf("/history/%s/%d/%s/", route.id, route.number, route.token)
	var raw []byte
	var e error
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
