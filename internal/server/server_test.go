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

func TestServer_RoutesAndAdmin(t *testing.T) {
	imgBytes := makePNGBytes(200, 100, color.RGBA{R: 20, G: 120, B: 220, A: 255})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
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
	cfg.DynamicURLs.AllowPrivateIPs = true
	cfg.Cache.L1.Dir = t.TempDir()
	cfg.Cache.Revalidation.TTL = config.Duration{Duration: time.Hour}
	cfg.Sources = map[string]config.SourceConfig{
		"priv_fs": {Type: "fs", AllowedTenants: []string{"acme"}, Root: fsDir},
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

	b64Dyn := base64.RawURLEncoding.EncodeToString([]byte(upstream.URL + "/cat.png"))
	pTransform := signURL(t, master, cfg.Auth.Salt, "acme:v1", "w=100,f=webp/s/priv_fs/local.png")
	pForbidden := signURL(t, master, cfg.Auth.Salt, "other:v1", "w=100,f=webp/s/priv_fs/local.png")
	pMeta := signURL(t, master, cfg.Auth.Salt, "acme:v1", "meta/thumbhash,palette/u/"+b64Dyn)
	pRaw := signURL(t, master, cfg.Auth.Salt, "acme:v1", "raw/s/priv_fs/local.png")

	proxyTests := []struct {
		name       string
		path       string
		headers    http.Header
		wantStatus int
		wantXCache string
		checkBody  func(t *testing.T, body []byte)
	}{
		{name: "transform miss", path: pTransform, wantStatus: http.StatusOK, wantXCache: "MISS"},
		{name: "transform l1 hit", path: pTransform, wantStatus: http.StatusOK, wantXCache: "L1_HIT"},
		{name: "tenant acl forbidden", path: pForbidden, wantStatus: http.StatusForbidden},
		{
			name:       "dynamic meta miss",
			path:       pMeta,
			wantStatus: http.StatusOK,
			wantXCache: "MISS",
			checkBody: func(t *testing.T, body []byte) {
				var meta processor.MetadataResult
				if err := json.Unmarshal(body, &meta); err != nil {
					t.Fatal(err)
				}
				if meta.Width != 200 || meta.Height != 100 || meta.Thumbhash == "" || len(meta.Palette) == 0 {
					t.Fatalf("unexpected metadata: %+v", meta)
				}
			},
		},
		{name: "dynamic meta l1 mem hit", path: pMeta, wantStatus: http.StatusOK, wantXCache: "L1_MEM"},
		{
			name:       "raw range request",
			path:       pRaw,
			headers:    http.Header{"Range": []string{"bytes=0-15"}},
			wantStatus: http.StatusPartialContent,
			checkBody: func(t *testing.T, body []byte) {
				if len(body) != 16 {
					t.Fatalf("expected 16 bytes, got %d", len(body))
				}
			},
		},
	}

	for _, tc := range proxyTests {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, proxy.URL+tc.path, nil)
			for k, vs := range tc.headers {
				for _, v := range vs {
					req.Header.Add(k, v)
				}
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status=%d, want %d (%s)", resp.StatusCode, tc.wantStatus, body)
			}
			if tc.wantXCache != "" && resp.Header.Get("X-Cache") != tc.wantXCache {
				t.Fatalf("X-Cache=%q, want %q", resp.Header.Get("X-Cache"), tc.wantXCache)
			}
			if tc.checkBody != nil {
				tc.checkBody(t, body)
			}
		})
	}

	adminTests := []struct {
		name       string
		method     string
		path       string
		token      string
		body       string
		wantStatus int
	}{
		{name: "ready", method: http.MethodGet, path: "/ready", wantStatus: http.StatusOK},
		{name: "purge unauthorized", method: http.MethodPost, path: "/admin/v1/purge", body: `{"tenant":"acme"}`, wantStatus: http.StatusUnauthorized},
		{name: "purge authorized", method: http.MethodPost, path: "/admin/v1/purge", token: "adm-secret", body: `{"tenant":"acme"}`, wantStatus: http.StatusOK},
	}

	for _, tc := range adminTests {
		t.Run(tc.name, func(t *testing.T) {
			var bodyReader io.Reader
			if tc.body != "" {
				bodyReader = bytes.NewBufferString(tc.body)
			}
			req, _ := http.NewRequest(tc.method, admin.URL+tc.path, bodyReader)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status=%d, want %d", resp.StatusCode, tc.wantStatus)
			}
		})
	}

	// Verify purge cleared L1
	respAfterPurge, err := http.Get(proxy.URL + pTransform)
	if err != nil {
		t.Fatal(err)
	}
	_ = respAfterPurge.Body.Close()
	if respAfterPurge.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("expected MISS after purge, got %q", respAfterPurge.Header.Get("X-Cache"))
	}
}
