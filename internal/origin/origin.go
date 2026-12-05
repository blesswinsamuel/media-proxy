package origin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"

	"github.com/blesswinsamuel/media-proxy/internal/config"
	"github.com/blesswinsamuel/media-proxy/internal/request"
)

var (
	ErrNotModified       = errors.New("origin not modified")
	ErrNotFound          = errors.New("origin object not found")
	ErrForbidden         = errors.New("tenant not authorized for source")
	ErrUpstreamForbidden = errors.New("origin returned forbidden")
	ErrSSRFBlocked       = errors.New("origin blocked by SSRF policy")
	ErrTooLarge          = errors.New("origin payload exceeds max_source_bytes")
)

type OriginMeta struct {
	ETag          string
	LastModified  string
	ContentType   string
	ContentLength int64
}

// Loader fetches media objects from a configured or dynamic origin.
type Loader interface {
	Type() string
	FetchToWriter(ctx context.Context, path string, validators OriginMeta, openWriter func() (io.WriteCloser, error)) (*OriginMeta, error)
	OpenStream(ctx context.Context, path string) (io.ReadCloser, *OriginMeta, error)
}

type namedEntry struct {
	allowedTenants []string
	loader         Loader
}

// Registry resolves source references for a tenant, enforcing fail-closed
// allowed_tenants ACLs and dynamic URL host policies.
type Registry struct {
	sources map[string]namedEntry
	dynamic *HTTPLoader
	dynCfg  config.DynamicURLsConfig
}

// NewRegistry builds an origin Registry from cfg.
func NewRegistry(ctx context.Context, cfg *config.Config) (*Registry, error) {
	reg := &Registry{
		sources: make(map[string]namedEntry, len(cfg.Sources)),
		dynCfg:  cfg.DynamicURLs,
	}

	perHostLimit := cfg.Processing.PerOriginFetchLimit
	for name, sc := range cfg.Sources {
		var l Loader
		var err error
		switch sc.Type {
		case "s3":
			l, err = NewS3Loader(ctx, sc)
		case "http":
			timeout := sc.Timeout.Duration
			if timeout <= 0 {
				timeout = cfg.DynamicURLs.TotalTimeout.Duration
			}
			l = NewHTTPLoader(HTTPLoaderConfig{
				BaseURL:          sc.BaseURL,
				Headers:          sc.Headers,
				AllowPrivateIPs:  sc.AllowPrivateIPs,
				MaxRedirects:     cfg.DynamicURLs.MaxRedirects,
				MaxSourceBytes:   int64(cfg.DynamicURLs.MaxSourceBytes),
				ConnectTimeout:   cfg.DynamicURLs.ConnectTimeout.Duration,
				HeaderTimeout:    cfg.DynamicURLs.HeaderTimeout.Duration,
				TotalTimeout:     timeout,
				PerHostLimit:     perHostLimit,
			})
		case "fs":
			l, err = NewFSLoader(sc.Root)
		default:
			err = fmt.Errorf("unsupported source type %q", sc.Type)
		}
		if err != nil {
			_ = reg.Close()
			return nil, fmt.Errorf("init source %q: %w", name, err)
		}
		reg.sources[name] = namedEntry{
			allowedTenants: append([]string(nil), sc.AllowedTenants...),
			loader:         l,
		}
	}

	if cfg.DynamicURLs.Enabled {
		reg.dynamic = NewHTTPLoader(HTTPLoaderConfig{
			AllowPrivateIPs: cfg.DynamicURLs.AllowPrivateIPs,
			AllowedHosts:    cfg.DynamicURLs.AllowedHosts,
			BlockedHosts:    cfg.DynamicURLs.BlockedHosts,
			MaxRedirects:    cfg.DynamicURLs.MaxRedirects,
			MaxSourceBytes:  int64(cfg.DynamicURLs.MaxSourceBytes),
			ConnectTimeout:  cfg.DynamicURLs.ConnectTimeout.Duration,
			HeaderTimeout:   cfg.DynamicURLs.HeaderTimeout.Duration,
			TotalTimeout:    cfg.DynamicURLs.TotalTimeout.Duration,
			PerHostLimit:    perHostLimit,
		})
	}
	return reg, nil
}

