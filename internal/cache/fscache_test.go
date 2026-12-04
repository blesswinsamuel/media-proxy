package cache

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testCacheOptions(t *testing.T) (FsCacheOptions, string) {
	t.Helper()
	return FsCacheOptions{
		TTL:           50 * time.Millisecond,
		SweepInterval: 10 * time.Millisecond,
	}, t.TempDir()
}

func TestFsCachePutGetShardedPath(t *testing.T) {
	opts, dir := testCacheOptions(t)
	opts.TTL = 0
	c := NewFsCache(dir, opts).(*FsCache)
	defer c.Stop()

	key := Sha256Hash("test-key")
	data := []byte("hello world")
	if err := c.Put(key, data); err != nil {
		t.Fatalf("Put error: %v", err)
	}
	// sharded path: <dir>/<2-char prefix>/<key>
	shardPath := filepath.Join(dir, key[:2], key)
	if _, err := os.Stat(shardPath); err != nil {
		t.Fatalf("expected sharded file at %s: %v", shardPath, err)
	}
	got, err := c.Get(key)
	if err != nil {
		t.Fatalf("Get error: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("Get = %q, want %q", got, data)
	}
	if err := c.Delete(key); err != nil {
		t.Fatalf("Delete error: %v", err)
	}
	if exists, _ := c.Exists(key); exists {
		t.Error("entry still exists after Delete")
	}
}

func TestFsCacheTTLEviction(t *testing.T) {
	opts, dir := testCacheOptions(t)
	c := NewFsCache(dir, opts).(*FsCache)
	defer c.Stop()

	key := Sha256Hash("ttl-test")
	if err := c.Put(key, []byte("data")); err != nil {
		t.Fatalf("Put error: %v", err)
	}
	// backdate mtime beyond the TTL
	old := time.Now().Add(-2 * opts.TTL)
	os.Chtimes(c.path(key), old, old)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if exists, _ := c.Exists(key); !exists {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("entry not evicted after TTL")
}

func TestFsCacheTouchOnRead(t *testing.T) {
	opts, dir := testCacheOptions(t)
	opts.TTL = 0 // no TTL; just verify mtime bump
	c := NewFsCache(dir, opts).(*FsCache)
	defer c.Stop()

	key := Sha256Hash("touch-test")
	if err := c.Put(key, []byte("data")); err != nil {
		t.Fatalf("Put error: %v", err)
	}
	old := time.Now().Add(-time.Hour)
	os.Chtimes(c.path(key), old, old)
	if _, err := c.Get(key); err != nil {
		t.Fatalf("Get error: %v", err)
	}
	info, err := os.Stat(c.path(key))
	if err != nil {
		t.Fatalf("Stat error: %v", err)
	}
	if time.Since(info.ModTime()) > time.Minute {
		t.Errorf("mtime was not touched on read: %v", info.ModTime())
	}
}

func TestFsCacheMaxSizeEviction(t *testing.T) {
	dir := t.TempDir()
	opts := FsCacheOptions{TTL: 0, MaxSize: 2500, SweepInterval: 10 * time.Millisecond}
	c := NewFsCache(dir, opts).(*FsCache)
	defer c.Stop()

	big := make([]byte, 1000)
	rand.Read(big)

	// three entries, progressively older mtimes
	keys := []string{}
	for i, age := range []time.Duration{3 * time.Hour, 2 * time.Hour, 1 * time.Hour} {
		key := Sha256Hash(string(rune('a' + i)))
		keys = append(keys, key)
		if err := c.Put(key, big); err != nil {
			t.Fatalf("Put error: %v", err)
		}
		old := time.Now().Add(-age)
		os.Chtimes(c.path(key), old, old)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		// oldest entry should be evicted (3000-1000=2000 <= 2500), rest kept
		e1, _ := c.Exists(keys[0])
		e2, _ := c.Exists(keys[1])
		e3, _ := c.Exists(keys[2])
		if !e1 && e2 && e3 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	e1, _ := c.Exists(keys[0])
	e2, _ := c.Exists(keys[1])
	e3, _ := c.Exists(keys[2])
	t.Fatalf("size-budget eviction state wrong: e1=%v e2=%v e3=%v", e1, e2, e3)
}

func TestFsCacheMetaSidecar(t *testing.T) {
	opts, dir := testCacheOptions(t)
	opts.TTL = 0
	c := NewFsCache(dir, opts).(*FsCache)
	defer c.Stop()

	key := Sha256Hash("meta-test")
	if err := c.Put(key, []byte("data")); err != nil {
		t.Fatalf("Put error: %v", err)
	}
	if meta, _ := c.GetMeta(key); meta != nil {
		t.Errorf("expected no meta, got %q", meta)
	}
	if err := c.SetMeta(key, []byte(`{"etag":"abc"}`)); err != nil {
		t.Fatalf("SetMeta error: %v", err)
	}
	meta, err := c.GetMeta(key)
	if err != nil {
		t.Fatalf("GetMeta error: %v", err)
	}
	if string(meta) != `{"etag":"abc"}` {
		t.Errorf("GetMeta = %q", meta)
	}
	// deleting the entry removes the sidecar too
	if err := c.Delete(key); err != nil {
		t.Fatalf("Delete error: %v", err)
	}
	if meta, _ := c.GetMeta(key); meta != nil {
		t.Error("meta sidecar not removed on Delete")
	}
}

func TestFsCacheCounters(t *testing.T) {
	opts, dir := testCacheOptions(t)
	opts.TTL = 0
	c := NewFsCache(dir, opts).(*FsCache)
	defer c.Stop()

	if err := c.Put(Sha256Hash("a"), []byte("12345")); err != nil {
		t.Fatal(err)
	}
	if err := c.Put(Sha256Hash("b"), []byte("1234567890")); err != nil {
		t.Fatal(err)
	}
	if got := c.count.Load(); got != 2 {
		t.Errorf("count = %d, want 2", got)
	}
	if got := c.size.Load(); got != 15 {
		t.Errorf("size = %d, want 15", got)
	}
	c.Delete(Sha256Hash("a"))
	if got := c.count.Load(); got != 1 {
		t.Errorf("count after delete = %d, want 1", got)
	}
	if got := c.size.Load(); got != 10 {
		t.Errorf("size after delete = %d, want 10", got)
	}
}

func TestOriginalMetaRoundTrip(t *testing.T) {
	opts, dir := testCacheOptions(t)
	opts.TTL = 0
	c := NewFsCache(dir, opts).(*FsCache)
	defer c.Stop()

	key := Sha256Hash("original-meta-test")
	meta := OriginalMeta{ETag: `"v1"`, LastModified: "Wed, 01 Jan 2025 00:00:00 GMT", FreshUntil: 1234567890}
	if err := SetOriginalMeta(c, key, meta); err != nil {
		t.Fatalf("SetOriginalMeta error: %v", err)
	}
	got, err := GetOriginalMeta(c, key)
	if err != nil {
		t.Fatalf("GetOriginalMeta error: %v", err)
	}
	if got != meta {
		t.Errorf("GetOriginalMeta = %+v, want %+v", got, meta)
	}
}

func TestFsCacheGetPathAndDebouncedTouch(t *testing.T) {
	dir := t.TempDir()
	c := NewFsCache(dir, FsCacheOptions{
		TTL:           0,
		SweepInterval: time.Minute,
		TouchInterval: 10 * time.Minute,
	}).(*FsCache)
	defer c.Stop()

	key := Sha256Hash("debounced-touch")
	if p, err := c.GetPath("nonexistent"); err != nil || p != "" {
		t.Fatalf("GetPath(missing) = %q, %v, want '', nil", p, err)
	}
	if err := c.Put(key, []byte("payload")); err != nil {
		t.Fatal(err)
	}

	// Backdate by 1 minute (< TouchInterval 10m): read must NOT bump mtime.
	oneMinAgo := time.Now().Add(-1 * time.Minute).Truncate(time.Second)
	_ = os.Chtimes(c.path(key), oneMinAgo, oneMinAgo)
	p, err := c.GetPath(key)
	if err != nil || p != c.path(key) {
		t.Fatalf("GetPath = %q, %v", p, err)
	}
	info, _ := os.Stat(p)
	if info.ModTime().After(oneMinAgo.Add(5 * time.Second)) {
		t.Errorf("fresh entry mtime was touched prematurely: %v (was %v)", info.ModTime(), oneMinAgo)
	}

	// Backdate by 1 hour (> TouchInterval 10m): read MUST bump mtime.
	oneHourAgo := time.Now().Add(-time.Hour)
	_ = os.Chtimes(c.path(key), oneHourAgo, oneHourAgo)
	if _, err := c.GetPath(key); err != nil {
		t.Fatal(err)
	}
	info, _ = os.Stat(p)
	if time.Since(info.ModTime()) > time.Minute {
		t.Errorf("stale entry mtime was not touched: %v", info.ModTime())
	}
}

func TestFsCacheSetMetaDoesNotInflateCounters(t *testing.T) {
	opts, dir := testCacheOptions(t)
	opts.TTL = 0
	c := NewFsCache(dir, opts).(*FsCache)
	defer c.Stop()

	key := Sha256Hash("meta-counter-test")
	if err := c.Put(key, []byte("123456")); err != nil {
		t.Fatal(err)
	}
	if err := c.SetMeta(key, []byte(`{"etag":"v1"}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.SetMeta(key, []byte(`{"etag":"v2"}`)); err != nil {
		t.Fatal(err)
	}
	if got := c.count.Load(); got != 1 {
		t.Errorf("count = %d, want 1", got)
	}
	if got := c.size.Load(); got != 6 {
		t.Errorf("size = %d, want 6", got)
	}
}
