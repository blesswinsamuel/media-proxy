package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/auth"
	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/config"
	"github.com/blesswinsamuel/media-proxy/internal/processor"
	"github.com/davidbyttow/govips/v2/vips"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
)

func TestMain(m *testing.M) {
	vips.LoggingSettings(nil, vips.LogLevelWarning)
	vips.Startup(&vips.Config{ConcurrencyLevel: 2})
	code := m.Run()
	vips.Shutdown()
	os.Exit(code)
}

func makePNGBytes(w, h int, c color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func signURL(t *testing.T, master, salt, tenantKey, rest string) string {
	t.Helper()
	sec, err := auth.DeriveTenantSecret([]byte(master), salt, tenantKey)
	if err != nil {
		t.Fatal(err)
	}
	sig := auth.Sign(sec, tenantKey, rest)
	return "/" + tenantKey + "/" + sig + "/" + rest
}

func TestServer_TransformCacheACLAndAdmin(t *testing.T) {
	var upstreamHits atomic.Int32
	etag := `"v1"`
	imgBytes := makePNGBytes(200, 100, color.RGBA{R: 20, G: 120, B: 220, A: 255})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(imgBytes)
	}))
	defer upstream.Close()

	fsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fsDir, "local.png"), imgBytes, 0644); err != nil {
		t.Fatal(err)
	}

	master := "test-master-secret"
	cfg := config.DefaultConfig()
	cfg.Server.AdminToken = "adm-secret"
	cfg.Auth.MasterSecrets = []string{master}
	cfg.DynamicURLs.AllowPrivateIPs = true // only for httptest local origin
	cfg.Cache.L1.Dir = t.TempDir()
	cfg.Cache.Revalidation.TTL = config.Duration{Duration: time.Hour}
	cfg.Sources = map[string]config.SourceConfig{
		"priv_fs": {
			Type:           "fs",
			AllowedTenants: []string{"acme"},
			Root:           fsDir,
		},
		"shared_http": {
			Type:            "http",
			AllowedTenants:  []string{"*"},
			BaseURL:         upstream.URL + "/",
			AllowPrivateIPs: true,
		},
	}

	l1Orig, err := cache.NewFsCache(filepath.Join(cfg.Cache.L1.Dir, "orig"), cache.FsCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	l1Der, err := cache.NewFsCache(filepath.Join(cfg.Cache.L1.Dir, "derived"), cache.FsCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}

	srv, err := New(context.Background(), Options{
		ConfigStore:  config.NewStaticStore(cfg),
		OrigCache:    l1Orig,
		DerivedCache: cache.NewTieredCache(l1Der, nil),
		Logger:       zerolog.Nop(),
		Registry:     prometheus.NewRegistry(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	proxy := httptest.NewServer(srv.Handler())
	defer proxy.Close()
	admin := httptest.NewServer(srv.AdminHandler())
	defer admin.Close()

	// 1. Named FS source allowed for acme:v1 -> MISS then L1_HIT
	p1 := signURL(t, master, cfg.Auth.Salt, "acme:v1", "w=100,f=webp/s/priv_fs/local.png")
	resp, err := http.Get(proxy.URL + p1)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-Cache") != "MISS" || resp.Header.Get("Server-Timing") == "" {
		t.Fatalf("unexpected first response: status=%d x-cache=%q timing=%q", resp.StatusCode, resp.Header.Get("X-Cache"), resp.Header.Get("Server-Timing"))
	}

	resp2, err := http.Get(proxy.URL + p1)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 200 || resp2.Header.Get("X-Cache") != "L1_HIT" {
		t.Fatalf("expected L1_HIT, got status=%d x-cache=%q", resp2.StatusCode, resp2.Header.Get("X-Cache"))
	}

	// 2. Tenant ACL blocks other:v1 from priv_fs even with a valid signature for other:v1
	pForbidden := signURL(t, master, cfg.Auth.Salt, "other:v1", "w=100,f=webp/s/priv_fs/local.png")
	respForb, err := http.Get(proxy.URL + pForbidden)
	if err != nil {
		t.Fatal(err)
	}
	_ = respForb.Body.Close()
	if respForb.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized tenant on priv_fs, got %d", respForb.StatusCode)
	}

	// 3. Dynamic URL (/u/{b64}) + Metadata (/meta/...)
	b64 := base64.RawURLEncoding.EncodeToString([]byte(upstream.URL + "/cat.png"))
	pDyn := signURL(t, master, cfg.Auth.Salt, "acme:v1", "meta/thumbhash,palette/u/"+b64)
	respMeta, err := http.Get(proxy.URL + pDyn)
	if err != nil {
		t.Fatal(err)
	}
	var meta processor.MetadataResult
	_ = json.NewDecoder(respMeta.Body).Decode(&meta)
	_ = respMeta.Body.Close()
	if respMeta.StatusCode != 200 || meta.Width != 200 || meta.Height != 100 || meta.Thumbhash == "" || len(meta.Palette) == 0 {
		t.Fatalf("unexpected metadata response: status=%d meta=%+v", respMeta.StatusCode, meta)
	}

	// Second metadata request hits L1_MEM
	respMeta2, err := http.Get(proxy.URL + pDyn)
	if err != nil {
		t.Fatal(err)
	}
	_ = respMeta2.Body.Close()
	if respMeta2.Header.Get("X-Cache") != "L1_MEM" {
		t.Fatalf("expected L1_MEM on second meta request, got %q", respMeta2.Header.Get("X-Cache"))
	}

	// 4. Raw Range request
	pRaw := signURL(t, master, cfg.Auth.Salt, "acme:v1", "raw/s/priv_fs/local.png")
	reqRange, _ := http.NewRequest("GET", proxy.URL+pRaw, nil)
	reqRange.Header.Set("Range", "bytes=0-15")
	respRange, err := http.DefaultClient.Do(reqRange)
	if err != nil {
		t.Fatal(err)
	}
	rangeBody, _ := io.ReadAll(respRange.Body)
	_ = respRange.Body.Close()
	if respRange.StatusCode != http.StatusPartialContent || len(rangeBody) != 16 {
		t.Fatalf("expected 206 with 16 bytes, got status=%d len=%d", respRange.StatusCode, len(rangeBody))
	}

	// 5. Admin purge & warm & ready
	rReady, err := http.Get(admin.URL + "/ready")
	if err != nil || rReady.StatusCode != 200 {
		t.Fatalf("expected /ready 200, got %v %v", rReady, err)
	}
	_ = rReady.Body.Close()

	// Unauthorized admin request fails
	rNoAuth, _ := http.Post(admin.URL+"/admin/v1/purge", "application/json", bytes.NewBufferString(`{"tenant":"acme"}`))
	_ = rNoAuth.Body.Close()
	if rNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on admin purge without token, got %d", rNoAuth.StatusCode)
	}

	// Authorized purge succeeds and clears L1
	reqPurge, _ := http.NewRequest("POST", admin.URL+"/admin/v1/purge", bytes.NewBufferString(`{"tenant":"acme"}`))
	reqPurge.Header.Set("Authorization", "Bearer adm-secret")
	rPurge, err := http.DefaultClient.Do(reqPurge)
	if err != nil || rPurge.StatusCode != 200 {
		t.Fatalf("purge failed: %v %v", rPurge, err)
	}
	_ = rPurge.Body.Close()

	respAfterPurge, _ := http.Get(proxy.URL + p1)
	_ = respAfterPurge.Body.Close()
	if respAfterPurge.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("expected MISS after purge, got %q", respAfterPurge.Header.Get("X-Cache"))
	}
}