// Resolve verifies tenant authorization and returns the Loader and target key/URL.
func (r *Registry) Resolve(tenant string, ref request.SourceRef) (Loader, string, error) {
	switch ref.Kind {
	case request.SourceNamed:
		entry, ok := r.sources[ref.SourceName]
		if !ok {
			return nil, "", fmt.Errorf("%w: unknown source %q", ErrNotFound, ref.SourceName)
		}
		if !isTenantAllowed(tenant, entry.allowedTenants) {
			return nil, "", fmt.Errorf("%w: tenant %q cannot access source %q", ErrForbidden, tenant, ref.SourceName)
		}
		return entry.loader, ref.Path, nil

	case request.SourceDynamicURL:
		if !r.dynCfg.Enabled || r.dynamic == nil {
			return nil, "", fmt.Errorf("%w: dynamic URLs are disabled", ErrForbidden)
		}
		if !IsHostAllowed(ref.Host, r.dynCfg.AllowedHosts, r.dynCfg.BlockedHosts) {
			return nil, "", fmt.Errorf("%w: host %q is not allowed", ErrSSRFBlocked, ref.Host)
		}
		return r.dynamic, ref.URL, nil

	default:
		return nil, "", fmt.Errorf("%w: unknown source kind", ErrNotFound)
	}
}

// ResolveDynamicURL validates a dynamic HTTP(S) URL (such as wm_url) against
// dynamic_urls host policies without requiring a SourceRef.
func (r *Registry) ResolveDynamicURL(rawURL string) (Loader, string, error) {
	if !r.dynCfg.Enabled || r.dynamic == nil {
		return nil, "", fmt.Errorf("%w: dynamic URLs are disabled", ErrForbidden)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return nil, "", fmt.Errorf("%w: invalid dynamic URL", ErrNotFound)
	}
	host := strings.ToLower(u.Hostname())
	if !IsHostAllowed(host, r.dynCfg.AllowedHosts, r.dynCfg.BlockedHosts) {
		return nil, "", fmt.Errorf("%w: host %q is not allowed", ErrSSRFBlocked, host)
	}
	return r.dynamic, u.String(), nil
}

// ResolveWatermark enforces fail-closed allowed_tenants ACLs for a named
// watermark and returns either a local file path or a source Loader + path.
func (r *Registry) ResolveWatermark(tenant, name string, wms map[string]config.WatermarkConfig) (filePath string, ldr Loader, itemPath string, err error) {
	wm, ok := wms[name]
	if !ok {
		return "", nil, "", fmt.Errorf("%w: unknown watermark %q", ErrNotFound, name)
	}
	if !isTenantAllowed(tenant, wm.AllowedTenants) {
		return "", nil, "", fmt.Errorf("%w: tenant %q cannot use watermark %q", ErrForbidden, tenant, name)
	}
	if wm.File != "" {
		return wm.File, nil, "", nil
	}
	srcName, path, ok := strings.Cut(strings.TrimPrefix(wm.Source, "/"), "/")
	if !ok {
		return "", nil, "", fmt.Errorf("%w: invalid watermark source %q", ErrNotFound, wm.Source)
	}
	entry, ok := r.sources[srcName]
	if !ok {
		return "", nil, "", fmt.Errorf("%w: unknown watermark source %q", ErrNotFound, srcName)
	}
	return "", entry.loader, path, nil
}

// Close releases any underlying origin resources (such as open os.Root handles).
func (r *Registry) Close() error {
	var firstErr error
	for _, entry := range r.sources {
		if c, ok := entry.loader.(io.Closer); ok {
			if err := c.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func isTenantAllowed(tenant string, allowed []string) bool {
	if len(allowed) == 0 {
		return false // fail-closed
	}
	return slices.Contains(allowed, "*") || slices.Contains(allowed, tenant)
}
