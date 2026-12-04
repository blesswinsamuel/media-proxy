package server

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/loader"
	"github.com/blesswinsamuel/media-proxy/internal/mediaprocessor"
	"github.com/davidbyttow/govips/v2/vips"
)

var testVipsOnce sync.Once

func initTestVips() {
	testVipsOnce.Do(func() {
		vips.LoggingSettings(nil, vips.LogLevelWarning)
		vips.Startup(&vips.Config{
			ConcurrencyLevel: 1,
			MaxCacheFiles:    0,
			MaxCacheMem:      0,
			MaxCacheSize:     0,
		})
	})
}

func makeSamplePNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func newPerfTestServer(t *testing.T, upstreamHandler http.HandlerFunc, cfgMutate func(*ServerConfig), mpCfg mediaprocessor.MediaProcessorConfig) (*server, cache.Cache, cache.Cache, cache.Cache) {
	t.Helper()
	initTestVips()
	upstream := httptest.NewServer(upstreamHandler)
	t.Cleanup(upstream.Close)

	opts := cache.FsCacheOptions{SweepInterval: time.Minute}
	loaderCache := cache.NewFsCache(t.TempDir(), opts)
	metaCache := cache.NewFsCache(t.TempDir(), opts)
	resultCache := cache.NewFsCache(t.TempDir(), opts)
	t.Cleanup(func() {
		loaderCache.(*cache.FsCache).Stop()
		metaCache.(*cache.FsCache).Stop()
		resultCache.(*cache.FsCache).Stop()
	})

	cfg := ServerConfig{
		EnableUnsafe:         true,
		Concurrency:          4,
		RevalidationTTL:      time.Hour,
		MetadataMemCacheSize: 4 * 1024 * 1024,
	}
	if cfgMutate != nil {
		cfgMutate(&cfg)
	}

	s := NewServer(cfg, mediaprocessor.NewMediaProcessor(mpCfg), loader.NewHTTPLoader(upstream.URL+"/"), loaderCache, metaCache, resultCache)
	t.Cleanup(s.Stop)
	return s, loaderCache, metaCache, resultCache
}

func TestCacheHitBypassesProcessingSemaphore(t *testing.T) {
	pngBytes := makeSamplePNG(100, 100)
	s, _, _, _ := newPerfTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngBytes)
	}, nil, mediaprocessor.MediaProcessorConfig{})

	// Warm the result cache
	req1 := httptest.NewRequest(http.MethodGet, "/sig/media/photo.png?resize.width=50&outputFormat=webp", nil)
	rec1 := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("warmup status = %d: %s", rec1.Code, rec1.Body.String())
	}

	// Exhaust the entire processing semaphore budget
	if err := s.processSem.Acquire(context.Background(), s.processBudget); err != nil {
		t.Fatal(err)
	}
	defer s.processSem.Release(s.processBudget)

	// Cached request must complete immediately without acquiring processSem
	done := make(chan int, 1)
	go func() {
		req2 := httptest.NewRequest(http.MethodGet, "/sig/media/photo.png?resize.width=50&outputFormat=webp", nil)
		rec2 := httptest.NewRecorder()
		s.srv.Handler.ServeHTTP(rec2, req2)
		done <- rec2.Code
	}()

	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("cached hit status = %d, want 200", code)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("cache hit blocked on saturated processing semaphore")
	}
}

func TestSingleflightCoalescesConcurrentMisses(t *testing.T) {
	pngBytes := makeSamplePNG(120, 80)
	var upstreamHits atomic.Int64
	s, _, _, _ := newPerfTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngBytes)
	}, nil, mediaprocessor.MediaProcessorConfig{})

	const n = 10
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/sig/media/coalesce.png?resize.width=60&outputFormat=webp", nil)
			rec := httptest.NewRecorder()
			s.srv.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("status = %d: %s", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()

	if got := upstreamHits.Load(); got != 1 {
		t.Errorf("upstream hits = %d, want 1 (singleflight should coalesce)", got)
	}
}

func TestWeightedAdmissionControlAndCancellation(t *testing.T) {
	s, _, _, _ := newPerfTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}, func(c *ServerConfig) {
		c.Concurrency = 1 // processBudget = 2
	}, mediaprocessor.MediaProcessorConfig{})

	if w := s.transformWeight("doc.pdf", &mediaprocessor.TransformOptions{OutputFormat: "png"}); w != 4 {
		t.Errorf("PDF weight = %d, want 4", w)
	}
	if w := s.transformWeight("img.jpg", &mediaprocessor.TransformOptions{OutputFormat: "avif"}); w != 4 {
		t.Errorf("AVIF weight = %d, want 4", w)
	}
	if w := s.transformWeight("img.jpg", &mediaprocessor.TransformOptions{OutputFormat: "png", Resize: &mediaprocessor.TransformOptionsResize{Width: 200}}); w != 2 {
		t.Errorf("PNG weight = %d, want 2", w)
	}
	if w := s.transformWeight("img.jpg", &mediaprocessor.TransformOptions{OutputFormat: "webp", Resize: &mediaprocessor.TransformOptionsResize{Width: 400}}); w != 1 {
		t.Errorf("small WebP weight = %d, want 1", w)
	}

	// Weight > processBudget (4 > 2) must clamp to processBudget instead of deadlocking
	release, err := s.acquireProcessSlot(context.Background(), 4)
	if err != nil {
		t.Fatalf("acquire clamped slot failed: %v", err)
	}
	release()

	// Cancelled context must fail immediately without blocking
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.acquireProcessSlot(ctx, 1); err == nil {
		t.Error("expected error on cancelled context")
	}
}

