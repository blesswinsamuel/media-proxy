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
	client, err := NewClient("", tenantKey, auth.FormatSecret(derived))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		url      string
		wantKind request.RouteKind
	}{
		{
			name:     "transform named source",
			url:      client.TransformURL(NamedSource("uploads", "2026/cat.jpg"), "w=400,f=auto"),
			wantKind: request.KindTransform,
		},
		{
			name:     "transform dynamic url",
			url:      client.TransformURL(DynamicURL("https://example.com/a.jpg?v=1"), "w=800,q=80"),
			wantKind: request.KindTransform,
		},
		{
			name:     "metadata named source",
			url:      client.MetaURL(NamedSource("uploads", "cat.jpg"), "thumbhash,palette"),
			wantKind: request.KindMeta,
		},
		{
			name:     "raw named source",
			url:      client.RawURL(NamedSource("uploads", "doc.pdf")),
			wantKind: request.KindRaw,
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
			if pr.Kind != tc.wantKind {
				t.Fatalf("got kind %q, want %q", pr.Kind, tc.wantKind)
			}
			if tenant, err := a.Verify(pr.TenantKey, pr.Signature, pr.SigningRest, pr.Exp, time.Now()); err != nil || tenant != "acme" {
				t.Fatalf("Verify(%q) failed: tenant=%q err=%v", tc.url, tenant, err)
			}
		})
	}
}
