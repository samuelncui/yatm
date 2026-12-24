package media

import (
	"context"
	"io"
	"io/fs"
	"sync/atomic"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/transfer"
)

// BoundSource binds a Media SourceRef to one transfer item. A caller embeds it and adds its own Targets
// and result state. It names the native path, or the on-Media path for a content source; records
// whether the engine opened a content source, so a result for an unopened one is not read as the health
// of that file; and decodes a compressed native copy.
type BoundSource struct {
	mediaPath string
	ref       SourceRef
	storage   *entity.StorageMetadata
	size      int64
	stored    *StoredHash
	opened    atomic.Bool
}

// NewBoundSource binds ref, the source of the copy at mediaPath. storage and size describe the copy
// as recorded: a compressed native copy decodes to size bytes. A non-nil stored hashes the stored
// bytes as they are decoded.
func NewBoundSource(
	mediaPath string, ref SourceRef, storage *entity.StorageMetadata, size int64, stored *StoredHash,
) *BoundSource {
	return &BoundSource{mediaPath: mediaPath, ref: ref, storage: storage, size: size, stored: stored}
}

// Source is the native path, or mediaPath for a content source, which has no path of its own.
func (s *BoundSource) Source() string {
	if s.ref.Content != nil {
		return s.mediaPath
	}
	return s.ref.Path
}

// ContentSource is nil for a native path.
func (s *BoundSource) ContentSource() transfer.ContentSource {
	if s.ref.Content == nil {
		return nil
	}
	return openTracker{source: s}
}

// SourceDecoder decodes a native copy whose storage names a compression algorithm; a content
// source decodes its own members.
func (s *BoundSource) SourceDecoder() (string, func(io.Reader) (io.ReadCloser, error), int64) {
	if s.ref.Content != nil {
		return "", nil, 0
	}
	return copyDecoder(s.storage, s.size, s.stored)
}

// Unopened reports a content source the engine never opened.
func (s *BoundSource) Unopened() bool {
	return s.ref.Content != nil && !s.opened.Load()
}

type openTracker struct{ source *BoundSource }

func (t openTracker) Open(ctx context.Context) (fs.File, error) {
	t.source.opened.Store(true)
	return t.source.ref.Content.Open(ctx)
}
