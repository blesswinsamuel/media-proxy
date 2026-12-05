package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/blesswinsamuel/media-proxy/internal/auth"
	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/config"
	"github.com/blesswinsamuel/media-proxy/internal/processor"
	"github.com/blesswinsamuel/media-proxy/internal/server"
	mediaproxy "github.com/blesswinsamuel/media-proxy/sdk/go"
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

func pngBytes(w, h int, c color.RGBA) []byte {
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

func jpegBytes(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: uint8(x * 255 / w), G: uint8(y * 255 / h), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, nil)
	return buf.Bytes()
}

type mockL2S3 struct {
	mu   sync.Mutex
	objs map[string]struct {
		data []byte
		ct   string
		meta map[string]string
	}
}

func newMockL2S3() *mockL2S3 {
	return &mockL2S3{
		objs: make(map[string]struct {
			data []byte
			ct   string
			meta map[string]string
		}),
	}
}

func (m *mockL2S3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objs[aws.ToString(in.Key)]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey", Message: "not found"}
	}
	return &s3.GetObjectOutput{
		Body:        io.NopCloser(bytes.NewReader(o.data)),
		ContentType: aws.String(o.ct),
		Metadata:    o.meta,
	}, nil
}

func (m *mockL2S3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	b, _ := io.ReadAll(in.Body)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[aws.ToString(in.Key)] = struct {
		data []byte
		ct   string
		meta map[string]string
	}{data: b, ct: aws.ToString(in.ContentType), meta: in.Metadata}
	return &s3.PutObjectOutput{}, nil
}

func (m *mockL2S3) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, aws.ToString(in.Key))
	return &s3.DeleteObjectOutput{}, nil
}

func (m *mockL2S3) DeleteObjects(_ context.Context, in *s3.DeleteObjectsInput, _ ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range in.Delete.Objects {
		delete(m.objs, aws.ToString(o.Key))
	}
	return &s3.DeleteObjectsOutput{}, nil
}

func (m *mockL2S3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pref := aws.ToString(in.Prefix)
	var out []types.Object
	for k := range m.objs {
		if strings.HasPrefix(k, pref) {
			kc := k
			out = append(out, types.Object{Key: &kc})
		}
	}
	return &s3.ListObjectsV2Output{Contents: out}, nil
}

func (m *mockL2S3) HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	return &s3.HeadBucketOutput{}, nil
}

