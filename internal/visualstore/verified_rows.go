package visualstore

import (
	"bytes"
	"slices"
	"sync"
	"unsafe"

	"github.com/self-deprecated/agent-reel/internal/castexport"
)

// verifiedRowBytes is the memory one sealed reader, or one NearbyScreens of a
// live store, may spend on verified rows, over both generations. A screen of
// the largest valid geometry decodes to 512 KiB, so each generation holds at
// least one whole screen.
const verifiedRowBytes = 2 << 20

// verifiedRowOverhead charges a row's hash, slice headers and map slots, so
// that narrow rows are bounded too.
const verifiedRowOverhead = 192

const cellBytes = int(unsafe.Sizeof(castexport.Cell{}))

type verifiedRow struct {
	cells []castexport.Cell
	hash  []byte
}

// verifiedRows keeps recently shown rows of one immutable sealed file, or of a
// live store for the length of one NearbyScreens, decoded and already checked
// against their recorded hashes: consecutive screens share most of their rows.
// A row's cells are kept from its second read on; the first only notes its ID,
// so output that scrolls past once is not copied. Rows enter young; when young
// holds half the budget it becomes old, and the previous old is dropped with
// every row not shown since. Nothing outside this type may keep or modify a
// row's cells. A nil *verifiedRows holds nothing.
type verifiedRows struct {
	limit      int
	mu         sync.Mutex
	young, old map[int64]verifiedRow // nil cells: only noted
	bytes      int                   // charged to young
}

func newVerifiedRows(limit int) *verifiedRows { return &verifiedRows{limit: limit} }

// get returns a verified row. Its cells are shared: the caller must copy them.
func (v *verifiedRows) get(id int64) (verifiedRow, bool) {
	if v == nil {
		return verifiedRow{}, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	row, ok := v.young[id]
	if !ok {
		if row = v.old[id]; row.cells != nil {
			v.add(id, row)
		}
	}
	return row, row.cells != nil
}

// put offers a row whose cells the caller has just checked against hash. What
// is kept is a copy, of the hash too: it may point into a decoded chunk.
func (v *verifiedRows) put(id int64, cells []castexport.Cell, hash []byte) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	row, noted := v.young[id]
	if row.cells != nil {
		return
	}
	if !noted {
		_, noted = v.old[id]
	}
	if noted {
		row = verifiedRow{cells: slices.Clone(cells), hash: bytes.Clone(hash)}
	}
	v.add(id, row)
}

func (v *verifiedRows) add(id int64, row verifiedRow) {
	size := len(row.cells)*cellBytes + verifiedRowOverhead
	if v.young == nil || v.bytes+size > v.limit/2 {
		v.young, v.old, v.bytes = make(map[int64]verifiedRow), v.young, 0
	}
	v.young[id] = row
	v.bytes += size
}
