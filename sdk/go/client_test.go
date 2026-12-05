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
	salt := "media-proxy-v2"
	tenantKey := "acme:v1"

	derived, err := auth.DeriveTenantSecret([]byte(master), salt, tenantKey)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient("", tenantKey, auth.FormatSecret(derived))
	if err != nil {
		t.Fatal(err)
	}

	urls := []string{
		client.TransformURL(NamedSource("uploads", "2026/cat.jpg"), "w=400,f=auto"),
		client.TransformURL(DynamicURL("https://example.com/a.jpg?v=1"), "w=800,q=80"),
		client.MetaURL(NamedSource("uploads", "cat.jpg"), "thumbhash,palette"),
		client.RawURL(NamedSource("uploads", "doc.pdf")),
	}

	a := auth.NewAuthenticator([]string{master}, salt, nil, false)
	for _, u := range urls {
		req := httptest.NewRequest("GET", u, nil)
		pr, err := request.Parse(req)
		if err != nil {
			t.Fatalf("Parse(%q) failed: %v", u, err)
		}
		if tenant, err := a.Verify(pr.TenantKey, pr.Signature, pr.SigningRest, pr.Exp, time.Now()); err != nil || tenant != "acme" {
			t.Fatalf("Verify(%q) failed: tenant=%q err=%v", u, tenant, err)
		}
	}
}