func TestE2E_FullFlow(t *testing.T) {
	alphaPNG := pngBytes(300, 200, color.RGBA{R: 255, G: 0, B: 0, A: 128})
	opaqueJPG := jpegBytes(400, 300)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/alpha.png":
			w.Header().Set("ETag", `"alpha-1"`)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(alphaPNG)
		case "/photo.jpg":
			w.Header().Set("ETag", `"photo-1"`)
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(opaqueJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	fsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fsDir, "hero.jpg"), opaqueJPG, 0644); err != nil {
		t.Fatal(err)
	}
	wmFile := filepath.Join(t.TempDir(), "wm.png")
	if err := os.WriteFile(wmFile, pngBytes(40, 20, color.RGBA{R: 255, G: 255, B: 255, A: 200}), 0644); err != nil {
		t.Fatal(err)
	}
	fbFile := filepath.Join(t.TempDir(), "fallback.png")
	if err := os.WriteFile(fbFile, pngBytes(80, 80, color.RGBA{R: 120, G: 120, B: 120, A: 255}), 0644); err != nil {
		t.Fatal(err)
	}

	masterSecret := "e2e-master-secret"
	adminToken := "e2e-admin-token"
	cacheDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")

	writeCfg := func(revoked string) {
		yaml := `
server:
  admin_token: "` + adminToken + `"
  server_timing: true
auth:
  master_secrets:
    - "` + masterSecret + `"
  revoked: [` + revoked + `]
sources:
  uploads:
    type: fs
    allowed_tenants: ["acme"]
    root: "` + fsDir + `"
  cms:
    type: http
    allowed_tenants: ["*"]
    base_url: "` + upstream.URL + `/"
    allow_private_ips: true
    fallback_image: "` + fbFile + `"
watermarks:
  brand:
    allowed_tenants: ["acme"]
    file: "` + wmFile + `"
dynamic_urls:
  enabled: true
  allow_private_ips: true
processing:
  client_hints: true
  client_hints_width_step: 100
cache:
  l1:
    enabled: true
    dir: "` + cacheDir + `"
`
		if err := os.WriteFile(cfgPath, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg("")

	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	l1Orig, err := cache.NewFsCache(filepath.Join(cacheDir, "original"), cache.FsCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	l1Der, err := cache.NewFsCache(filepath.Join(cacheDir, "derived"), cache.FsCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	l2Mock := newMockL2S3()
	l2 := cache.NewS3CacheWithClient(config.L2CacheConfig{
		Bucket:            "cache",
		Prefix:            "cache",
		AsyncWriteWorkers: 2,
		AsyncWriteQueue:   32,
	}, l2Mock, nil)

	srv, err := server.New(context.Background(), server.Options{
		ConfigStore:  store,
		OrigCache:    l1Orig,
		DerivedCache: cache.NewTieredCache(l1Der, l2),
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

	acmeSec, _ := auth.DeriveTenantSecret([]byte(masterSecret), "media-proxy", "acme:v1")
	acmeEnc, _ := auth.DeriveTenantEncKey([]byte(masterSecret), "media-proxy", "acme:v1")
	acmeClient, _ := mediaproxy.NewClient(proxy.URL, "acme:v1", auth.FormatSecret(acmeSec))

	betaSec, _ := auth.DeriveTenantSecret([]byte(masterSecret), "media-proxy", "beta:v1")
	betaClient, _ := mediaproxy.NewClient(proxy.URL, "beta:v1", auth.FormatSecret(betaSec))

	uCover := acmeClient.TransformURL(mediaproxy.NamedSource("uploads", "hero.jpg"), "w=160,h=160,fit=cover,fp=0.2x0.8,f=webp")
	encSrc, _ := mediaproxy.EncryptedURL(auth.FormatSecret(acmeEnc), upstream.URL+"/photo.jpg")

	tests := []struct {
		name       string
		url        string
		headers    http.Header
		wantStatus int
		wantCT     string
		wantXCache string
		checkResp  func(t *testing.T, h http.Header, body []byte)
	}{
		{
			name:       "fs focal-point cover transform miss",
			url:        uCover,
			wantStatus: http.StatusOK,
			wantCT:     "image/webp",
			wantXCache: "MISS",
		},
		{
			name:       "opaque auto fallback to jpeg",
			url:        acmeClient.TransformURL(mediaproxy.NamedSource("cms", "photo.jpg"), "w=100,f=auto"),
			headers:    http.Header{"Accept": []string{"*/*"}},
			wantStatus: http.StatusOK,
			wantCT:     "image/jpeg",
		},
		{
			name:       "alpha auto fallback to png",
			url:        acmeClient.TransformURL(mediaproxy.NamedSource("cms", "alpha.png"), "w=100,f=auto"),
			headers:    http.Header{"Accept": []string{"*/*"}},
			wantStatus: http.StatusOK,
			wantCT:     "image/png",
		},
		{
			name:       "encrypted url with crop flip grayscale pad and max_bytes",
			url:        acmeClient.TransformURL(encSrc, "crop=0.5x0.5,flip=h,grayscale=true,pad=8,bg=ffffff,w=120,f=jpeg,max_bytes=8000,dl=true,fn=out.jpg"),
			wantStatus: http.StatusOK,
			wantCT:     "image/jpeg",
			checkResp: func(t *testing.T, h http.Header, body []byte) {
				if len(body) > 8000 {
					t.Fatalf("expected <= 8000 bytes, got %d", len(body))
				}
				if !strings.Contains(h.Get("Content-Disposition"), `attachment; filename="out.jpg"`) {
					t.Fatalf("unexpected Content-Disposition: %q", h.Get("Content-Disposition"))
				}
			},
		},
		{
			name:       "watermark allowed for acme",
			url:        acmeClient.TransformURL(mediaproxy.NamedSource("cms", "photo.jpg"), "w=160,wm=brand,wm_pos=tile,wm_opacity=0.4,f=webp"),
			wantStatus: http.StatusOK,
			wantCT:     "image/webp",
		},
		{
			name:       "watermark blocked for beta",
			url:        betaClient.TransformURL(mediaproxy.NamedSource("cms", "photo.jpg"), "w=160,wm=brand,f=webp"),
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "fallback image on 404",
			url:        acmeClient.TransformURL(mediaproxy.NamedSource("cms", "missing.jpg"), "w=64,f=png"),
			wantStatus: http.StatusOK,
			wantCT:     "image/png",
			wantXCache: "FALLBACK",
		},
		{
			name:       "client hints width bucketing",
			url:        acmeClient.TransformURL(mediaproxy.NamedSource("uploads", "hero.jpg"), "f=webp"),
			headers:    http.Header{"Sec-CH-Width": []string{"150"}, "Sec-CH-DPR": []string{"2"}},
			wantStatus: http.StatusOK,
			wantCT:     "image/webp",
			checkResp: func(t *testing.T, h http.Header, _ []byte) {
				if h.Get("Accept-CH") == "" {
					t.Fatal("expected Accept-CH header")
				}
			},
		},
		{
			name:       "dynamic url single-pass metadata",
			url:        acmeClient.MetaURL(mediaproxy.DynamicURL(upstream.URL+"/photo.jpg"), "thumbhash,blurhash,potatowebp,palette"),
			wantStatus: http.StatusOK,
			wantCT:     "application/json",
			checkResp: func(t *testing.T, _ http.Header, body []byte) {
				var mr processor.MetadataResult
				if err := json.Unmarshal(body, &mr); err != nil {
					t.Fatal(err)
				}
				if mr.Width != 400 || mr.Height != 300 || mr.Thumbhash == "" || mr.Blurhash == "" || mr.PotatoWebp == "" || len(mr.Palette) == 0 {
					t.Fatalf("unexpected metadata: %+v", mr)
				}
			},
		},
		{
			name:       "tenant acl blocks unauthorized tenant",
			url:        betaClient.TransformURL(mediaproxy.NamedSource("uploads", "hero.jpg"), "w=100"),
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "expired url rejected",
			url:        acmeClient.TransformURL(mediaproxy.NamedSource("uploads", "hero.jpg"), "w=100,exp=1000"),
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, tc.url, nil)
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
			if tc.wantCT != "" && resp.Header.Get("Content-Type") != tc.wantCT {
				t.Fatalf("Content-Type=%q, want %q", resp.Header.Get("Content-Type"), tc.wantCT)
			}
			if tc.wantXCache != "" && resp.Header.Get("X-Cache") != tc.wantXCache {
				t.Fatalf("X-Cache=%q, want %q", resp.Header.Get("X-Cache"), tc.wantXCache)
			}
			if tc.checkResp != nil {
				tc.checkResp(t, resp.Header, body)
			}
		})
	}

	// Verify L2 backfill after L1 clear
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		l2Mock.mu.Lock()
		n := len(l2Mock.objs)
		l2Mock.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, _ = l1Der.DeletePrefix(context.Background(), "acme/")
	rL2, err := http.Get(uCover)
	if err != nil {
		t.Fatal(err)
	}
	_ = rL2.Body.Close()
	if rL2.StatusCode != 200 || rL2.Header.Get("X-Cache") != "L2_HIT" {
		t.Fatalf("expected L2_HIT after clearing L1 derived, got status=%d xcache=%q", rL2.StatusCode, rL2.Header.Get("X-Cache"))
	}

	// Warm endpoint
	warmReq, _ := http.NewRequest("POST", admin.URL+"/admin/v1/warm", bytes.NewBufferString(`{"tenant_key":"acme:v1","source":"s/uploads/hero.jpg","ops":["w=64,f=webp"]}`))
	warmReq.Header.Set("Authorization", "Bearer "+adminToken)
	rWarm, err := http.DefaultClient.Do(warmReq)
	if err != nil || rWarm.StatusCode != http.StatusAccepted {
		t.Fatalf("warm failed: %v %v", rWarm, err)
	}
	_ = rWarm.Body.Close()

	// Live config reload revoking acme:v1
	writeCfg(`"acme:v1"`)
	relReq, _ := http.NewRequest("POST", admin.URL+"/admin/v1/reload", nil)
	relReq.Header.Set("Authorization", "Bearer "+adminToken)
	rRel, err := http.DefaultClient.Do(relReq)
	if err != nil || rRel.StatusCode != 200 {
		t.Fatalf("reload failed: %v %v", rRel, err)
	}
	_ = rRel.Body.Close()

	rRevoked, _ := http.Get(uCover)
	_ = rRevoked.Body.Close()
	if rRevoked.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 immediately after revoking acme:v1 via reload, got %d", rRevoked.StatusCode)
	}
}
