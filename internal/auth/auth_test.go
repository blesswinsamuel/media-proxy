package auth

import (
	"errors"
	"testing"
	"time"
)

func TestAuthenticator_Verify(t *testing.T) {
	masterNew := "master-new-secret"
	masterOld := "master-old-secret"
	salt := "media-proxy"
	rest := "w=400,f=auto/s/uploads/cat.jpg"

	oldSecret, err := DeriveTenantSecret([]byte(masterOld), salt, "acme:v1")
	if err != nil {
		t.Fatal(err)
	}
	newSecret, err := DeriveTenantSecret([]byte(masterNew), salt, "acme:v1")
	if err != nil {
		t.Fatal(err)
	}
	sigOld := Sign(oldSecret, "acme:v1", rest)
	sigNew := Sign(newSecret, "acme:v1", rest)

	if len(sigNew) != 22 {
		t.Fatalf("expected 22-char unpadded signature, got %d (%q)", len(sigNew), sigNew)
	}

	now := time.Unix(1700000100, 0)

	tests := []struct {
		name        string
		masters     []string
		revoked     []string
		allowUnsafe bool
		tenantKey   string
		sig         string
		restPath    string
		exp         int64
		wantTenant  string
		wantErr     error
	}{
		{
			name:       "valid current master secret",
			masters:    []string{masterNew, masterOld},
			tenantKey:  "acme:v1",
			sig:        sigNew,
			restPath:   rest,
			wantTenant: "acme",
		},
		{
			name:       "valid previous master secret during rotation",
			masters:    []string{masterNew, masterOld},
			tenantKey:  "acme:v1",
			sig:        sigOld,
			restPath:   rest,
			wantTenant: "acme",
		},
		{
			name:      "cross-tenant replay rejected",
			masters:   []string{masterNew, masterOld},
			tenantKey: "other:v1",
			sig:       sigNew,
			restPath:  rest,
			wantErr:   ErrInvalidSignature,
		},
		{
			name:      "tampered path rejected",
			masters:   []string{masterNew},
			tenantKey: "acme:v1",
			sig:       sigNew,
			restPath:  "w=999,f=auto/s/uploads/cat.jpg",
			wantErr:   ErrInvalidSignature,
		},
		{
			name:      "expired url rejected",
			masters:   []string{masterNew},
			tenantKey: "acme:v1",
			sig:       sigNew,
			restPath:  rest,
			exp:       1700000100,
			wantErr:   ErrExpired,
		},
		{
			name:       "non-expired url accepted",
			masters:    []string{masterNew},
			tenantKey:  "acme:v1",
			sig:        sigNew,
			restPath:   rest,
			exp:        1700000200,
			wantTenant: "acme",
		},
		{
			name:      "revoked key version rejected",
			masters:   []string{masterNew},
			revoked:   []string{"acme:v1"},
			tenantKey: "acme:v1",
			sig:       sigNew,
			restPath:  rest,
			wantErr:   ErrRevoked,
		},
		{
			name:      "revoked tenant rejected",
			masters:   []string{masterNew},
			revoked:   []string{"acme"},
			tenantKey: "acme:v1",
			sig:       sigNew,
			restPath:  rest,
			wantErr:   ErrRevoked,
		},
		{
			name:        "unsafe signature rejected when disabled",
			masters:     []string{masterNew},
			allowUnsafe: false,
			tenantKey:   "acme:v1",
			sig:         "unsafe",
			restPath:    rest,
			wantErr:     ErrInvalidSignature,
		},
		{
			name:        "unsafe signature accepted when enabled",
			masters:     []string{masterNew},
			allowUnsafe: true,
			tenantKey:   "acme:v1",
			sig:         "unsafe",
			restPath:    rest,
			wantTenant:  "acme",
		},
		{
			name:        "invalid tenant syntax rejected",
			masters:     []string{masterNew},
			allowUnsafe: true,
			tenantKey:   "InvalidUpper",
			sig:         "unsafe",
			restPath:    rest,
			wantErr:     ErrInvalidTenant,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := NewAuthenticator(tc.masters, salt, tc.revoked, tc.allowUnsafe)
			tenant, err := a.Verify(tc.tenantKey, tc.sig, tc.restPath, tc.exp, now)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tenant != tc.wantTenant {
				t.Fatalf("expected tenant %q, got %q", tc.wantTenant, tenant)
			}
		})
	}
}

func TestAuthenticator_DecryptSourceURL(t *testing.T) {
	masterNew := "master-new"
	masterOld := "master-old"
	salt := "media-proxy"
	targetURL := "https://private.example.com/secret.jpg?token=abc"

	encNew, err := DeriveTenantEncKey([]byte(masterNew), salt, "acme:v1")
	if err != nil {
		t.Fatal(err)
	}
	encOld, err := DeriveTenantEncKey([]byte(masterOld), salt, "acme:v1")
	if err != nil {
		t.Fatal(err)
	}
	tokNew, err := EncryptURL(encNew, targetURL)
	if err != nil {
		t.Fatal(err)
	}
	tokOld, err := EncryptURL(encOld, targetURL)
	if err != nil {
		t.Fatal(err)
	}

	a := NewAuthenticator([]string{masterNew, masterOld}, salt, nil, false)
	tests := []struct {
		name      string
		tenantKey string
		token     string
		wantURL   string
		wantErr   error
	}{
		{name: "current master key", tenantKey: "acme:v1", token: tokNew, wantURL: targetURL},
		{name: "rotated old master key", tenantKey: "acme:v1", token: tokOld, wantURL: targetURL},
		{name: "wrong tenant key rejected", tenantKey: "other:v1", token: tokNew, wantErr: ErrInvalidEncryptedURL},
		{name: "tampered ciphertext rejected", tenantKey: "acme:v1", token: tokNew[:len(tokNew)-2] + "XX", wantErr: ErrInvalidEncryptedURL},
		{name: "invalid base64 rejected", tenantKey: "acme:v1", token: "!!!", wantErr: ErrInvalidEncryptedURL},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := a.DecryptSourceURL(tc.tenantKey, tc.token)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil || got != tc.wantURL {
				t.Fatalf("got %q err=%v, want %q", got, err, tc.wantURL)
			}
		})
	}
}
