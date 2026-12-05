package auth

import (
	"errors"
	"testing"
	"time"
)

func TestAuth_SignVerifyAndRotation(t *testing.T) {
	masterNew := "master-new-secret"
	masterOld := "master-old-secret"
	salt := "media-proxy-v2"

	tenantKey := "acme:v1"
	rest := "w=400,f=auto/s/uploads/cat.jpg"

	oldSecret, err := DeriveTenantSecret([]byte(masterOld), salt, tenantKey)
	if err != nil {
		t.Fatal(err)
	}
	sigOld := Sign(oldSecret, tenantKey, rest)
	if len(sigOld) != 22 {
		t.Fatalf("expected 22-char unpadded signature, got %d (%q)", len(sigOld), sigOld)
	}

	newSecret, err := DeriveTenantSecret([]byte(masterNew), salt, tenantKey)
	if err != nil {
		t.Fatal(err)
	}
	sigNew := Sign(newSecret, tenantKey, rest)

	authBoth := NewAuthenticator([]string{masterNew, masterOld}, salt, nil, false)
	now := time.Unix(1700000000, 0)

	// Both old and new master secrets verify during rotation.
	if tenant, err := authBoth.Verify(tenantKey, sigOld, rest, 0, now); err != nil || tenant != "acme" {
		t.Fatalf("expected old sig to verify for acme, got tenant=%q err=%v", tenant, err)
	}
	if tenant, err := authBoth.Verify(tenantKey, sigNew, rest, 0, now); err != nil || tenant != "acme" {
		t.Fatalf("expected new sig to verify for acme, got tenant=%q err=%v", tenant, err)
	}

	// Cross-tenant replay fails.
	if _, err := authBoth.Verify("other:v1", sigNew, rest, 0, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for cross-tenant replay, got %v", err)
	}

	// Path tampering fails.
	if _, err := authBoth.Verify(tenantKey, sigNew, "w=999,f=auto/s/uploads/cat.jpg", 0, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for tampered path, got %v", err)
	}
}

func TestAuth_RevocationExpiryUnsafe(t *testing.T) {
	master := "master-secret"
	salt := "media-proxy-v2"
	secret, err := DeriveTenantSecret([]byte(master), salt, "acme:v1")
	if err != nil {
		t.Fatal(err)
	}
	rest := "w=400/s/uploads/cat.jpg"
	sig := Sign(secret, "acme:v1", rest)

	now := time.Unix(1700000100, 0)

	// Expired URL rejected even with valid signature.
	a := NewAuthenticator([]string{master}, salt, nil, false)
	if _, err := a.Verify("acme:v1", sig, rest, 1700000100, now); !errors.Is(err, ErrExpired) {
		t.Fatalf("expected ErrExpired, got %v", err)
	}
	if _, err := a.Verify("acme:v1", sig, rest, 1700000200, now); err != nil {
		t.Fatalf("expected valid non-expired URL, got %v", err)
	}

	// Revoked key version rejected.
	aRevKey := NewAuthenticator([]string{master}, salt, []string{"acme:v1"}, false)
	if _, err := aRevKey.Verify("acme:v1", sig, rest, 0, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("expected ErrRevoked for key version, got %v", err)
	}

	// Revoked whole tenant rejected.
	aRevTenant := NewAuthenticator([]string{master}, salt, []string{"acme"}, false)
	if _, err := aRevTenant.Verify("acme:v1", sig, rest, 0, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("expected ErrRevoked for tenant, got %v", err)
	}

	// Unsafe mode allows "unsafe" signature only when enabled.
	if _, err := a.Verify("acme:v1", "unsafe", rest, 0, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature when allow_unsafe=false, got %v", err)
	}
	aUnsafe := NewAuthenticator([]string{master}, salt, nil, true)
	if tenant, err := aUnsafe.Verify("acme:v1", "unsafe", rest, 0, now); err != nil || tenant != "acme" {
		t.Fatalf("expected unsafe to succeed when enabled, got tenant=%q err=%v", tenant, err)
	}

	// Invalid tenant key syntax rejected.
	if _, err := aUnsafe.Verify("InvalidUpper", "unsafe", rest, 0, now); !errors.Is(err, ErrInvalidTenant) {
		t.Fatalf("expected ErrInvalidTenant, got %v", err)
	}
}
