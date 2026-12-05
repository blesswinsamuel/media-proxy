// Package mediaproxy provides a zero-dependency Go signing client for media-proxy.
package mediaproxy

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
)

// Client builds HMAC-SHA256 signed URLs for a single tenant key.
type Client struct {
	baseURL   string
	tenantKey string
	secret    []byte
}

// NewClient initializes a signing client from a base64url tenant secret produced
// by `media-proxy keygen`.
func NewClient(baseURL, tenantKey, base64Secret string) (*Client, error) {
	sec, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(base64Secret))
	if err != nil {
		sec, err = base64.URLEncoding.DecodeString(strings.TrimSpace(base64Secret))
		if err != nil {
			return nil, fmt.Errorf("decode tenant secret: %w", err)
		}
	}
	return &Client{
		baseURL:   strings.TrimRight(baseURL, "/"),
		tenantKey: tenantKey,
		secret:    sec,
	}, nil
}

// NamedSource formats a named origin source reference ("s/{source}/{path}").
func NamedSource(sourceName, path string) string {
	return "s/" + strings.Trim(sourceName, "/") + "/" + strings.TrimLeft(path, "/")
}

// DynamicURL encodes an arbitrary public HTTP(S) URL as "u/{base64url}".
func DynamicURL(rawURL string) string {
	return "u/" + base64.RawURLEncoding.EncodeToString([]byte(rawURL))
}

// EncryptedURL encrypts an arbitrary HTTP(S) URL with a tenant's AES-256-GCM
// encryption key (from `media-proxy keygen`) as "e/{ciphertext}".
func EncryptedURL(base64EncKey, rawURL string) (string, error) {
	key, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(base64EncKey))
	if err != nil {
		key, err = base64.URLEncoding.DecodeString(strings.TrimSpace(base64EncKey))
		if err != nil {
			return "", fmt.Errorf("decode tenant encryption key: %w", err)
		}
	}
	block, err := aes.NewCipher(key)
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
	return "e/" + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// TransformURL signs a media transformation URL. ops is comma-separated (e.g. "w=400,f=auto").
func (c *Client) TransformURL(source, ops string) string {
	if ops == "" {
		ops = "_"
	}
	return c.signPath(strings.Trim(ops, "/") + "/" + strings.TrimLeft(source, "/"))
}

// RawURL signs a raw passthrough URL.
func (c *Client) RawURL(source string) string {
	return c.signPath("raw/" + strings.TrimLeft(source, "/"))
}

// MetaURL signs a metadata/placeholder URL (e.g. metaOps = "thumbhash,palette").
func (c *Client) MetaURL(source, metaOps string) string {
	if metaOps == "" {
		metaOps = "basic"
	}
	return c.signPath("meta/" + strings.Trim(metaOps, "/") + "/" + strings.TrimLeft(source, "/"))
}

func (c *Client) signPath(rest string) string {
	mac := hmac.New(sha256.New, c.secret)
	mac.Write([]byte(c.tenantKey))
	mac.Write([]byte("/"))
	mac.Write([]byte(rest))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
	if c.baseURL == "" {
		return "/" + c.tenantKey + "/" + sig + "/" + rest
	}
	return c.baseURL + "/" + c.tenantKey + "/" + sig + "/" + rest
}
