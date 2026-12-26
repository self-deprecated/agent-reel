package visualstore

import (
	"context"
	"crypto/sha256"
	"fmt"
)

// SealDigest is the manifest digest of the sealed file this reader has open:
// the content key of the whole file, as seal.File.Digest. It is nil for the
// store of a recording that is not sealed.
func (r *Reader) SealDigest(ctx context.Context) ([]byte, error) {
	if !r.sealed {
		return nil, nil
	}
	var digest []byte
	if err := r.db.QueryRowContext(ctx, "SELECT digest FROM seal WHERE id = 1").Scan(&digest); err != nil {
		return nil, err
	}
	if len(digest) != sha256.Size {
		return nil, fmt.Errorf("seal: invalid digest")
	}
	return digest, nil
}
