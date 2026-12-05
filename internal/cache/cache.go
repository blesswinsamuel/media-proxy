package cache

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"time"
)

var ErrNotFound = errors.New("cache miss")

// ReadSeekCloserAt is a cached entry opened for reading/seeking/Range serving.
type ReadSeekCloserAt interface {
	io.ReadSeekCloser
	io.ReaderAt
}

// CommitWriter streams a cache entry atomically; Close commits and Discard aborts.
type CommitWriter interface {
	io.WriteCloser
	Discard()
}

// EntryMeta stores metadata alongside cached originals and derived artifacts.
type EntryMeta struct {
	ContentType  string    `json:"contentType,omitempty"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"lastModified,omitempty"`
	Version      string    `json:"version,omitempty"`
	FreshUntil   int64     `json:"freshUntil,omitempty"`
	Size         int64     `json:"size,omitempty"`
	ModTime      time.Time `json:"-"`
}

// Entry represents an open cached item.
type Entry struct {
	Body     ReadSeekCloserAt
	Meta     EntryMeta
	FilePath string // Non-empty for L1 disk entries so libvips can read directly from disk.
}

// Cache defines the context-aware v2 cache contract.
type Cache interface {
	Open(ctx context.Context, key string) (*Entry, error)
	Put(ctx context.Context, key string, data []byte, meta EntryMeta) error
	NewWriter(ctx context.Context, key string, meta EntryMeta) (CommitWriter, error)
	GetMeta(ctx context.Context, key string) (EntryMeta, error)
	SetMeta(ctx context.Context, key string, meta EntryMeta) error
	Delete(ctx context.Context, key string) error
	DeletePrefix(ctx context.Context, prefix string) (int, error)
	Close() error
}

func Sha256Hash(data string) string {
	sum := sha256.Sum256([]byte(data))
	return fmt.Sprintf("%x", sum)
}
