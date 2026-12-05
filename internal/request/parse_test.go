package request

import (
	"encoding/base64"
	"net/http/httptest"
	"testing"
)

func TestParse_NamedAndDynamicRequests(t *testing.T) {
	b64 := base64.RawURLEncoding.EncodeToString([]byte("https://example.com/img.jpg?X-Amz-Signature=abc&v=2"))

	t.Run("transform named source", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/acme:v1/SIG123/w=400,h=300,fit=cover,g=smart,fp=0.4x0.25,f=auto,q=85,bg=ff00aa,exp=1799000000,ck=cat-v2/s/uploads/2026/cat.jpg", nil)
		pr, err := Parse(r)
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if pr.TenantKey != "acme:v1" || pr.Signature != "SIG123" {
			t.Fatalf("unexpected auth header fields: %+v", pr)
		}
		if pr.Kind != KindTransform {
			t.Fatalf("expected transform, got %s", pr.Kind)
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
		if pr.Exp != 1799000000 || pr.CacheKey != "cat-v2" {
			t.Fatalf("expected exp & ck, got exp=%d ck=%q", pr.Exp, pr.CacheKey)
		}
		if got := pr.SourceCacheIdentity(true); got != "ck:cat-v2" {
			t.Fatalf("expected ck:cat-v2, got %q", got)
		}
		// CanonicalKey must exclude exp and ck
		k1 := pr.Transform.CanonicalKey("webp")
		r2 := httptest.NewRequest("GET", "/acme:v1/SIG123/w=400,h=300,fit=cover,g=smart,fp=0.4x0.25,f=auto,q=85,bg=ff00aa/s/uploads/2026/cat.jpg", nil)
		pr2, err := Parse(r2)
		if err != nil {
			t.Fatal(err)
		}
		if k1 != pr2.Transform.CanonicalKey("webp") {
			t.Fatalf("canonical key mismatch with/without exp+ck: %q vs %q", k1, pr2.Transform.CanonicalKey("webp"))
		}
	})

	t.Run("dynamic base64url with ext and presign strip", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/acme/SIG/_"+""+"/u/"+b64+".webp", nil)
		pr, err := Parse(r)
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if pr.Source.Kind != SourceDynamicURL || pr.Source.Host != "example.com" {
			t.Fatalf("unexpected dynamic source: %+v", pr.Source)
		}
		if pr.Transform.Format != "webp" || !pr.Transform.FormatExplicit {
			t.Fatalf("expected .webp suffix to set explicit format, got %+v", pr.Transform)
		}
		if got := pr.SourceCacheIdentity(true); got != "u:https://example.com/img.jpg?v=2" {
			t.Fatalf("expected presign stripped cache identity, got %q", got)
		}
	})

	t.Run("plain url preserves double slash and collapsed slash", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/acme/SIG/w=200/plain/https://cdn.example.com/pic.png?v=1", nil)
		pr, err := Parse(r)
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if pr.Source.URL != "https://cdn.example.com/pic.png?v=1" {
			t.Fatalf("unexpected plain URL: %q", pr.Source.URL)
		}
		if pr.SigningRest != "w=200/plain/https://cdn.example.com/pic.png?v=1" {
			t.Fatalf("unexpected SigningRest: %q", pr.SigningRest)
		}

		// Collapsed slash from proxy normalization
		rCollapsed := httptest.NewRequest("GET", "/acme/SIG/w=200/plain/https:/cdn.example.com/pic.png", nil)
		prC, err := Parse(rCollapsed)
		if err != nil {
			t.Fatalf("Parse collapsed failed: %v", err)
		}
		if prC.Source.URL != "https://cdn.example.com/pic.png" {
			t.Fatalf("expected https:// restoration, got %q", prC.Source.URL)
		}
	})

	t.Run("meta and raw routes", func(t *testing.T) {
		rm := httptest.NewRequest("GET", "/acme/SIG/meta/thumbhash,palette,page=2/s/docs/file.pdf", nil)
		pm, err := Parse(rm)
		if err != nil {
			t.Fatalf("meta parse failed: %v", err)
		}
		if pm.Kind != KindMeta || !pm.Meta.ThumbHash || !pm.Meta.Palette || pm.Meta.Page != 2 {
			t.Fatalf("unexpected meta parse: %+v", pm)
		}

		rr := httptest.NewRequest("GET", "/acme/SIG/raw/s/uploads/doc.pdf", nil)
		prRaw, err := Parse(rr)
		if err != nil {
			t.Fatalf("raw parse failed: %v", err)
		}
		if prRaw.Kind != KindRaw || prRaw.Source.Path != "doc.pdf" {
			t.Fatalf("unexpected raw parse: %+v", prRaw)
		}
	})

	t.Run("rejects traversal and bad scheme", func(t *testing.T) {
		badURLs := []string{
			"/acme/SIG/w=100/s/uploads/../../etc/passwd",
			"/acme/SIG/w=100/s/uploads/%2e%2e/secret",
			"/acme/SIG/w=100/plain/file:///etc/passwd",
			"/acme/SIG/w=100/plain/http://user:pass@example.com/a.jpg",
			"/acme/SIG/unknown=1/s/uploads/a.jpg",
		}
		for _, u := range badURLs {
			r := httptest.NewRequest("GET", u, nil)
			if _, err := Parse(r); err == nil {
				t.Fatalf("expected error for %q", u)
			}
		}
	})
}
