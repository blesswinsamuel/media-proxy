package origin

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/blesswinsamuel/media-proxy/internal/config"
	"github.com/blesswinsamuel/media-proxy/internal/request"
)

func TestIsBlockedIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"10.0.0.1",
		"172.16.5.4",
		"192.168.1.10",
		"169.254.169.254",
		"100.64.0.1",
		"0.0.0.0",
		"::1",
		"fe80::1",
		"fc00::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
	}
	for _, s := range blocked {
		ip := netip.MustParseAddr(s)
		if !IsBlockedIP(ip) {
			t.Errorf("expected %s to be blocked", s)
		}
	}

	allowed := []string{"1.1.1.1", "8.8.8.8", "93.184.216.34", "2606:4700:4700::1111"}
	for _, s := range allowed {
		ip := netip.MustParseAddr(s)
		if IsBlockedIP(ip) {
			t.Errorf("expected %s to be allowed", s)
		}
	}
}

func TestSSRF_BlocksLoopbackAndRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	l := NewHTTPLoader(HTTPLoaderConfig{
		AllowPrivateIPs: false,
		MaxSourceBytes:  1024,
	})
	_, err := l.FetchToWriter(context.Background(), srv.URL, OriginMeta{}, func() (io.WriteCloser, error) {
		return &bufWriteCloser{}, nil
	})
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked for loopback server, got %v", err)
	}
}

func TestHTTPLoader_AllowPrivateForTesting_AndLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/img.png":
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte("hello-img"))
		case "/huge":
			_, _ = w.Write(bytes.Repeat([]byte("a"), 200))
		case "/missing":
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	l := NewHTTPLoader(HTTPLoaderConfig{
		BaseURL:         srv.URL + "/",
		AllowPrivateIPs: true,
		MaxSourceBytes:  50,
	})

	buf := &bufWriteCloser{}
	meta, err := l.FetchToWriter(context.Background(), "img.png", OriginMeta{}, func() (io.WriteCloser, error) {
		return buf, nil
	})
	if err != nil {
		t.Fatalf("FetchToWriter failed: %v", err)
	}
	if buf.String() != "hello-img" || meta.ETag != `"v1"` {
		t.Fatalf("unexpected data/meta: %q %+v", buf.String(), meta)
	}

	// Conditional 304
	_, err = l.FetchToWriter(context.Background(), "img.png", OriginMeta{ETag: `"v1"`}, func() (io.WriteCloser, error) {
		t.Fatal("openWriter must not be called on 304")
		return nil, nil
	})
	if !errors.Is(err, ErrNotModified) {
		t.Fatalf("expected ErrNotModified, got %v", err)
	}

	// Too large
	_, err = l.FetchToWriter(context.Background(), "huge", OriginMeta{}, func() (io.WriteCloser, error) {
		return &bufWriteCloser{}, nil
	})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge, got %v", err)
	}

	// 404
	_, err = l.FetchToWriter(context.Background(), "missing", OriginMeta{}, func() (io.WriteCloser, error) {
		return &bufWriteCloser{}, nil
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestRegistry_TenantACLsAndFSLoader(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cat.txt"), []byte("meow"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Auth.AllowUnsafe = true
	cfg.Sources = map[string]config.SourceConfig{
		"private_fs": {
			Type:           "fs",
			AllowedTenants: []string{"acme"},
			Root:           dir,
		},
		"locked_fs": {
			Type:           "fs",
			AllowedTenants: nil, // fail-closed
			Root:           dir,
		},
	}
	reg, err := NewRegistry(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	// Authorized tenant succeeds
	l, key, err := reg.Resolve("acme", request.SourceRef{Kind: request.SourceNamed, SourceName: "private_fs", Path: "cat.txt"})
	if err != nil {
		t.Fatalf("expected resolve success, got %v", err)
	}
	buf := &bufWriteCloser{}
	if _, err := l.FetchToWriter(context.Background(), key, OriginMeta{}, func() (io.WriteCloser, error) { return buf, nil }); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "meow" {
		t.Fatalf("expected meow, got %q", buf.String())
	}

	// Unauthorized tenant blocked
	if _, _, err := reg.Resolve("other", request.SourceRef{Kind: request.SourceNamed, SourceName: "private_fs", Path: "cat.txt"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for other tenant, got %v", err)
	}

	// Empty allowed_tenants is fail-closed
	if _, _, err := reg.Resolve("acme", request.SourceRef{Kind: request.SourceNamed, SourceName: "locked_fs", Path: "cat.txt"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for empty allowed_tenants, got %v", err)
	}
}

type mockS3Client struct {
	etag string
	data []byte
}

func (m *mockS3Client) GetObject(ctx context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if aws.ToString(in.Key) == "missing" {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey", Message: "not found"}
	}
	if aws.ToString(in.IfNoneMatch) == m.etag {
		return nil, &smithy.GenericAPIError{Code: "NotModified", Message: "304"}
	}
	now := time.Unix(1700000000, 0).UTC()
	return &s3.GetObjectOutput{
		ETag:          aws.String(m.etag),
		LastModified:  &now,
		ContentType:   aws.String("image/png"),
		ContentLength: aws.Int64(int64(len(m.data))),
		Body:          io.NopCloser(bytes.NewReader(m.data)),
	}, nil
}

func TestS3Loader_Mock(t *testing.T) {
	l := NewS3LoaderWithClient("bkt", &mockS3Client{etag: `"e1"`, data: []byte("pngbytes")})
	buf := &bufWriteCloser{}
	meta, err := l.FetchToWriter(context.Background(), "img.png", OriginMeta{}, func() (io.WriteCloser, error) { return buf, nil })
	if err != nil {
		t.Fatal(err)
	}
	if buf.String() != "pngbytes" || meta.ETag != `"e1"` {
		t.Fatalf("unexpected s3 result: %q %+v", buf.String(), meta)
	}
	if _, err := l.FetchToWriter(context.Background(), "img.png", OriginMeta{ETag: `"e1"`}, func() (io.WriteCloser, error) {
		return &bufWriteCloser{}, nil
	}); !errors.Is(err, ErrNotModified) {
		t.Fatalf("expected ErrNotModified, got %v", err)
	}
	if _, err := l.FetchToWriter(context.Background(), "missing", OriginMeta{}, func() (io.WriteCloser, error) {
		return &bufWriteCloser{}, nil
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

type bufWriteCloser struct {
	bytes.Buffer
}

func (b *bufWriteCloser) Close() error { return nil }
