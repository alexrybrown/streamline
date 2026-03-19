package packager

import (
	"context"
	"io"
)

// segmentStore is the interface the packager requires for reading and writing
// segments and manifests. The concrete implementation (storage.S3Store) satisfies
// this interface implicitly.
type segmentStore interface {
	PutObject(ctx context.Context, key string, data io.Reader, size int64) error
	GetObject(ctx context.Context, key string) (io.ReadCloser, error)
}
