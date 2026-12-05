package origin

import (
	"bytes"
	"container/list"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type HTTPLoaderConfig struct {
	BaseURL         string
	Headers         map[string]string
	AllowPrivateIPs bool
	AllowedHosts    []string
	BlockedHosts    []string
	MaxRedirects    int
	MaxSourceBytes  int64
	ConnectTimeout  time.Duration
	HeaderTimeout   time.Duration
	TotalTimeout    time.Duration
	PerHostLimit    int
}

type HTTPLoader struct {
	cfg    HTTPLoaderConfig
	client *http.Client
	host   *hostLimiter
}

func NewHTTPLoader(cfg HTTPLoaderConfig) *HTTPLoader {
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 3 * time.Second
	}
	if cfg.HeaderTimeout <= 0 {
		cfg.HeaderTimeout = 5 * time.Second
	}
	if cfg.TotalTimeout <= 0 {
		cfg.TotalTimeout = 15 * time.Second
	}
	if cfg.MaxRedirects <= 0 {
		cfg.MaxRedirects = 3
	}
	if cfg.MaxSourceBytes <= 0 {
		cfg.MaxSourceBytes = 50 << 20
	}
	if cfg.PerHostLimit <= 0 {
		cfg.PerHostLimit = 16
	}

	tr := &http.Transport{
		Proxy:                 nil, // never route arbitrary URLs through an unvalidated proxy
		DialContext:           SafeDialContext(cfg.AllowPrivateIPs, cfg.ConnectTimeout),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   cfg.ConnectTimeout,
		ResponseHeaderTimeout: cfg.HeaderTimeout,
		ExpectContinueTimeout: time.Second,
	}

	client := &http.Client{
		Timeout:   cfg.TotalTimeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > cfg.MaxRedirects {
				return fmt.Errorf("stopped after %d redirects", cfg.MaxRedirects)
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("%w: redirect to unsupported scheme %q", ErrSSRFBlocked, req.URL.Scheme)
			}
			if !cfg.AllowPrivateIPs && !IsHostAllowed(req.URL.Hostname(), cfg.AllowedHosts, cfg.BlockedHosts) {
				return fmt.Errorf("%w: redirect target host %q not allowed", ErrSSRFBlocked, req.URL.Hostname())
			}
			// Never leak custom auth headers across hosts on redirect.
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
			}
			return nil
		},
	}

	return &HTTPLoader{
		cfg:    cfg,
		client: client,
		host:   newHostLimiter(cfg.PerHostLimit, 1024),
	}
}

func (l *HTTPLoader) Type() string { return "http" }

func (l *HTTPLoader) targetURL(itemPath string) (string, string, error) {
	raw := itemPath
	if l.cfg.BaseURL != "" {
		raw = l.cfg.BaseURL + strings.TrimLeft(itemPath, "/")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", fmt.Errorf("invalid upstream URL: %w", err)
	}
	return u.String(), strings.ToLower(u.Hostname()), nil
}

func (l *HTTPLoader) doGet(ctx context.Context, itemPath string, validators OriginMeta) (*http.Response, func(), error) {
	target, host, err := l.targetURL(itemPath)
	if err != nil {
		return nil, nil, err
	}
	release, err := l.host.acquire(ctx, host)
	if err != nil {
		return nil, nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		release()
		return nil, nil, err
	}
	for k, v := range l.cfg.Headers {
		req.Header.Set(k, v)
	}
	if validators.ETag != "" {
		req.Header.Set("If-None-Match", validators.ETag)
	}
	if validators.LastModified != "" {
		req.Header.Set("If-Modified-Since", validators.LastModified)
	}

	resp, err := l.client.Do(req)
	if err != nil {
		release()
		return nil, nil, err
	}
	return resp, release, nil
}

func mapHTTPStatusError(statusCode int, status string) error {
	switch statusCode {
	case http.StatusNotModified:
		return ErrNotModified
	case http.StatusNotFound, http.StatusGone:
		return fmt.Errorf("%w: %s", ErrNotFound, status)
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: %s", ErrUpstreamForbidden, status)
	default:
		return fmt.Errorf("upstream returned %s", status)
	}
}

