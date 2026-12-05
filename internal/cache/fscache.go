package cache

import (
	"context"
	"encoding/json"
	"fmt"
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
	TTL           time.Duration
	MaxSize       int64
	SweepInterval time.Duration
	TouchInterval time.Duration
	Registerer    prometheus.Registerer
}

// FsCache is a local NVMe/disk LRU+TTL cache with sharded namespaces and sidecar metadata.
type FsCache struct {
	root    string
	options FsCacheOptions

	size  atomic.Int64
	count atomic.Int64

	stopCh chan struct{}
	doneCh chan struct{}
}

func NewFsCache(root string, options FsCacheOptions) (*FsCache, error) {
	if options.SweepInterval <= 0 {
		options.SweepInterval = 5 * time.Minute
	}
	if options.TouchInterval <= 0 {
		options.TouchInterval = 30 * time.Minute
	}
	if options.TTL > 0 && options.TTL/4 < options.TouchInterval {
		options.TouchInterval = options.TTL / 4
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0755); err != nil {
		return nil, err
	}

	c := &FsCache{
		root:    abs,
		options: options,
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}

	if options.Registerer != nil {
		registerFsGauge(options.Registerer, abs, "media_proxy_cache_l1_size_bytes", func() float64 { return float64(c.size.Load()) })
		registerFsGauge(options.Registerer, abs, "media_proxy_cache_l1_files_count", func() float64 { return float64(c.count.Load()) })
	}

	go c.sweepLoop()
	return c, nil
}

func registerFsGauge(reg prometheus.Registerer, cachePath, name string, fn func() float64) {
	if err := reg.Register(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name:        name,
		ConstLabels: prometheus.Labels{"cache_path": cachePath},
	}, fn)); err != nil {
		log.Warn().Err(err).Str("cache_path", cachePath).Msgf("failed to register metric %s", name)
	}
}

func (c *FsCache) Close() error {
	select {
	case <-c.stopCh:
	default:
		close(c.stopCh)
	}
	<-c.doneCh
	return nil
}

// Ping checks that the L1 directory is writable.
func (c *FsCache) Ping() error {
	f, err := os.CreateTemp(c.root, ".ready-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

// path maps "ns1/ns2/<leaf>" -> "<root>/ns1/ns2/<leaf[:2]>/<leaf>".
func (c *FsCache) path(key string) (string, error) {
	clean := strings.TrimPrefix(filepath.ToSlash(key), "/")
	if clean == "" || strings.Contains(clean, "..") {
		return "", fmt.Errorf("invalid cache key %q", key)
	}
	dirPart := ""
	leaf := clean
	if idx := strings.LastIndexByte(clean, '/'); idx >= 0 {
		dirPart = clean[:idx]
		leaf = clean[idx+1:]
	}
	if leaf == "" {
		return "", fmt.Errorf("invalid cache key %q", key)
	}
	shard := leaf
	if len(shard) > shardPrefixLen {
		shard = shard[:shardPrefixLen]
	}
	parts := []string{c.root}
	if dirPart != "" {
		parts = append(parts, filepath.FromSlash(dirPart))
	}
	parts = append(parts, shard, leaf)
	return filepath.Join(parts...), nil
}

func (c *FsCache) Open(ctx context.Context, key string) (*Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := c.path(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if info.Size() == 0 {
		f.Close()
		return nil, ErrNotFound
	}
	c.touchIfStale(p, info.ModTime())

	meta, _ := c.readMetaFile(p + metaSuffix)
	meta.Size = info.Size()
	meta.ModTime = info.ModTime()
	return &Entry{
		Body:     f,
		Meta:     meta,
		FilePath: p,
	}, nil
}

func (c *FsCache) touchIfStale(filePath string, modTime time.Time) {
	if time.Since(modTime) >= c.options.TouchInterval {
		now := time.Now()
		_ = os.Chtimes(filePath, now, now)
	}
}

func (c *FsCache) Put(ctx context.Context, key string, data []byte, meta EntryMeta) error {
	w, err := c.NewWriter(ctx, key, meta)
	if err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		w.Discard()
		return err
	}
	return w.Close()
}

func (c *FsCache) NewWriter(ctx context.Context, key string, meta EntryMeta) (CommitWriter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	destPath, err := c.path(key)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return nil, err
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(destPath), ".tmp-*")
	if err != nil {
		return nil, err
	}
	return &fsWriter{
		c:        c,
		key:      key,
		destPath: destPath,
		file:     tmpFile,
		tmpPath:  tmpFile.Name(),
		meta:     meta,
	}, nil
}

type fsWriter struct {
	c        *FsCache
	key      string
	destPath string
	file     *os.File
	tmpPath  string
	meta     EntryMeta
	closed   bool
}

func (w *fsWriter) Write(p []byte) (int, error) {
	return w.file.Write(p)
}

func (w *fsWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if err := w.file.Close(); err != nil {
		_ = os.Remove(w.tmpPath)
		return err
	}
	if err := os.Rename(w.tmpPath, w.destPath); err != nil {
		_ = os.Remove(w.tmpPath)
		return err
	}
	if info, err := os.Stat(w.destPath); err == nil {
		w.c.size.Add(info.Size())
		w.c.count.Add(1)
	}
	if w.meta != (EntryMeta{}) {
		_ = w.c.writeMetaFile(w.destPath+metaSuffix, w.meta)
	}
	return nil
}

func (w *fsWriter) Discard() {
	if w.closed {
		return
	}
	w.closed = true
	_ = w.file.Close()
	_ = os.Remove(w.tmpPath)
}

func (c *FsCache) GetMeta(ctx context.Context, key string) (EntryMeta, error) {
	if err := ctx.Err(); err != nil {
		return EntryMeta{}, err
	}
	p, err := c.path(key)
	if err != nil {
		return EntryMeta{}, err
	}
	return c.readMetaFile(p + metaSuffix)
}

func (c *FsCache) SetMeta(ctx context.Context, key string, meta EntryMeta) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := c.path(key)
	if err != nil {
		return err
	}
	return c.writeMetaFile(p+metaSuffix, meta)
}

