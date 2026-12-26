package visualstore

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"slices"
)

// authenticBlocks is how many authenticated blocks one sealed reader keeps. A
// history cutoff re-checks its first block on every request, then reads the
// block of the window asked for.
const authenticBlocks = 2

// authenticBlock is a view block of a sealed file whose complete chain was
// recomputed, with everything it was recomputed from: its header and payload,
// the preceding chain and the head of every screen it names. Computing the
// chain again from the same bytes cannot give another result.
type authenticBlock struct {
	block     storedViewBlock
	preceding []byte
	screens   []authenticHead // ascending IDs, so their chunks load in order
	views     []ViewRecord    // shared: read only
}

type authenticHead struct {
	id   int64
	head screenCheck
}

// findAuthentic returns the kept block with this header, payload and chain.
func (r *Reader) findAuthentic(b storedViewBlock) *authenticBlock {
	r.blockMu.Lock()
	defer r.blockMu.Unlock()
	for i, a := range r.authentic {
		if a.block.same(b) && bytes.Equal(a.block.chain, b.chain) {
			copy(r.authentic[1:i+1], r.authentic[:i])
			r.authentic[0] = a
			return a
		}
	}
	return nil
}

// stillAuthentic reads every screen head again, as a recomputation would, and
// reports whether they and the preceding chain are the ones a was computed
// from. If not, the caller recomputes the chain, and reports what is wrong.
func (r *Reader) stillAuthentic(tx *sql.Tx, a *authenticBlock, preceding []byte) bool {
	if !bytes.Equal(a.preceding, preceding) {
		return false
	}
	for _, s := range a.screens {
		h, err := r.contents().head(context.Background(), tx, s.id)
		if err != nil || h.cols != s.head.cols || h.rows != s.head.rows || !bytes.Equal(h.hash, s.head.hash) {
			return false
		}
	}
	return true
}

// keepAuthentic keeps a block whose chain has just been recomputed. Blocks
// beyond the sealer's own size are not kept, which bounds the memory.
func (r *Reader) keepAuthentic(b storedViewBlock, preceding []byte, screens map[int64]screenCheck, views []ViewRecord) {
	if !r.sealed || len(views) > SealBlockViews {
		return
	}
	a := &authenticBlock{block: b, preceding: preceding, screens: make([]authenticHead, 0, len(screens)), views: views}
	for id, h := range screens {
		h.hash = bytes.Clone(h.hash) // it points into a decoded chunk
		a.screens = append(a.screens, authenticHead{id, h})
	}
	slices.SortFunc(a.screens, func(x, y authenticHead) int { return cmp.Compare(x.id, y.id) })
	r.blockMu.Lock()
	defer r.blockMu.Unlock()
	r.cachedBlock, r.cachedViews = storedViewBlock{}, nil // superseded by a
	kept := []*authenticBlock{a}
	for _, old := range r.authentic {
		if len(kept) < authenticBlocks && old.block.first != b.first {
			kept = append(kept, old)
		}
	}
	r.authentic = kept
}
