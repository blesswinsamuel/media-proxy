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
	tests := []struct {
		ip      string
		blocked bool
	}{
		{"127.0.0.1", true},
		{"10.0.0.1", true},
		{"172.16.5.4", true},
		{"192.168.1.10", true},
		{"169.254.169.254", true},
		{"100.64.0.1", true},
		{"0.0.0.0", true},
		{"::1", true},
		{"fe80::1", true},
		{"fc00::1", true},
		{"::ffff:127.0.0.1", true},
		{"::ffff:169.254.169.254", true},
		{"1.1.1.1", false},
		{"8.8.8.8", false},
		{"93.184.216.34", false},
		{"2606:4700:4700::1111", false},
	}
	for _, tc := range tests {
		t.Run(tc.ip, func(t *testing.T) {
			if got := IsBlockedIP(netip.MustParseAddr(tc.ip)); got != tc.blocked {
				t.Fatalf("IsBlockedIP(%s) = %v, want %v", tc.ip, got, tc.blocked)
			}
		})
	}
}

func TestSSRF_BlocksLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	l := NewHTTPLoader(HTTPLoaderConfig{AllowPrivateIPs: false, MaxSourceBytes: 1024})
	_, err := l.FetchToWriter(context.Background(), srv.URL, OriginMeta{}, func() (io.WriteCloser, error) {
		return &bufWriteCloser{}, nil
	})
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked for loopback server, got %v", err)
	}
}

func TestHTTPLoader_FetchToWriter(t *testing.T) {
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
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	l := NewHTTPLoader(HTTPLoaderConfig{
		BaseURL:         srv.URL + "/",
		AllowPrivateIPs: true,
		MaxSourceBytes:  50,
	})

	tests := []struct {
		name       string
		path       string
		validators OriginMeta
		wantBody   string
		wantETag   string
		wantErr    error
	}{
		{name: "200 ok", path: "img.png", wantBody: "hello-img", wantETag: `"v1"`},
		{name: "304 not modified", path: "img.png", validators: OriginMeta{ETag: `"v1"`}, wantErr: ErrNotModified},
		{name: "413 too large", path: "huge", wantErr: ErrTooLarge},
		{name: "404 not found", path: "missing", wantErr: ErrNotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf := &bufWriteCloser{}
			meta, err := l.FetchToWriter(context.Background(), tc.path, tc.validators, func() (io.WriteCloser, error) {
				if tc.wantErr == ErrNotModified {
					t.Fatal("openWriter must not be called on 304")
				}
				return buf, nil
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if buf.String() != tc.wantBody || meta.ETag != tc.wantETag {
				t.Fatalf("got body=%q etag=%q, want body=%q etag=%q", buf.String(), meta.ETag, tc.wantBody, tc.wantETag)
			}
		})
	}
}

func TestRegistry_ResolveAndFSLoader(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cat.txt"), []byte("meow"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Auth.AllowUnsafe = true
	cfg.Sources = map[string]config.SourceConfig{
		"private_fs": {Type: "fs", AllowedTenants: []string{"acme"}, Root: dir},
		"shared_fs":  {Type: "fs", AllowedTenants: []string{"*"}, Root: dir},
		"locked_fs":  {Type: "fs", AllowedTenants: nil, Root: dir},
	}
	reg, err := NewRegistry(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	tests := []struct {
		name    string
		tenant  string
		ref     request.SourceRef
		wantErr error
	}{
		{
			name:   "authorized tenant",
			tenant: "acme",
			ref:    request.SourceRef{Kind: request.SourceNamed, SourceName: "private_fs", Path: "cat.txt"},
		},
		{
			name:   "wildcard tenant",
			tenant: "other",
			ref:    request.SourceRef{Kind: request.SourceNamed, SourceName: "shared_fs", Path: "cat.txt"},
		},
		{
			name:    "unauthorized tenant",
			tenant:  "other",
			ref:     request.SourceRef{Kind: request.SourceNamed, SourceName: "private_fs", Path: "cat.txt"},
			wantErr: ErrForbidden,
		},
		{
			name:    "empty allowed_tenants fail-closed",
			tenant:  "acme",
			ref:     request.SourceRef{Kind: request.SourceNamed, SourceName: "locked_fs", Path: "cat.txt"},
			wantErr: ErrForbidden,
		},
		{
			name:    "unknown source",
			tenant:  "acme",
			ref:     request.SourceRef{Kind: request.SourceNamed, SourceName: "missing", Path: "cat.txt"},
			wantErr: ErrNotFound,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l, key, err := reg.Resolve(tc.tenant, tc.ref)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			buf := &bufWriteCloser{}
			if _, err := l.FetchToWriter(context.Background(), key, OriginMeta{}, func() (io.WriteCloser, error) { return buf, nil }); err != nil {
				t.Fatal(err)
			}
			if buf.String() != "meow" {
				t.Fatalf("expected meow, got %q", buf.String())
			}
		})
	}
}

type mockS3Client struct {
	etag string
	data []byte
}

func (m *mockS3Client) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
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
	tests := []struct {
		name       string
		key        string
		validators OriginMeta
		wantBody   string
		wantETag   string
		wantErr    error
	}{
		{name: "200 ok", key: "img.png", wantBody: "pngbytes", wantETag: `"e1"`},
		{name: "304 not modified", key: "img.png", validators: OriginMeta{ETag: `"e1"`}, wantErr: ErrNotModified},
		{name: "404 not found", key: "missing", wantErr: ErrNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf := &bufWriteCloser{}
			meta, err := l.FetchToWriter(context.Background(), tc.key, tc.validators, func() (io.WriteCloser, error) { return buf, nil })
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if buf.String() != tc.wantBody || meta.ETag != tc.wantETag {
				t.Fatalf("got body=%q etag=%q", buf.String(), meta.ETag)
			}
		})
	}
}

type bufWriteCloser struct{ bytes.Buffer }

func (b *bufWriteCloser) Close() error { return nil }
