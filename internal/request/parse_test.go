package request

import (
	"encoding/base64"
	"net/http/httptest"
	"testing"
)

func TestParse(t *testing.T) {
	b64Presigned := base64.RawURLEncoding.EncodeToString([]byte("https://example.com/img.jpg?X-Amz-Signature=abc&v=2"))
	b64Watermark := base64.RawURLEncoding.EncodeToString([]byte("https://cdn.example.com/wm.png"))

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
			name: "extended visual, watermark, encoder, and download directives",
			url:  "/acme/SIG/crop=0.5x0.5:0.2x0.1,crop_g=top,pad=10x20x30x40,flip=hv,pixelate=8,f=jxl,progressive=true,lossless=true,png_palette=true,max_bytes=50000,strip=false,keep=icc+copyright,brightness=1.2,contrast=1.1,saturation=0.8,hue=15,grayscale=true,wm=brand,wm_pos=tile,wm_opacity=0.35,wm_scale=0.25,wm_pad=8,dl=true,fn=pic.jxl/s/uploads/cat.jpg",
			check: func(t *testing.T, pr *ParsedRequest) {
				tr := pr.Transform
				if tr.Crop == nil || !tr.Crop.Normalized || !tr.Crop.HasOffset || tr.Crop.Width != 0.5 || tr.CropGravity != "top" {
					t.Fatalf("unexpected crop: %+v", tr.Crop)
				}
				if tr.Pad == nil || tr.Pad.Top != 10 || tr.Pad.Right != 20 || tr.Pad.Bottom != 30 || tr.Pad.Left != 40 {
					t.Fatalf("unexpected pad: %+v", tr.Pad)
				}
				if tr.Flip != "hv" || tr.Pixelate != 8 || tr.Format != "jxl" || tr.MaxBytes != 50000 {
					t.Fatalf("unexpected flip/pixelate/format/max_bytes: %+v", tr)
				}
				if tr.Keep != "copyright+icc" || tr.Strip == nil || *tr.Strip {
					t.Fatalf("unexpected strip/keep: %v %q", tr.Strip, tr.Keep)
				}
				if tr.Brightness != 1.2 || tr.Contrast != 1.1 || tr.Saturation != 0.8 || tr.Hue != 15 || !tr.Grayscale {
					t.Fatalf("unexpected color ops: %+v", tr)
				}
				if tr.Watermark != "brand" || tr.WatermarkPos != "tile" || tr.WatermarkOpacity != 0.35 || tr.WatermarkScale != 0.25 || tr.WatermarkPad != 8 {
					t.Fatalf("unexpected watermark: %+v", tr)
				}
				if !tr.Download || tr.Filename != "pic.jxl" {
					t.Fatalf("unexpected dl/fn: %v %q", tr.Download, tr.Filename)
				}
			},
		},
		{
			name: "wm_url decoded and validated",
			url:  "/acme/SIG/wm_url=" + b64Watermark + "/s/uploads/cat.jpg",
			check: func(t *testing.T, pr *ParsedRequest) {
				if pr.Transform.WatermarkURL != "https://cdn.example.com/wm.png" {
					t.Fatalf("unexpected WatermarkURL: %q", pr.Transform.WatermarkURL)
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
			name: "encrypted source url with optional format extension",
			url:  "/acme:v1/SIG/w=300/e/AbCdEf123456.jxl",
			check: func(t *testing.T, pr *ParsedRequest) {
				if pr.Source.Kind != SourceEncryptedURL || pr.Source.Encrypted != "AbCdEf123456" {
					t.Fatalf("unexpected encrypted source: %+v", pr.Source)
				}
				if pr.Transform.Format != "jxl" || !pr.Transform.FormatExplicit {
					t.Fatalf("expected .jxl ext hint, got %+v", pr.Transform)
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
		{name: "rejects invalid crop", url: "/acme/SIG/crop=0x100/s/uploads/a.jpg", wantErr: true},
		{name: "rejects invalid pad tuple length", url: "/acme/SIG/pad=1x2x3/s/uploads/a.jpg", wantErr: true},
		{name: "rejects invalid keep flag", url: "/acme/SIG/keep=bogus/s/uploads/a.jpg", wantErr: true},
		{name: "rejects invalid pixelate", url: "/acme/SIG/pixelate=1/s/uploads/a.jpg", wantErr: true},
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

func TestTransformOps_CanonicalKeyExcludesExpCKDownloadFilename(t *testing.T) {
	r1 := httptest.NewRequest("GET", "/acme/S/w=400,h=300,fit=cover,dl=true,fn=cat.webp,exp=1799000000,ck=alias/s/uploads/cat.jpg", nil)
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
		t.Fatalf("canonical keys should match when only exp/ck/dl/fn differ")
	}
}
