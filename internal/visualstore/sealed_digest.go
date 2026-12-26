package visualstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
)

// sealManifestMax bounds the manifest, as seal.Open does.
const sealManifestMax = 64 << 10

// SealDigest is the manifest digest of the sealed file this reader has open:
// the content key of the whole file, as seal.File.Digest, and checked as
// seal.Open checks it, because OpenSealed does not read the seal. It is nil for
// the store of a recording that is not sealed.
func (r *Reader) SealDigest(ctx context.Context) ([]byte, error) {
	if !r.sealed {
		return nil, nil
	}
	var manifest, digest []byte
	err := r.read(ctx, func(tx *sql.Tx) error {
		// Sizes are checked before anything is read.
		var rows, valid int
		if err := tx.QueryRow(`SELECT COUNT(*), COALESCE(SUM(id = 1 AND length(CAST(manifest AS BLOB)) BETWEEN 1 AND ? AND length(CAST(digest AS BLOB)) = ?), 0) FROM seal`, sealManifestMax, sha256.Size).Scan(&rows, &valid); err != nil {
			return err
		}
		if rows != 1 || valid != 1 {
			return fmt.Errorf("seal: invalid envelope")
		}
		return tx.QueryRow(`SELECT CAST(manifest AS BLOB), CAST(digest AS BLOB) FROM seal WHERE id = 1`).Scan(&manifest, &digest)
	})
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(manifest); !bytes.Equal(sum[:], digest) {
		return nil, fmt.Errorf("seal: manifest digest mismatch")
	}
	return digest, nil
}
