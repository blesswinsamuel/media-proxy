package cache

import (
	"crypto/sha256"
	"fmt"
	"io"

	"github.com/rs/zerolog/log"
)

// ReadSeekCloserAt is a cached entry opened for reading. ReaderAt is part of
// the contract so callers can hand a section of the entry — past an in-file
// header, say — to http.ServeContent, which rewinds its reader to offset 0
// and would otherwise replay the header as part of the body.
type ReadSeekCloserAt interface {
	io.ReadSeekCloser
	io.ReaderAt
}

type Cache interface {
	Get(key string) ([]byte, error)
	Put(key string, data []byte) error
	Exists(key string) (bool, error)
	// GetStream returns a ReadSeekCloserAt for the cached entry, or nil if not
	// found. Callers must Close the reader when done.
	GetStream(key string) (ReadSeekCloserAt, error)
	// PutStream atomically writes streamed data into the cache. The write
	// function must write the full entry to the given writer.
	PutStream(key string, write func(w io.Writer) error) error
	// Delete removes the entry (and any sidecar metadata) from the cache.
	Delete(key string) error
}

// MetaCache is an optional interface for caches that support sidecar metadata
// files associated with a data entry.
type MetaCache interface {
	// GetMeta returns the raw metadata bytes for a key, or nil if not present.
	GetMeta(key string) ([]byte, error)
	// SetMeta writes metadata bytes for a key.
	SetMeta(key string, meta []byte) error
}

// FilePathCache is an optional interface for disk-backed caches that expose
// direct filesystem paths so callers (e.g. libvips) can read without
// buffering entries into Go heap memory.
type FilePathCache interface {
	// GetPath returns the filesystem path for an existing entry, or "" if
	// not found, refreshing its LRU mtime when stale.
	GetPath(key string) (string, error)
}

func GetCachedOrFetch(cache Cache, key string, fetch func() ([]byte, error)) ([]byte, error) {
	keyHashed := Sha256Hash(key)
	if cachedImage, err := cache.Get(keyHashed); err != nil {
		return nil, fmt.Errorf("failed to fetch from cache: %w", err)
	} else if cachedImage != nil {
		log.Debug().Str("key", key).Str("keyHashed", keyHashed).Int("size", len(cachedImage)).Msgf("Cache hit")
		return cachedImage, nil
	}
	log.Debug().Str("key", key).Str("keyHashed", keyHashed).Msgf("Cache miss")
	img, err := fetch()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch from upstream: %w", err)
	}
	if err := cache.Put(keyHashed, img); err != nil {
		return nil, fmt.Errorf("failed to put to cache: %w", err)
	}
	return img, nil
}

func Sha256Hash(data string) string {
	h := sha256.New()
	h.Write([]byte(data))
	bs := h.Sum(nil)
	return fmt.Sprintf("%x", bs)
}
