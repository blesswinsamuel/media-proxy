package loader

import (
	"context"
	"errors"
	"io"
	"net/http"
)

// MediaMeta holds upstream validators for revalidation.
type MediaMeta struct {
	ETag         string
	LastModified string
}

// ErrNotModified is returned by GetMediaValidated when the upstream responds
// with 304 Not Modified.
var ErrNotModified = errors.New("not modified")

type Loader interface {
	GetMedia(ctx context.Context, key string) ([]byte, *MediaMeta, error)
	// GetMediaValidated performs a conditional GET using the provided
	// validators. Returns ErrNotModified if the upstream responds with 304.
	GetMediaValidated(ctx context.Context, key string, etag, lastModified string) ([]byte, *MediaMeta, error)
	// GetMediaStream streams the upstream response directly to the response
	// writer. cacheWriter, when non-nil, is written to in lockstep with the
	// client response so the media is cached; it is closed (and committed)
	// once the body has been fully consumed.
	GetMediaStream(ctx context.Context, key string, w http.ResponseWriter, cacheWriter io.WriteCloser) error
	// GetMediaToWriter performs a GET (conditional when validators are non-empty)
	// and streams the response body directly into the writer returned by
	// openWriter without buffering the full body in memory. Returns
	// ErrNotModified on 304 without calling openWriter.
	GetMediaToWriter(ctx context.Context, key string, etag, lastModified string, openWriter func() (io.WriteCloser, error)) (*MediaMeta, error)
}
