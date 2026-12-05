package request

import (
	"encoding/base64"
	"net/http/httptest"
	"testing"
)

func TestParse(t *testing.T) {
	b64Presigned := base64.RawURLEncoding.EncodeToString([]byte("https://example.com/img.jpg?X-Amz-Signature=abc&v=2"))

	tests := []struct {
		name    string
		url     string
		wantErr bool
		check   func(t *testing.T, pr *ParsedRequest)
	}{
		{
			name: "transform named source with focal point exp and ck",
			url:  "/acme:v1/SIG123/w=400,h=300,fit=cover,g=smart,fp=0.4x0.25,f=auto,q=85,bg=ff00aa,exp=1799000000,ck=cat-alias/s/uploads/2026/cat.jpg",
			check: func(t *testing.T, pr *ParsedRequest) {
				if pr.TenantKey != "acme:v1" || pr.Signature != "SIG123" || pr.Kind != KindTransform {
					t.Fatalf("unexpected header fields: %+v", pr)
				}
				if pr.Source.Kind != SourceNamed || pr.Source.SourceName != "uploads" || pr.Source.Path != "2026/cat.jpg" {
					t.Fatalf("unexpected source: %+v", pr.Source)
				}
				if pr.Transform.Width != 400 || pr.Transform.Height != 300 || pr.Transform.Fit != "cover" || pr.Transform.Gravity != "smart" {
					t.Fatalf("unexpected transform ops: %+v", pr.Transform)
				}
				if pr.Transform.FocalPoint == nil || pr.Transform.FocalPoint.X != 0.4 || pr.Transform.FocalPoint.Y != 0.25 {
					t.Fatalf("unexpected focal point: %+v", pr.Transform.FocalPoint)
				}
				if pr.Exp != 1799000000 || pr.CacheKey != "cat-alias" {
					t.Fatalf("unexpected exp/ck: %d %q", pr.Exp, pr.CacheKey)
				}
				if got := pr.SourceCacheIdentity(true); got != "ck:cat-alias" {
					t.Fatalf("expected ck:cat-alias, got %q", got)
				}
			},
		},
		{
			name: "dynamic base64url with format suffix and presign strip",
			url:  "/acme/SIG/_/u/" + b64Presigned + ".webp",
			check: func(t *testing.T, pr *ParsedRequest) {
				if pr.Source.Kind != SourceDynamicURL || pr.Source.Host != "example.com" {
					t.Fatalf("unexpected dynamic source: %+v", pr.Source)
				}
				if pr.Transform.Format != "webp" || !pr.Transform.FormatExplicit {
					t.Fatalf("expected explicit webp format, got %+v", pr.Transform)
				}
				if got := pr.SourceCacheIdentity(true); got != "u:https://example.com/img.jpg?v=2" {
					t.Fatalf("expected stripped presign identity, got %q", got)
				}
			},
		},
		{
			name: "plain dynamic url preserves query and signing rest",
			url:  "/acme/SIG/w=200/plain/https://cdn.example.com/pic.png?v=1",
			check: func(t *testing.T, pr *ParsedRequest) {
				if pr.Source.URL != "https://cdn.example.com/pic.png?v=1" {
					t.Fatalf("unexpected plain URL: %q", pr.Source.URL)
				}
				if pr.SigningRest != "w=200/plain/https://cdn.example.com/pic.png?v=1" {
					t.Fatalf("unexpected SigningRest: %q", pr.SigningRest)
				}
			},
		},
		{
			name: "collapsed slash in plain dynamic url restored",
			url:  "/acme/SIG/w=200/plain/https:/cdn.example.com/pic.png",
			check: func(t *testing.T, pr *ParsedRequest) {
				if pr.Source.URL != "https://cdn.example.com/pic.png" {
					t.Fatalf("expected https:// restoration, got %q", pr.Source.URL)
				}
			},
		},
		{
			name: "meta route",
			url:  "/acme/SIG/meta/thumbhash,palette,page=2/s/docs/file.pdf",
			check: func(t *testing.T, pr *ParsedRequest) {
				if pr.Kind != KindMeta || !pr.Meta.ThumbHash || !pr.Meta.Palette || pr.Meta.Page != 2 {
					t.Fatalf("unexpected meta parse: %+v", pr)
				}
			},
		},
		{
			name: "raw route",
			url:  "/acme/SIG/raw/s/uploads/doc.pdf",
			check: func(t *testing.T, pr *ParsedRequest) {
				if pr.Kind != KindRaw || pr.Source.Path != "doc.pdf" {
					t.Fatalf("unexpected raw parse: %+v", pr)
				}
			},
		},
		{name: "rejects path traversal", url: "/acme/SIG/w=100/s/uploads/../../etc/passwd", wantErr: true},
		{name: "rejects encoded path traversal", url: "/acme/SIG/w=100/s/uploads/%2e%2e/secret", wantErr: true},
		{name: "rejects file scheme", url: "/acme/SIG/w=100/plain/file:///etc/passwd", wantErr: true},
		{name: "rejects userinfo in url", url: "/acme/SIG/w=100/plain/http://user:pass@example.com/a.jpg", wantErr: true},
		{name: "rejects unknown directive", url: "/acme/SIG/unknown=1/s/uploads/a.jpg", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", tc.url, nil)
			pr, err := Parse(r)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q", tc.url)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q) failed: %v", tc.url, err)
			}
			if tc.check != nil {
				tc.check(t, pr)
			}
		})
	}
}

func TestTransformOps_CanonicalKeyExcludesExpAndCK(t *testing.T) {
	r1 := httptest.NewRequest("GET", "/acme/S/w=400,h=300,fit=cover,exp=1799000000,ck=alias/s/uploads/cat.jpg", nil)
	r2 := httptest.NewRequest("GET", "/acme/S/w=400,h=300,fit=cover/s/uploads/cat.jpg", nil)
	p1, err := Parse(r1)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := Parse(r2)
	if err != nil {
		t.Fatal(err)
	}
	if p1.Transform.CanonicalKey("webp") != p2.Transform.CanonicalKey("webp") {
		t.Fatalf("canonical keys should match when only exp/ck differ")
	}
}
