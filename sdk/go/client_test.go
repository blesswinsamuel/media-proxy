package mediaproxy

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/auth"
	"github.com/blesswinsamuel/media-proxy/internal/request"
)

func TestClient_SignaturesMatchServerAuth(t *testing.T) {
	master := "master-key"
	salt := "media-proxy"
	tenantKey := "acme:v1"

	derived, err := auth.DeriveTenantSecret([]byte(master), salt, tenantKey)
	if err != nil {
		t.Fatal(err)
	}
	encKey, err := auth.DeriveTenantEncKey([]byte(master), salt, tenantKey)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient("", tenantKey, auth.FormatSecret(derived))
	if err != nil {
		t.Fatal(err)
	}
	encSrc, err := EncryptedURL(auth.FormatSecret(encKey), "https://private.example.com/pic.jpg")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		url      string
		wantKind request.RouteKind
		wantSrc  request.SourceKind
	}{
		{
			name:     "transform named source",
			url:      client.TransformURL(NamedSource("uploads", "2026/cat.jpg"), "w=400,f=auto"),
			wantKind: request.KindTransform,
			wantSrc:  request.SourceNamed,
		},
		{
			name:     "transform dynamic url",
			url:      client.TransformURL(DynamicURL("https://example.com/a.jpg?v=1"), "w=800,q=80"),
			wantKind: request.KindTransform,
			wantSrc:  request.SourceDynamicURL,
		},
		{
			name:     "transform encrypted url",
			url:      client.TransformURL(encSrc, "w=400,f=webp"),
			wantKind: request.KindTransform,
			wantSrc:  request.SourceEncryptedURL,
		},
		{
			name:     "metadata named source",
			url:      client.MetaURL(NamedSource("uploads", "cat.jpg"), "thumbhash,palette"),
			wantKind: request.KindMeta,
			wantSrc:  request.SourceNamed,
		},
		{
			name:     "raw named source",
			url:      client.RawURL(NamedSource("uploads", "doc.pdf")),
			wantKind: request.KindRaw,
			wantSrc:  request.SourceNamed,
		},
	}

	a := auth.NewAuthenticator([]string{master}, salt, nil, false)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", tc.url, nil)
			pr, err := request.Parse(req)
			if err != nil {
				t.Fatalf("Parse(%q) failed: %v", tc.url, err)
			}
			if pr.Kind != tc.wantKind || pr.Source.Kind != tc.wantSrc {
				t.Fatalf("got kind=%q src=%q, want kind=%q src=%q", pr.Kind, pr.Source.Kind, tc.wantKind, tc.wantSrc)
			}
			if tenant, err := a.Verify(pr.TenantKey, pr.Signature, pr.SigningRest, pr.Exp, time.Now()); err != nil || tenant != "acme" {
				t.Fatalf("Verify(%q) failed: tenant=%q err=%v", tc.url, tenant, err)
			}
			if pr.Source.Kind == request.SourceEncryptedURL {
				dec, err := a.DecryptSourceURL(pr.TenantKey, pr.Source.Encrypted)
				if err != nil || dec != "https://private.example.com/pic.jpg" {
					t.Fatalf("DecryptSourceURL failed: %q err=%v", dec, err)
				}
			}
		})
	}
}
