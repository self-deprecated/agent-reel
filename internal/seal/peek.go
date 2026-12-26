package seal

import (
	"bytes"
	"encoding/json"
	"errors"
)

var errPeek = errors.New("sealed file needs a full read")

// PeekState returns the embedded state.json of the sealed file at path, to
// order many files cheaply. It is a hint, never a verdict: it proves only that
// the bytes carry the digest the file's own manifest names. Open requires the
// same digests, so for a file Open accepts it returns the same bytes or an
// error. Callers must Open the file they select and any file it refuses.
func PeekState(path string) ([]byte, error) {
	db, err := immutableDB(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// Views of these names could run any query.
	var tables int
	if err = db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE name IN ('seal','source_files') AND type='table' AND rootpage>0").Scan(&tables); err != nil {
		return nil, err
	}
	if tables != 2 {
		return nil, errPeek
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
