package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/loader"

	"github.com/go-chi/chi/v5"
)

const testETag = `"v1"`

// newTestUpstream returns an origin server serving static content with an
// ETag, plus a request counter.
func newTestUpstream(t *testing.T, content []byte) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var requests atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("If-None-Match") == testETag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", testETag)
		w.Write(content)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &requests
}

func newTestOriginals(t *testing.T, upstream *httptest.Server) (cache.Cache, loader.Loader) {
	t.Helper()
	return cache.NewFsCache(t.TempDir(), cache.FsCacheOptions{SweepInterval: time.Minute}),
		loader.NewHTTPLoader(upstream.URL + "/")
}

// chiRouter builds a router with the transform route, bypassing signature
// validation for direct handler tests.
func chiRouter(t *testing.T, s *server) http.Handler {
	t.Helper()
	s.config.EnableUnsafe = true
	mux := chi.NewRouter()
	mux.HandleFunc("/{signature}/media/*", s.handleTransformRequest)
	return mux
}

func TestGetOriginalImageRevalidation(t *testing.T) {
	content := []byte("original-bytes")
	upstream, requests := newTestUpstream(t, content)
	loaderCache, l := newTestOriginals(t, upstream)
	s := &server{
		loader:      l,
		loaderCache: loaderCache,
		config:      ServerConfig{RevalidationTTL: time.Hour},
	}

	ctx := context.Background()

	// first call: fetch from upstream
	got, err := s.getOriginalImage(ctx, "/img.jpg")
	if err != nil {
		t.Fatalf("getOriginalImage error: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("got %q, want %q", got, content)
	}
	if requests.Load() != 1 {
		t.Fatalf("upstream requests = %d, want 1", requests.Load())
	}

	// second call within freshness window: served from cache, no upstream call
	got, err = s.getOriginalImage(ctx, "/img.jpg")
	if err != nil {
		t.Fatalf("getOriginalImage error: %v", err)
	}
	if requests.Load() != 1 {
		t.Errorf("unexpected upstream request on fresh cache hit: %d", requests.Load())
	}

	// expire freshness: revalidation gets a 304, cache stays
	key := cache.Sha256Hash("/img.jpg")
	meta, err := cache.GetOriginalMeta(loaderCache.(cache.MetaCache), key)
	if err != nil {
		t.Fatalf("GetOriginalMeta error: %v", err)
	}
	meta.FreshUntil = time.Now().Add(-time.Minute).Unix()
	if err := cache.SetOriginalMeta(loaderCache.(cache.MetaCache), key, meta); err != nil {
		t.Fatalf("SetOriginalMeta error: %v", err)
	}
	got, err = s.getOriginalImage(ctx, "/img.jpg")
	if err != nil {
		t.Fatalf("getOriginalImage error: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("got %q, want %q after 304", got, content)
	}
	if requests.Load() != 2 {
		t.Errorf("upstream requests = %d, want 2 (one conditional GET)", requests.Load())
	}
	meta, err = cache.GetOriginalMeta(loaderCache.(cache.MetaCache), key)
	if err != nil {
		t.Fatalf("GetOriginalMeta error: %v", err)
	}
	if meta.FreshUntil <= time.Now().Unix() {
		t.Error("freshness was not refreshed after 304")
	}
}

func TestGetOriginalImageRevalidationModified(t *testing.T) {
	var content atomic.Value
	content.Store([]byte("version-1"))
	var requests atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		current := content.Load().([]byte)
		etag := fmt.Sprintf(`"v%d"`, requests.Load())
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Write(current)
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	loaderCache, l := newTestOriginals(t, upstream)
	s := &server{
		loader:      l,
		loaderCache: loaderCache,
		config:      ServerConfig{RevalidationTTL: time.Hour},
	}
	ctx := context.Background()

	if _, err := s.getOriginalImage(ctx, "/img.jpg"); err != nil {
		t.Fatalf("getOriginalImage error: %v", err)
	}

	// expire freshness and change the upstream content
	key := cache.Sha256Hash("/img.jpg")
	meta, _ := cache.GetOriginalMeta(loaderCache.(cache.MetaCache), key)
	meta.FreshUntil = time.Now().Add(-time.Minute).Unix()
	cache.SetOriginalMeta(loaderCache.(cache.MetaCache), key, meta)
	content.Store([]byte("version-2"))

	got, err := s.getOriginalImage(ctx, "/img.jpg")
	if err != nil {
		t.Fatalf("getOriginalImage error: %v", err)
	}
	if !bytes.Equal(got, []byte("version-2")) {
		t.Errorf("got %q, want %q after upstream change", got, "version-2")
	}
}

func TestGetOriginalImageStaleOnError(t *testing.T) {
	content := []byte("original-bytes")
	upstream, _ := newTestUpstream(t, content)
	loaderCache, l := newTestOriginals(t, upstream)
	s := &server{
		loader:      l,
		loaderCache: loaderCache,
		config:      ServerConfig{RevalidationTTL: time.Hour},
	}
	ctx := context.Background()

	if _, err := s.getOriginalImage(ctx, "/img.jpg"); err != nil {
		t.Fatalf("getOriginalImage error: %v", err)
	}

	// expire freshness, then take the upstream down
	key := cache.Sha256Hash("/img.jpg")
	meta, _ := cache.GetOriginalMeta(loaderCache.(cache.MetaCache), key)
	meta.FreshUntil = time.Now().Add(-time.Minute).Unix()
	cache.SetOriginalMeta(loaderCache.(cache.MetaCache), key, meta)
	upstream.Close()

	got, err := s.getOriginalImage(ctx, "/img.jpg")
	if err != nil {
		t.Fatalf("expected stale entry to be served, got error: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("got %q, want stale %q", got, content)
	}
}

func TestGetOriginalImageNoRevalidationWhenDisabled(t *testing.T) {
	content := []byte("original-bytes")
	upstream, requests := newTestUpstream(t, content)
	loaderCache, l := newTestOriginals(t, upstream)
	s := &server{
		loader:      l,
		loaderCache: loaderCache,
		config:      ServerConfig{RevalidationTTL: 0},
	}
	ctx := context.Background()

	if _, err := s.getOriginalImage(ctx, "/img.jpg"); err != nil {
		t.Fatalf("getOriginalImage error: %v", err)
	}
	if _, err := s.getOriginalImage(ctx, "/img.jpg"); err != nil {
		t.Fatalf("getOriginalImage error: %v", err)
	}
	if requests.Load() != 1 {
		t.Errorf("upstream requests = %d, want 1 when revalidation disabled", requests.Load())
	}
}

func TestServeRawRangeRequest(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789"), 100) // 1000 bytes
	upstream, requests := newTestUpstream(t, content)
	loaderCache, l := newTestOriginals(t, upstream)
	s := &server{
		loader:      l,
		loaderCache: loaderCache,
		config:      ServerConfig{RevalidationTTL: time.Hour},
	}
	r := chiRouter(t, s)

	// first request: cache miss, streams and caches the original
	req := httptest.NewRequest(http.MethodGet, "/sig/media/img.jpg?raw=true", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("initial request status = %d, body: %s", rec.Code, rec.Body.String())
	}
	if requests.Load() != 1 {
		t.Fatalf("upstream requests = %d, want 1", requests.Load())
	}

	// second request with Range: served from cache with 206
	req2 := httptest.NewRequest(http.MethodGet, "/sig/media/img.jpg?raw=true", nil)
	req2.Header.Set("Range", "bytes=5-9")
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusPartialContent {
		t.Errorf("status = %d, want %d. body: %s", rec2.Code, http.StatusPartialContent, rec2.Body.String())
	}
	if got := rec2.Body.Len(); got != 5 {
		t.Errorf("body length = %d, want 5", got)
	}
	if !bytes.Equal(rec2.Body.Bytes(), content[5:10]) {
		t.Error("unexpected range content")
	}
	if requests.Load() != 1 {
		t.Errorf("range request should be served from cache, upstream requests = %d", requests.Load())
	}
}

func TestGetOriginalImageStaleWhileRevalidate(t *testing.T) {
	var content atomic.Value
	content.Store([]byte("version-1"))
	var requests atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if n > 1 {
			// Slow down background revalidation slightly so we prove the caller didn't wait.
			time.Sleep(30 * time.Millisecond)
		}
		w.Header().Set("ETag", fmt.Sprintf(`"v%d"`, n))
		w.Write(content.Load().([]byte))
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	loaderCache, l := newTestOriginals(t, upstream)
	t.Cleanup(func() { loaderCache.(*cache.FsCache).Stop() })

	s := &server{
		loader:      l,
		loaderCache: loaderCache,
		config: ServerConfig{
			RevalidationTTL:      time.Hour,
			StaleWhileRevalidate: true,
		},
	}
	ctx := context.Background()

	got, err := s.getOriginalImage(ctx, "/swr.jpg")
	if err != nil {
		t.Fatalf("initial getOriginalImage error: %v", err)
	}
	if !bytes.Equal(got, []byte("version-1")) {
		t.Fatalf("got %q, want version-1", got)
	}

	// Expire freshness and change upstream payload
	key := cache.Sha256Hash("/swr.jpg")
	meta, _ := cache.GetOriginalMeta(loaderCache.(cache.MetaCache), key)
	meta.FreshUntil = time.Now().Add(-time.Minute).Unix()
	_ = cache.SetOriginalMeta(loaderCache.(cache.MetaCache), key, meta)
	content.Store([]byte("version-2"))

	// Immediate call must return stale entry without waiting for slow upstream
	start := time.Now()
	got, err = s.getOriginalImage(ctx, "/swr.jpg")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("SWR getOriginalImage error: %v", err)
	}
	if !bytes.Equal(got, []byte("version-1")) {
		t.Errorf("expected stale version-1 immediately, got %q", got)
	}
	if elapsed > 25*time.Millisecond {
		t.Errorf("SWR call blocked for %v; expected immediate stale return", elapsed)
	}

	// Wait for background revalidation to replace cached file
	s.bgWg.Wait()
	got, err = s.getOriginalImage(ctx, "/swr.jpg")
	if err != nil {
		t.Fatalf("post-SWR getOriginalImage error: %v", err)
	}
	if !bytes.Equal(got, []byte("version-2")) {
		t.Errorf("expected updated version-2 after background SWR, got %q", got)
	}
}