func (l *HTTPLoader) FetchToWriter(ctx context.Context, itemPath string, validators OriginMeta, openWriter func() (io.WriteCloser, error)) (*OriginMeta, error) {
	resp, release, err := l.doGet(ctx, itemPath, validators)
	if err != nil {
		return nil, err
	}
	defer release()
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil, ErrNotModified
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4*1024))
		return nil, mapHTTPStatusError(resp.StatusCode, resp.Status)
	}
	if l.cfg.MaxSourceBytes > 0 && resp.ContentLength > l.cfg.MaxSourceBytes {
		return nil, fmt.Errorf("%w: content-length %d > %d", ErrTooLarge, resp.ContentLength, l.cfg.MaxSourceBytes)
	}

	w, err := openWriter()
	if err != nil {
		return nil, err
	}
	discard := func() {
		if d, ok := w.(interface{ Discard() }); ok {
			d.Discard()
		} else {
			_ = w.Close()
		}
	}

	limit := l.cfg.MaxSourceBytes + 1
	written, err := io.Copy(w, io.LimitReader(resp.Body, limit))
	if err != nil {
		discard()
		return nil, fmt.Errorf("stream upstream body: %w", err)
	}
	if l.cfg.MaxSourceBytes > 0 && written > l.cfg.MaxSourceBytes {
		discard()
		return nil, fmt.Errorf("%w: body exceeded %d bytes", ErrTooLarge, l.cfg.MaxSourceBytes)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("commit upstream body: %w", err)
	}

	return &OriginMeta{
		ETag:          resp.Header.Get("ETag"),
		LastModified:  resp.Header.Get("Last-Modified"),
		ContentType:   resp.Header.Get("Content-Type"),
		ContentLength: written,
	}, nil
}

func (l *HTTPLoader) OpenStream(ctx context.Context, itemPath string) (io.ReadCloser, *OriginMeta, error) {
	resp, release, err := l.doGet(ctx, itemPath, OriginMeta{})
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		release()
		return nil, nil, mapHTTPStatusError(resp.StatusCode, resp.Status)
	}
	if l.cfg.MaxSourceBytes > 0 && resp.ContentLength > l.cfg.MaxSourceBytes {
		resp.Body.Close()
		release()
		return nil, nil, fmt.Errorf("%w: content-length %d > %d", ErrTooLarge, resp.ContentLength, l.cfg.MaxSourceBytes)
	}

	ct := resp.Header.Get("Content-Type")
	var reader io.Reader = io.LimitReader(resp.Body, l.cfg.MaxSourceBytes)
	if ct == "" || ct == "application/octet-stream" {
		head := make([]byte, 512)
		n, _ := io.ReadFull(reader, head)
		head = head[:n]
		ct = http.DetectContentType(head)
		reader = io.MultiReader(bytes.NewReader(head), reader)
	}
	meta := &OriginMeta{
		ETag:          resp.Header.Get("ETag"),
		LastModified:  resp.Header.Get("Last-Modified"),
		ContentType:   ct,
		ContentLength: resp.ContentLength,
	}
	return &streamCloser{
		Reader: reader,
		closeFn: func() error {
			err := resp.Body.Close()
			release()
			return err
		},
	}, meta, nil
}

type streamCloser struct {
	io.Reader
	closeFn func() error
}

func (s *streamCloser) Close() error {
	return s.closeFn()
}

type hostLimiterEntry struct {
	host string
	sem  chan struct{}
}

// hostLimiter bounds concurrent upstream fetches per origin hostname using a
// bounded LRU so high host cardinality never leaks memory.
type hostLimiter struct {
	perHost int
	maxKeys int
	mu      sync.Mutex
	ll      *list.List
	items   map[string]*list.Element
}

func newHostLimiter(perHost, maxKeys int) *hostLimiter {
	return &hostLimiter{
		perHost: max(1, perHost),
		maxKeys: max(16, maxKeys),
		ll:      list.New(),
		items:   make(map[string]*list.Element),
	}
}

func (h *hostLimiter) acquire(ctx context.Context, host string) (func(), error) {
	h.mu.Lock()
	var sem chan struct{}
	if elem, ok := h.items[host]; ok {
		h.ll.MoveToFront(elem)
		sem = elem.Value.(*hostLimiterEntry).sem
	} else {
		sem = make(chan struct{}, h.perHost)
		elem := h.ll.PushFront(&hostLimiterEntry{host: host, sem: sem})
		h.items[host] = elem
		for h.ll.Len() > h.maxKeys {
			back := h.ll.Back()
			if back == nil {
				break
			}
			h.ll.Remove(back)
			delete(h.items, back.Value.(*hostLimiterEntry).host)
		}
	}
	h.mu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