func TestAsyncAvifFastFirstWebp(t *testing.T) {
	pngBytes := makeSamplePNG(100, 100)
	s, _, _, resultCache := newPerfTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngBytes)
	}, func(c *ServerConfig) {
		c.AsyncAvif = true
	}, mediaprocessor.MediaProcessorConfig{AvifEffort: 0, AvifQuality: 70})

	// Cold miss with Accept: image/avif,image/webp returns WebP fast with short max-age
	req1 := httptest.NewRequest(http.MethodGet, "/sig/media/hero.png?resize.width=50", nil)
	req1.Header.Set("Accept", "image/avif,image/webp")
	rec1 := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first request status = %d: %s", rec1.Code, rec1.Body.String())
	}
	if ct := rec1.Header().Get("Content-Type"); ct != "image/webp" {
		t.Errorf("first Content-Type = %q, want image/webp", ct)
	}
	if cc := rec1.Header().Get("Cache-Control"); cc != "public, max-age=60" {
		t.Errorf("first Cache-Control = %q, want public, max-age=60", cc)
	}
	if vary := rec1.Header().Get("Vary"); vary != "Accept" {
		t.Errorf("Vary = %q, want Accept", vary)
	}

	// Wait for background AVIF job to populate the cache
	avifKey := cache.Sha256Hash("v2:hero.png?" + (&mediaprocessor.TransformOptions{
		Resize:       &mediaprocessor.TransformOptionsResize{Width: 50},
		OutputFormat: "avif",
	}).String())
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok, _ := resultCache.Exists(avifKey); ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if ok, _ := resultCache.Exists(avifKey); !ok {
		t.Fatal("background AVIF job did not populate resultCache in time")
	}

	// Second request gets the cached AVIF variant with immutable caching
	req2 := httptest.NewRequest(http.MethodGet, "/sig/media/hero.png?resize.width=50", nil)
	req2.Header.Set("Accept", "image/avif,image/webp")
	rec2 := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second request status = %d", rec2.Code)
	}
	if ct := rec2.Header().Get("Content-Type"); ct != "image/avif" {
		t.Errorf("second Content-Type = %q, want image/avif", ct)
	}
	if cc := rec2.Header().Get("Cache-Control"); cc != immutableCacheControl {
		t.Errorf("second Cache-Control = %q, want %q", cc, immutableCacheControl)
	}
}

func TestMetadataMemLRUHit(t *testing.T) {
	pngBytes := makeSamplePNG(80, 60)
	var upstreamHits atomic.Int64
	s, _, metaCache, _ := newPerfTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngBytes)
	}, nil, mediaprocessor.MediaProcessorConfig{})

	req1 := httptest.NewRequest(http.MethodGet, "/sig/metadata/pic.png", nil)
	rec1 := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("metadata status = %d: %s", rec1.Code, rec1.Body.String())
	}
	var m mediaprocessor.MetadataResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &m); err != nil || m.Width != 80 || m.Height != 60 {
		t.Fatalf("unexpected metadata: %+v (err=%v)", m, err)
	}

	// Delete disk cache entry; MemLRU must still serve the second request!
	metaKeyHashed := cache.Sha256Hash("pic.png?" + (&mediaprocessor.MetadataOptions{}).String())
	_ = metaCache.Delete(metaKeyHashed)

	req2 := httptest.NewRequest(http.MethodGet, "/sig/metadata/pic.png", nil)
	rec2 := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("MemLRU hit status = %d", rec2.Code)
	}
	if upstreamHits.Load() != 1 {
		t.Errorf("upstream hits = %d, want 1", upstreamHits.Load())
	}
}

func TestPixelLimitReturns422(t *testing.T) {
	pngBytes := makeSamplePNG(100, 100) // 10,000 pixels
	s, _, _, _ := newPerfTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngBytes)
	}, nil, mediaprocessor.MediaProcessorConfig{MaxInputPixels: 1000})

	req := httptest.NewRequest(http.MethodGet, "/sig/media/huge.png?outputFormat=webp", nil)
	rec := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want %d (422)", rec.Code, http.StatusUnprocessableEntity)
	}
}
