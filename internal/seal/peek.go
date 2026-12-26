package seal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/self-deprecated/agent-reel/internal/visualstore"
)

var errPeek = errors.New("sealed file needs a full read")

// PeekState returns the embedded state.json of the sealed file at path, to
// order many files cheaply. It is a hint, never a verdict: it proves only that
// a private file with the exact sealed schema carries the state its own manifest
// names. Open requires all of that too, so for a file Open accepts it returns
// the same bytes or an error. Callers must Open the file they select and any
// file it refuses.
func PeekState(path string) ([]byte, error) {
	if reservedName(filepath.Base(path)) {
		return nil, refuse(errors.New("unpublished reserved seal name"))
	}
	if err := visualstore.CheckSealedPath(path); err != nil {
		return nil, err
	}
	db, err := immutableDB(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// Under any other schema the query below could run a view, compute a
	// generated column of any size, or scan where it should look up one key.
	if err = exactSchema(context.Background(), db, nil); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	var manifest, sum, state []byte
	if err = db.QueryRow(`SELECT CAST(manifest AS BLOB),digest,data FROM seal,source_files
		WHERE id=1 AND name='state.json' AND length(CAST(manifest AS BLOB))<=? AND length(digest)=32 AND length(data)<=?`,
		64<<10, sourceBounds["state.json"]).Scan(&manifest, &sum, &state); err != nil {
		return nil, err
	}
	var m struct {
		SourceFiles map[string][]byte `json:"sourceFiles"`
	}
	if !bytes.Equal(digest(manifest), sum) || json.Unmarshal(manifest, &m) != nil || !bytes.Equal(digest(state), m.SourceFiles["state.json"]) {
		return nil, errPeek
	}
	return state, nil
}
