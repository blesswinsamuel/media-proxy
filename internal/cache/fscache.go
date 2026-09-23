package cache

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
)

const (
	shardPrefixLen = 2
	metaSuffix     = ".meta"
)

type FsCacheOptions struct {
	// TTL is the maximum age of an entry before it is evicted. 0 = no TTL.
	TTL time.Duration
	// MaxSize is the maximum total size of data files in the cache. When
	// exceeded, oldest-modified entries are evicted first. 0 = unlimited.
	MaxSize int64
	// SweepInterval is how often the background sweeper runs. 0 = default 1m.
	SweepInterval time.Duration
}

type FsCache struct {
	cachePath string
	options   FsCacheOptions

	size  atomic.Int64
	count atomic.Int64

	stopCh chan struct{}
}

func NewFsCache(cachePath string, options FsCacheOptions) Cache {
	if options.SweepInterval <= 0 {
		options.SweepInterval = time.Minute
	}
	cache := &FsCache{cachePath: cachePath, options: options, stopCh: make(chan struct{})}
	registerGauge(cachePath, "media_proxy_cache_fs_size_bytes", func() float64 { return float64(cache.size.Load()) })
	registerGauge(cachePath, "media_proxy_cache_fs_files_count", func() float64 { return float64(cache.count.Load()) })
	go cache.sweepLoop()
	return cache
}

func registerGauge(cachePath, name string, fn func() float64) {
	if err := prometheus.Register(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name:        name,
		ConstLabels: prometheus.Labels{"cache_path": cachePath},
	}, fn)); err != nil {
		log.Warn().Err(err).Str("cache_path", cachePath).Msgf("failed to register metric %s", name)
	}
}

// Stop terminates the background sweeper.
func (c *FsCache) Stop() {
	select {
	case <-c.stopCh:
	default:
		close(c.stopCh)
	}
}

// path returns the sharded file path for a key: <cachePath>/<aa>/<key>
func (c *FsCache) path(key string) string {
	prefix := key
	if len(prefix) > shardPrefixLen {
		prefix = prefix[:shardPrefixLen]
	}
	return filepath.Join(c.cachePath, prefix, key)
}

func (c *FsCache) open(key string) (*os.File, error) {
	file, err := os.Open(c.path(key))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return file, nil
}

// Get gets the file from local filesystem
func (c *FsCache) Get(key string) ([]byte, error) {
	file, err := c.open(key)
	if err != nil {
		return nil, err
	}
	if file == nil {
		return nil, nil
	}
	defer file.Close()
	c.touch(key)
	return ReadAllPooled(file)
}

// GetStream returns an open file handle for the cached entry, or nil if the
// entry does not exist. Reading is streamed; no full-buffer allocation.
func (c *FsCache) GetStream(key string) (io.ReadSeekCloser, error) {
	file, err := c.open(key)
	if err != nil {
		return nil, err
	}
	if file == nil {
		return nil, nil
	}
	c.touch(key)
	return file, nil
}

// touch bumps the entry's mtime so hot entries survive TTL/LRU eviction.
func (c *FsCache) touch(key string) {
	now := time.Now()
	_ = os.Chtimes(c.path(key), now, now)
}

