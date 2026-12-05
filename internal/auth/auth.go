package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

var (
	ErrInvalidTenant       = errors.New("invalid tenant key")
	ErrRevoked             = errors.New("tenant or key revoked")
	ErrInvalidSignature    = errors.New("invalid signature")
	ErrExpired             = errors.New("url expired")
	ErrInvalidEncryptedURL = errors.New("invalid encrypted source URL")
)

var tenantKeyRegex = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}(:[a-z0-9_-]{1,16})?$`)

const sigByteLen = 16 // 128-bit truncated HMAC-SHA256 -> 22 unpadded base64url chars

// ParseTenantKey validates and splits a tenantKey ("acme:v1" or "acme") into
// its tenant ID and optional version suffix.
func ParseTenantKey(tenantKey string) (tenant, version string, err error) {
	if !tenantKeyRegex.MatchString(tenantKey) {
		return "", "", fmt.Errorf("%w: %q", ErrInvalidTenant, tenantKey)
	}
	if t, v, ok := strings.Cut(tenantKey, ":"); ok {
		return t, v, nil
	}
	return tenantKey, "", nil
}

// DeriveTenantSecret derives a 32-byte per-tenant signing secret from a master
// secret using HKDF-SHA256.
func DeriveTenantSecret(masterSecret []byte, salt, tenantKey string) ([]byte, error) {
	if _, _, err := ParseTenantKey(tenantKey); err != nil {
		return nil, err
	}
	if len(masterSecret) == 0 {
		return nil, errors.New("master secret is empty")
	}
	return hkdf.Key(sha256.New, masterSecret, []byte(salt), "tenant-key:"+tenantKey, 32)
}

// DeriveTenantEncKey derives a 32-byte per-tenant AES-256-GCM encryption key
// for /e/{ciphertext} obfuscated source URLs.
func DeriveTenantEncKey(masterSecret []byte, salt, tenantKey string) ([]byte, error) {
	if _, _, err := ParseTenantKey(tenantKey); err != nil {
		return nil, err
	}
	if len(masterSecret) == 0 {
		return nil, errors.New("master secret is empty")
	}
	return hkdf.Key(sha256.New, masterSecret, []byte(salt), "tenant-enc:"+tenantKey, 32)
}

// EncryptURL encrypts a source URL with AES-256-GCM and encodes nonce||ciphertext
// as unpadded base64url.
func EncryptURL(encKey []byte, rawURL string) (string, error) {
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(rawURL), nil)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// DecryptURL decrypts a base64url nonce||ciphertext produced by EncryptURL.
func DecryptURL(encKey []byte, token string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return "", ErrInvalidEncryptedURL
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", ErrInvalidEncryptedURL
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", ErrInvalidEncryptedURL
	}
	return string(pt), nil
}

// Sign computes the 22-char unpadded base64url HMAC-SHA256 signature for
// "{tenantKey}/{restOfPath}" using a derived tenant secret.
func Sign(tenantSecret []byte, tenantKey, restOfPath string) string {
	mac := hmac.New(sha256.New, tenantSecret)
	mac.Write([]byte(tenantKey))
	mac.Write([]byte("/"))
	mac.Write([]byte(restOfPath))
	sum := mac.Sum(nil)
	return base64.RawURLEncoding.EncodeToString(sum[:sigByteLen])
}

// FormatSecret encodes raw secret bytes as unpadded base64url.
func FormatSecret(secret []byte) string {
	return base64.RawURLEncoding.EncodeToString(secret)
}

// DecodeSecret decodes an unpadded (or padded) base64url secret string.
func DecodeSecret(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

// Authenticator verifies multi-tenant HKDF-derived HMAC signatures, revocation,
// and URL expiration.
type Authenticator struct {
	masterSecrets [][]byte
	salt          string
	revoked       map[string]struct{}
	allowUnsafe   bool
}

// NewAuthenticator creates an Authenticator from master secret strings, salt,
// revoked entries (e.g. "acme" or "acme:v1"), and allowUnsafe flag.
func NewAuthenticator(masterSecrets []string, salt string, revoked []string, allowUnsafe bool) *Authenticator {
	secrets := make([][]byte, 0, len(masterSecrets))
	for _, s := range masterSecrets {
		if s != "" {
			secrets = append(secrets, []byte(s))
		}
	}
	if salt == "" {
		salt = "media-proxy"
	}
	rev := make(map[string]struct{}, len(revoked))
	for _, r := range revoked {
		r = strings.TrimSpace(r)
		if r != "" {
			rev[r] = struct{}{}
		}
	}
	return &Authenticator{
		masterSecrets: secrets,
		salt:          salt,
		revoked:       rev,
		allowUnsafe:   allowUnsafe,
	}
}

// Verify validates tenantKey, revocation status, HMAC signature against any active
// master secret, and optional expiration timestamp. Returns the canonical tenant ID.
func (a *Authenticator) Verify(tenantKey, sig, restOfPath string, exp int64, now time.Time) (string, error) {
	tenant, _, err := ParseTenantKey(tenantKey)
	if err != nil {
		return "", err
	}
	if _, bad := a.revoked[tenant]; bad {
		return "", ErrRevoked
	}
	if _, bad := a.revoked[tenantKey]; bad {
		return "", ErrRevoked
	}

	if a.allowUnsafe && sig == "unsafe" {
		if exp > 0 && now.Unix() >= exp {
			return "", ErrExpired
		}
		return tenant, nil
	}

	if sig == "" {
		return "", ErrInvalidSignature
	}

	matched := false
	for _, master := range a.masterSecrets {
		derived, err := DeriveTenantSecret(master, a.salt, tenantKey)
		if err != nil {
			continue
		}
		expected := Sign(derived, tenantKey, restOfPath)
		if hmac.Equal([]byte(expected), []byte(sig)) {
			matched = true
			break
		}
	}
	if !matched {
		return "", ErrInvalidSignature
	}

	if exp > 0 && now.Unix() >= exp {
		return "", ErrExpired
	}
	return tenant, nil
}

// DecryptSourceURL decrypts an /e/{token} payload using any configured master
// secret for tenantKey (supporting zero-downtime key rotation).
func (a *Authenticator) DecryptSourceURL(tenantKey, token string) (string, error) {
	for _, master := range a.masterSecrets {
		encKey, err := DeriveTenantEncKey(master, a.salt, tenantKey)
		if err != nil {
			continue
		}
		if plain, err := DecryptURL(encKey, token); err == nil {
			return plain, nil
		}
	}
	return "", ErrInvalidEncryptedURL
}
