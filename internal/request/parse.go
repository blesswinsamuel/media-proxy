package request

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
)

var ErrBadRequest = errors.New("bad request")

type RouteKind string

const (
	KindTransform RouteKind = "transform"
	KindRaw       RouteKind = "raw"
	KindMeta      RouteKind = "meta"
)

type SourceKind string

const (
	SourceNamed        SourceKind = "named"
	SourceDynamicURL   SourceKind = "dynamic_url"
	SourceEncryptedURL SourceKind = "encrypted_url"
)

type SourceRef struct {
	Kind       SourceKind
	SourceName string // for SourceNamed
	Path       string // for SourceNamed
	URL        string // for SourceDynamicURL
	Host       string // for SourceDynamicURL
	Encrypted  string // for SourceEncryptedURL
}

type ParsedRequest struct {
	TenantKey   string
	Signature   string
	SigningRest string
	Kind        RouteKind
	OpsRaw      string
	Transform   TransformOps
	Meta        MetaOps
	Source      SourceRef
	Exp         int64
	CacheKey    string
}

// Parse parses an incoming HTTP request directly from its raw URL path and
// query string without normalizing double-slashes (preserving plain/https://...).
func Parse(r *http.Request) (*ParsedRequest, error) {
	escapedPath := r.URL.EscapedPath()
	trimmed := strings.TrimPrefix(escapedPath, "/")
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty path", ErrBadRequest)
	}

	tenantKey, afterTenant, ok := strings.Cut(trimmed, "/")
	if !ok || tenantKey == "" {
		return nil, fmt.Errorf("%w: missing tenant and signature", ErrBadRequest)
	}
	sig, restPath, ok := strings.Cut(afterTenant, "/")
	if !ok || sig == "" || restPath == "" {
		return nil, fmt.Errorf("%w: missing signature or route", ErrBadRequest)
	}

	signingRest := restPath
	if r.URL.RawQuery != "" {
		signingRest = restPath + "?" + r.URL.RawQuery
	}

	pr := &ParsedRequest{
		TenantKey:   tenantKey,
		Signature:   sig,
		SigningRest: signingRest,
	}

	seg3, afterSeg3, ok := strings.Cut(restPath, "/")
	if !ok || seg3 == "" || afterSeg3 == "" {
		return nil, fmt.Errorf("%w: missing directives or source", ErrBadRequest)
	}

	var sourcePart string
	switch seg3 {
	case "raw":
		pr.Kind = KindRaw
		pr.OpsRaw = "raw"
		sourcePart = afterSeg3
		if r.URL.RawQuery != "" {
			sourcePart += "?" + r.URL.RawQuery
		}
	case "meta":
		pr.Kind = KindMeta
		metaOpsRaw, afterMeta, ok := strings.Cut(afterSeg3, "/")
		if !ok || metaOpsRaw == "" || afterMeta == "" {
			return nil, fmt.Errorf("%w: missing meta directives or source", ErrBadRequest)
		}
		metaOps, err := ParseMetaOps(metaOpsRaw)
		if err != nil {
			return nil, err
		}
		pr.OpsRaw = "meta:" + metaOpsRaw
		pr.Meta = metaOps
		pr.Exp = metaOps.Exp
		pr.CacheKey = metaOps.CacheKey
		sourcePart = afterMeta
		if r.URL.RawQuery != "" {
			sourcePart += "?" + r.URL.RawQuery
		}
	default:
		pr.Kind = KindTransform
		ops, err := ParseTransformOps(seg3)
		if err != nil {
			return nil, err
		}
		pr.OpsRaw = seg3
		pr.Transform = ops
		pr.Exp = ops.Exp
		pr.CacheKey = ops.CacheKey
		sourcePart = afterSeg3
		if r.URL.RawQuery != "" {
			sourcePart += "?" + r.URL.RawQuery
		}
	}

	srcRef, extFormat, err := parseSource(sourcePart)
	if err != nil {
		return nil, err
	}
	pr.Source = srcRef
	if pr.Kind == KindTransform && !pr.Transform.FormatExplicit && extFormat != "" {
		pr.Transform.Format = extFormat
		pr.Transform.FormatExplicit = true
	}
	return pr, nil
}

func splitEncodedAndExt(tail string) (b64 string, extFormat string, err error) {
	b64 = tail
	if dotIdx := strings.IndexByte(tail, '.'); dotIdx >= 0 {
		b64 = tail[:dotIdx]
		ext := strings.ToLower(tail[dotIdx+1:])
		switch ext {
		case "jpg", "jpeg":
			extFormat = "jpeg"
		case "png", "webp", "avif", "gif", "jxl":
			extFormat = ext
		case "heif", "heic":
			extFormat = "heif"
		case "tif", "tiff":
			extFormat = "tiff"
		default:
			return "", "", fmt.Errorf("%w: unsupported format extension .%s", ErrBadRequest, ext)
		}
	}
	return b64, extFormat, nil
}