// Put puts a file into the filesystem cache
func (c *FsCache) Put(key string, data []byte) error {
	return c.PutStream(key, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// PutStream atomically writes streamed data into the cache. The writer
// function receives a file writer and must write the full entry.
func (c *FsCache) PutStream(key string, write func(w io.Writer) error) error {
	fw, err := c.NewWriter(key)
	if err != nil {
		return err
	}
	if err := write(fw); err != nil {
		fw.(*cacheFileWriter).abort()
		return err
	}
	return fw.Close()
}

// StreamCache is implemented by caches that support streaming writes.
type StreamCache interface {
	// NewWriter returns a writer for a new cache entry. The entry becomes
	// visible atomically when Close is called successfully.
	NewWriter(key string) (io.WriteCloser, error)
}

type cacheFileWriter struct {
	c       *FsCache
	key     string
	file    *os.File
	tmpPath string
}

func (w *cacheFileWriter) Write(p []byte) (int, error) {
	return w.file.Write(p)
}

func (w *cacheFileWriter) Close() error {
	if err := w.file.Close(); err != nil {
		w.abort()
		return err
	}
	if err := os.Rename(w.tmpPath, w.c.path(w.key)); err != nil {
		w.abort()
		return err
	}
	if info, err := os.Stat(w.c.path(w.key)); err == nil {
		w.c.size.Add(info.Size())
		w.c.count.Add(1)
	}
	return nil
}

func (w *cacheFileWriter) abort() {
	w.file.Close()
	os.Remove(w.tmpPath)
}

// Discard aborts the pending write and removes any partial data.
func (w *cacheFileWriter) Discard() {
	w.abort()
}

// NewWriter returns a writer for a new cache entry. The entry becomes
// visible atomically when Close is called successfully.
func (c *FsCache) NewWriter(key string) (io.WriteCloser, error) {
	filePath := c.path(key)
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		return nil, err
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(filePath), ".tmp-"+key+"-*")
	if err != nil {
		return nil, err
	}
	return &cacheFileWriter{c: c, key: key, file: tmpFile, tmpPath: tmpFile.Name()}, nil
}

// Exists checks if a file exists in the filesystem cache
func (c *FsCache) Exists(key string) (bool, error) {
	_, err := os.Stat(c.path(key))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Delete removes the entry and its sidecar metadata from the cache.
func (c *FsCache) Delete(key string) error {
	filePath := c.path(key)
	info, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := os.Remove(filePath); err != nil {
		return err
	}
	c.size.Add(-info.Size())
	c.count.Add(-1)
	os.Remove(filePath + metaSuffix)
	return nil
}

// GetMeta returns the raw metadata bytes for a key, or nil if not present.
func (c *FsCache) GetMeta(key string) ([]byte, error) {
	file, err := os.Open(c.path(key) + metaSuffix)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer file.Close()
	return ReadAllPooled(file)
}

// SetMeta writes metadata bytes for a key.
func (c *FsCache) SetMeta(key string, meta []byte) error {
	return c.PutStream(key+metaSuffix, func(w io.Writer) error {
		_, err := w.Write(meta)
		return err
	})
}

func (c *FsCache) sweepLoop() {
	// Seed counters and enforce budgets immediately, then on an interval.
	c.sweep()
	ticker := time.NewTicker(c.options.SweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			c.sweep()
		}
	}
}

type sweepEntry struct {
	path  string
	mtime time.Time
	size  int64
}

// sweep walks the cache directory: removes entries older than the TTL,
// evicts oldest entries when over the size budget, and resyncs the
// size/count counters.
func (c *FsCache) sweep() {
	start := time.Now()
	var size, count int64
	var entries []sweepEntry
	cutoff := time.Time{}
	if c.options.TTL > 0 {
		cutoff = time.Now().Add(-c.options.TTL)
	}
	err := filepath.WalkDir(c.cachePath, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".tmp-") {
			// transient write-in-progress; also clean up stale temp files
			if info, err := d.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
				os.Remove(path)
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		// sidecar metadata: drop it if its data entry is gone
		if filepath.Ext(name) == metaSuffix {
			if _, err := os.Stat(path[:len(path)-len(metaSuffix)]); os.IsNotExist(err) {
				os.Remove(path)
			}
			return nil
		}
		size += info.Size()
		count++
		if cutoff.IsZero() && c.options.MaxSize <= 0 {
			return nil
		}
		if !cutoff.IsZero() && info.ModTime().Before(cutoff) {
			os.Remove(path)
			os.Remove(path + metaSuffix)
			size -= info.Size()
			count--
			return nil
		}
		entries = append(entries, sweepEntry{path: path, mtime: info.ModTime(), size: info.Size()})
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		log.Warn().Err(err).Str("cache_path", c.cachePath).Msg("cache sweep walk failed")
		return
	}
	if c.options.MaxSize > 0 && size > c.options.MaxSize {
		sort.Slice(entries, func(i, j int) bool { return entries[i].mtime.Before(entries[j].mtime) })
		for _, e := range entries {
			if size <= c.options.MaxSize {
				break
			}
			if err := os.Remove(e.path); err == nil {
				os.Remove(e.path + metaSuffix)
				size -= e.size
				count--
			}
		}
		log.Debug().Str("cache_path", c.cachePath).Int64("size", size).Int64("max_size", c.options.MaxSize).Msg("cache size budget exceeded, evicted oldest entries")
	}
	c.size.Store(size)
	c.count.Store(count)
	log.Debug().Str("cache_path", c.cachePath).Int64("size", size).Int64("count", count).Dur("took", time.Since(start)).Msg("cache sweep completed")
}
