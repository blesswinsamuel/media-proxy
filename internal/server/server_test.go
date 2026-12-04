package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/blesswinsamuel/media-proxy/internal/mediaprocessor"
)

func TestContentTypeForFormat(t *testing.T) {
	tests := []struct {
		format string
		want   string
	}{
		{"jpeg", "image/jpeg"},
		{"png", "image/png"},
		{"avif", "image/avif"},
		{"webp", "image/webp"},
		{"apng", "image/apng"},
		{"unknown", "application/octet-stream"},
	}
	for _, tt := range tests {
		if got := contentTypeForFormat(tt.format); got != tt.want {
			t.Errorf("contentTypeForFormat(%q) = %q, want %q", tt.format, got, tt.want)
		}
	}
}

func TestNegotiateFormat(t *testing.T) {
	tests := []struct {
		name         string
		accept       string
		wantFormat   string
		wantAcceptsW bool
	}{
		{"empty", "", "", false},
		{"avif and webp", "image/avif,image/webp,image/png,*/*;q=0.8", "avif", true},
		{"q-weighted prefers webp", "image/avif;q=0.5, image/webp;q=0.9, image/png;q=0.7", "webp", true},
		{"q=0 excluded", "image/avif;q=0, image/webp;q=0.8", "webp", true},
		{"jpeg only", "image/jpeg", "jpeg", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotF, gotW := negotiateFormat(tt.accept)
			if gotF != tt.wantFormat || gotW != tt.wantAcceptsW {
				t.Errorf("negotiateFormat(%q) = (%q, %v), want (%q, %v)", tt.accept, gotF, gotW, tt.wantFormat, tt.wantAcceptsW)
			}
		})
	}
}

func computeSignature(secret, path string) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(path))
	return base64.URLEncoding.EncodeToString(h.Sum(nil))
}

func TestServeCachedFile(t *testing.T) {
	payload := []byte("RIFF\x00\x00\x00\x00WEBPVP8X thumbnail")
	path := filepath.Join(t.TempDir(), "result")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatalf("seed cached result: %v", err)
	}

	tests := []struct {
		name        string
		rangeHeader string
		ifNoneMatch string
		varyAccept  bool
		wantCode    int
		wantBody    []byte
	}{
		{"serves raw payload with ETag and Vary", "", "", true, http.StatusOK, payload},
		{"ranges over raw payload", "bytes=0-3", "", false, http.StatusPartialContent, payload[:4]},
		{"returns 304 on matching If-None-Match", "", `"abc123"`, false, http.StatusNotModified, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, err := os.Open(path)
			if err != nil {
				t.Fatalf("open cached result: %v", err)
			}
			req := httptest.NewRequest(http.MethodGet, "/img", nil)
			if tt.rangeHeader != "" {
				req.Header.Set("Range", tt.rangeHeader)
			}
			if tt.ifNoneMatch != "" {
				req.Header.Set("If-None-Match", tt.ifNoneMatch)
			}
			rec := httptest.NewRecorder()
			if !serveCachedFile(rec, req, file, "image/webp", "abc123", immutableCacheControl, tt.varyAccept) {
				t.Fatal("serveCachedFile reported the entry unreadable")
			}
			if rec.Code != tt.wantCode {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantCode)
			}
			if tt.wantCode != http.StatusNotModified {
				if got := rec.Header().Get("Content-Type"); got != "image/webp" {
					t.Errorf("Content-Type = %q, want image/webp", got)
				}
			}
			if got := rec.Header().Get("ETag"); got != `"abc123"` {
				t.Errorf("ETag = %q, want %q", got, `"abc123"`)
			}
			if tt.varyAccept && rec.Header().Get("Vary") != "Accept" {
				t.Errorf("Vary = %q, want Accept", rec.Header().Get("Vary"))
			}
			if got := rec.Body.Bytes(); !bytes.Equal(got, tt.wantBody) {
				t.Errorf("body = %q, want %q", got, tt.wantBody)
			}
		})
	}
}

func TestStatusWriterUnwrapAndReadFrom(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: rec, statusCode: http.StatusOK}
	if sw.Unwrap() != rec {
		t.Fatal("Unwrap did not return underlying ResponseWriter")
	}
	n, err := io.Copy(sw, strings.NewReader("streamed-body"))
	if err != nil || n != int64(len("streamed-body")) {
		t.Fatalf("Copy via statusWriter = %d, %v", n, err)
	}
	if rec.Body.String() != "streamed-body" {
		t.Errorf("body = %q, want streamed-body", rec.Body.String())
	}
}