func parseSource(part string) (SourceRef, string, error) {
	pathOnly, rawQuery, hasQuery := strings.Cut(part, "?")
	prefix, tail, ok := strings.Cut(pathOnly, "/")
	if !ok || tail == "" {
		return SourceRef{}, "", fmt.Errorf("%w: invalid source segment", ErrBadRequest)
	}

	switch prefix {
	case "s":
		srcName, itemPath, ok := strings.Cut(tail, "/")
		if !ok || srcName == "" || itemPath == "" {
			return SourceRef{}, "", fmt.Errorf("%w: expected s/{source}/{path}", ErrBadRequest)
		}
		unescaped, err := url.PathUnescape(itemPath)
		if err != nil {
			return SourceRef{}, "", fmt.Errorf("%w: invalid path encoding", ErrBadRequest)
		}
		if hasTraversalSegment(unescaped) {
			return SourceRef{}, "", fmt.Errorf("%w: path traversal not allowed", ErrBadRequest)
		}
		cleaned := strings.TrimPrefix(path.Clean("/"+unescaped), "/")
		if cleaned == "" || cleaned == "." {
			return SourceRef{}, "", fmt.Errorf("%w: empty source path", ErrBadRequest)
		}
		return SourceRef{
			Kind:       SourceNamed,
			SourceName: srcName,
			Path:       cleaned,
		}, "", nil

	case "u":
		b64, extFormat, err := splitEncodedAndExt(tail)
		if err != nil {
			return SourceRef{}, "", err
		}
		decoded, err := base64.RawURLEncoding.DecodeString(b64)
		if err != nil {
			decoded, err = base64.URLEncoding.DecodeString(b64)
			if err != nil {
				return SourceRef{}, "", fmt.Errorf("%w: invalid base64url source", ErrBadRequest)
			}
		}
		u, err := ValidateHTTPURL(string(decoded))
		if err != nil {
			return SourceRef{}, "", err
		}
		return SourceRef{
			Kind: SourceDynamicURL,
			URL:  u.String(),
			Host: strings.ToLower(u.Hostname()),
		}, extFormat, nil

	case "e":
		b64, extFormat, err := splitEncodedAndExt(tail)
		if err != nil {
			return SourceRef{}, "", err
		}
		if b64 == "" {
			return SourceRef{}, "", fmt.Errorf("%w: empty encrypted source", ErrBadRequest)
		}
		return SourceRef{
			Kind:      SourceEncryptedURL,
			Encrypted: b64,
		}, extFormat, nil

	case "plain":
		rawURL := tail
		if hasQuery {
			rawURL += "?" + rawQuery
		}
		if strings.HasPrefix(rawURL, "https:/") && !strings.HasPrefix(rawURL, "https://") {
			rawURL = "https://" + strings.TrimPrefix(rawURL, "https:/")
		} else if strings.HasPrefix(rawURL, "http:/") && !strings.HasPrefix(rawURL, "http://") {
			rawURL = "http://" + strings.TrimPrefix(rawURL, "http:/")
		}
		u, err := ValidateHTTPURL(rawURL)
		if err != nil {
			return SourceRef{}, "", err
		}
		return SourceRef{
			Kind: SourceDynamicURL,
			URL:  u.String(),
			Host: strings.ToLower(u.Hostname()),
		}, "", nil

	default:
		return SourceRef{}, "", fmt.Errorf("%w: unknown source prefix %q (expected s, u, e, or plain)", ErrBadRequest, prefix)
	}
}

func ValidateHTTPURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid source URL: %v", ErrBadRequest, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported source URL scheme %q", ErrBadRequest, u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("%w: source URL missing host", ErrBadRequest)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: userinfo in source URL is not allowed", ErrBadRequest)
	}
	return u, nil
}

func hasTraversalSegment(p string) bool {
	for _, seg := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// SourceCacheIdentity returns the stable cache key identity for the request's
// source, honoring explicit `ck` overrides and stripping volatile presign
// parameters when stripPresign is enabled.
func (p *ParsedRequest) SourceCacheIdentity(stripPresign bool) string {
	if p.CacheKey != "" {
		return "ck:" + p.CacheKey
	}
	return p.Source.CacheIdentity(stripPresign)
}

// CacheIdentity returns the cache key identity for SourceRef without `ck` overrides.
func (s SourceRef) CacheIdentity(stripPresign bool) string {
	if s.Kind == SourceNamed {
		return "s:" + s.SourceName + "/" + s.Path
	}
	if s.Kind == SourceEncryptedURL {
		return "e:" + s.Encrypted
	}
	u, err := url.Parse(s.URL)
	if err != nil {
		return "u:" + s.URL
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	if stripPresign && u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			if isPresignParam(k) {
				q.Del(k)
			}
		}
		u.RawQuery = q.Encode()
	}
	return "u:" + u.String()
}

func isPresignParam(k string) bool {
	lk := strings.ToLower(k)
	if strings.HasPrefix(lk, "x-amz-") || strings.HasPrefix(lk, "x-goog-") {
		return true
	}
	switch lk {
	case "awsaccesskeyid", "signature", "expires", "sig", "se", "sp", "sv", "sr", "st", "skoid", "sktid", "skt", "ske", "sks", "skv":
		return true
	}
	return false
}