func (c *FsCache) readMetaFile(metaPath string) (EntryMeta, error) {
	data, err := os.ReadFile(metaPath)
	if err != nil {
		if os.IsNotExist(err) {
			return EntryMeta{}, ErrNotFound
		}
		return EntryMeta{}, err
	}
	var m EntryMeta
	if err := json.Unmarshal(data, &m); err != nil {
		return EntryMeta{}, err
	}
	return m, nil
}

func (c *FsCache) writeMetaFile(metaPath string, meta EntryMeta) error {
	if err := os.MkdirAll(filepath.Dir(metaPath), 0755); err != nil {
		return err
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(metaPath), ".tmp-meta-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), metaPath); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

func (c *FsCache) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := c.path(key)
	if err != nil {
		return err
	}
	info, err := os.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			_ = os.Remove(p + metaSuffix)
			return nil
		}
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	c.size.Add(-info.Size())
	c.count.Add(-1)
	_ = os.Remove(p + metaSuffix)
	return nil
}

func (c *FsCache) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	clean := strings.Trim(filepath.ToSlash(prefix), "/")
	if strings.Contains(clean, "..") {
		return 0, fmt.Errorf("invalid prefix %q", prefix)
	}
	target := c.root
	if clean != "" {
		target = filepath.Join(c.root, filepath.FromSlash(clean))
	}
	var removed int
	if _, err := os.Stat(target); os.IsNotExist(err) {
		return 0, nil
	}
	_ = filepath.WalkDir(target, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasPrefix(name, ".tmp-") && filepath.Ext(name) != metaSuffix {
			if info, err := d.Info(); err == nil {
				c.size.Add(-info.Size())
				c.count.Add(-1)
			}
			removed++
		}
		return nil
	})
	if clean == "" {
		entries, err := os.ReadDir(c.root)
		if err != nil {
			return removed, err
		}
		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(c.root, e.Name())); err != nil {
				return removed, err
			}
		}
		c.size.Store(0)
		c.count.Store(0)
		return removed, nil
	}
	if err := os.RemoveAll(target); err != nil {
		return removed, err
	}
	return removed, nil
}

func (c *FsCache) sweepLoop() {
	defer close(c.doneCh)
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

func (c *FsCache) sweep() {
	var size, count int64
	var entries []sweepEntry
	var cutoff time.Time
	if c.options.TTL > 0 {
		cutoff = time.Now().Add(-c.options.TTL)
	}

	err := filepath.WalkDir(c.root, func(p string, d os.DirEntry, err error) error {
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
			if info, err := d.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
				_ = os.Remove(p)
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if filepath.Ext(name) == metaSuffix {
			if _, err := os.Stat(strings.TrimSuffix(p, metaSuffix)); os.IsNotExist(err) {
				_ = os.Remove(p)
			}
			return nil
		}
		if !cutoff.IsZero() && info.ModTime().Before(cutoff) {
			_ = os.Remove(p)
			_ = os.Remove(p + metaSuffix)
			return nil
		}
		size += info.Size()
		count++
		if c.options.MaxSize > 0 {
			entries = append(entries, sweepEntry{path: p, mtime: info.ModTime(), size: info.Size()})
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		log.Warn().Err(err).Str("cache_path", c.root).Msg("l1 cache sweep failed")
		return
	}

	if c.options.MaxSize > 0 && size > c.options.MaxSize {
		sort.Slice(entries, func(i, j int) bool { return entries[i].mtime.Before(entries[j].mtime) })
		for _, e := range entries {
			if size <= c.options.MaxSize {
				break
			}
			if err := os.Remove(e.path); err == nil {
				_ = os.Remove(e.path + metaSuffix)
				size -= e.size
				count--
			}
		}
	}
	c.size.Store(size)
	c.count.Store(count)
}

var _ Cache = (*FsCache)(nil)