func TestValidateSignature(t *testing.T) {
	const secret = "test-secret"
	s := &server{config: ServerConfig{Secret: secret}}

	tests := []struct {
		name      string
		signature string
		path      string
		want      bool
	}{
		{
			name:      "valid signature",
			signature: computeSignature(secret, "media/path/to/image.jpg"),
			path:      "media/path/to/image.jpg",
			want:      true,
		},
		{
			name:      "wrong signature",
			signature: "invalidsignature==",
			path:      "media/path/to/image.jpg",
			want:      false,
		},
		{
			name:      "empty signature",
			signature: "",
			path:      "media/path/to/image.jpg",
			want:      false,
		},
		{
			name:      "tampered path",
			signature: computeSignature(secret, "media/path/to/image.jpg"),
			path:      "media/different/image.jpg",
			want:      false,
		},
		{
			name:      "empty path with matching signature",
			signature: computeSignature(secret, ""),
			path:      "",
			want:      true,
		},
		{
			name:      "signature computed with different secret",
			signature: computeSignature("other-secret", "media/path/to/image.jpg"),
			path:      "media/path/to/image.jpg",
			want:      false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := s.validateSignature(tt.signature, tt.path)
			if got != tt.want {
				t.Errorf("validateSignature(%q, %q) = %v, want %v", tt.signature, tt.path, got, tt.want)
			}
		})
	}
}

func TestParseTransformQuery(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		want    *mediaprocessor.TransformOptions
		wantErr bool
	}{
		{
			name:  "empty query",
			query: "",
			want:  &mediaprocessor.TransformOptions{},
		},
		{
			name:  "output format",
			query: "outputFormat=webp",
			want:  &mediaprocessor.TransformOptions{OutputFormat: "webp"},
		},
		{
			name:  "raw mode",
			query: "raw=true",
			want:  &mediaprocessor.TransformOptions{Raw: true},
		},
		{
			name:  "resize width and height",
			query: "resize.width=800&resize.height=600",
			want: &mediaprocessor.TransformOptions{
				Resize: &mediaprocessor.TransformOptionsResize{Width: 800, Height: 600},
			},
		},
		{
			name:  "resize with crop and size hint",
			query: "resize.width=100&resize.crop=attention&resize.size=down",
			want: &mediaprocessor.TransformOptions{
				Resize: &mediaprocessor.TransformOptionsResize{Width: 100, Crop: "attention", Size: "down"},
			},
		},
		{
			name:  "read dpi and page",
			query: "read.dpi=150&read.page=3",
			want: &mediaprocessor.TransformOptions{
				Read: mediaprocessor.ReadOptions{Dpi: 150, Page: 3},
			},
		},
		{
			name:    "invalid width value",
			query:   "resize.width=notanumber",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, err := url.ParseQuery(tt.query)
			if err != nil {
				t.Fatalf("url.ParseQuery(%q) error: %v", tt.query, err)
			}
			got, err := parseTransformQuery(values)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseTransformQuery(%q) error = %v, wantErr %v", tt.query, err, tt.wantErr)
				return
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseTransformQuery(%q) = %+v, want %+v", tt.query, got, tt.want)
			}
		})
	}
}

func TestParseMetadataQuery(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		want    *mediaprocessor.MetadataOptions
		wantErr bool
	}{
		{
			name:  "empty query",
			query: "",
			want:  &mediaprocessor.MetadataOptions{},
		},
		{
			name:  "thumbhash enabled",
			query: "thumbhash=true",
			want:  &mediaprocessor.MetadataOptions{ThumbHash: true},
		},
		{
			name:  "blurhash enabled",
			query: "blurhash=true",
			want:  &mediaprocessor.MetadataOptions{BlurHash: true},
		},
		{
			name:  "potatowebp enabled",
			query: "potatowebp=true",
			want:  &mediaprocessor.MetadataOptions{PotatoWebp: true},
		},
		{
			name:  "all hash options",
			query: "thumbhash=true&blurhash=true&potatowebp=true",
			want:  &mediaprocessor.MetadataOptions{ThumbHash: true, BlurHash: true, PotatoWebp: true},
		},
		{
			name:  "read dpi and page",
			query: "read.dpi=300&read.page=2",
			want:  &mediaprocessor.MetadataOptions{Read: mediaprocessor.ReadOptions{Dpi: 300, Page: 2}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, err := url.ParseQuery(tt.query)
			if err != nil {
				t.Fatalf("url.ParseQuery(%q) error: %v", tt.query, err)
			}
			got, err := parseMetadataQuery(values)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseMetadataQuery(%q) error = %v, wantErr %v", tt.query, err, tt.wantErr)
				return
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseMetadataQuery(%q) = %+v, want %+v", tt.query, got, tt.want)
			}
		})
	}
}
