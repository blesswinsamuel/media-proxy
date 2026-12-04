package loader

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/rs/zerolog/log"
)

var (
	loaderDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "media_proxy_loader_duration_seconds",
		Help:    "Loader duration in seconds",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 5, 10},
	}, []string{"status_code"})
	loaderResponseSize = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "media_proxy_loader_response_size_bytes",
		Help:    "Loader response size in bytes",
		Buckets: []float64{100, 500, 1000, 5000, 10000, 50000, 100000},
	})
)

const maxResponseBodySize = 100 * 1024 * 1024 // 100 MB

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

type HTTPLoader struct {
	baseURL string
	client  *http.Client
}

func NewHTTPLoader(baseURL string) *HTTPLoader {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 128
	transport.MaxIdleConnsPerHost = 64
	return &HTTPLoader{
		baseURL: baseURL,
		client: &http.Client{
			Timeout:   20 * time.Second,
			Transport: transport,
		},
	}
}

func (l *HTTPLoader) upstreamURL(mediaPath string) (*url.URL, error) {
	upstreamURL, err := url.Parse(fmt.Sprintf("%s%s", l.baseURL, mediaPath))
	if err != nil {
		return nil, fmt.Errorf("failed to parse upstream URL: %w", err)
	}
	return upstreamURL, nil
}

func (l *HTTPLoader) do(ctx context.Context, method string, mediaPath string, validators MediaMeta) (*http.Response, error) {
	upstreamURL, err := l.upstreamURL(mediaPath)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, upstreamURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	if validators.ETag != "" {
		req.Header.Set("If-None-Match", validators.ETag)
	}
	if validators.LastModified != "" {
		req.Header.Set("If-Modified-Since", validators.LastModified)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch image %q: %w", mediaPath, err)
	}
	return resp, nil
}

// metaFromResponse extracts validators from an upstream response.
func metaFromResponse(resp *http.Response) *MediaMeta {
	meta := &MediaMeta{
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
	}
	if meta.ETag == "" && meta.LastModified == "" {
		return nil
	}
	return meta
}

func (l *HTTPLoader) GetMedia(ctx context.Context, mediaPath string) ([]byte, *MediaMeta, error) {
	return l.getMediaWithValidators(ctx, mediaPath, MediaMeta{})
}

func (l *HTTPLoader) GetMediaValidated(ctx context.Context, mediaPath string, etag, lastModified string) ([]byte, *MediaMeta, error) {
	return l.getMediaWithValidators(ctx, mediaPath, MediaMeta{ETag: etag, LastModified: lastModified})
}

func (l *HTTPLoader) getMediaWithValidators(ctx context.Context, mediaPath string, validators MediaMeta) ([]byte, *MediaMeta, error) {
	startTime := time.Now()
	statusCode := 0
	defer func() {
		loaderDuration.WithLabelValues(fmt.Sprintf("%d", statusCode)).Observe(time.Since(startTime).Seconds())
	}()
	log.Debug().Msgf("Fetching image from %s", fmt.Sprintf("%s%s", l.baseURL, mediaPath))

	resp, err := l.do(ctx, http.MethodGet, mediaPath, validators)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	statusCode = resp.StatusCode
	if resp.StatusCode == http.StatusNotModified {
		return nil, nil, ErrNotModified
	}
	if resp.StatusCode != http.StatusOK {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			body = []byte(fmt.Sprintf("failed to read response body: %s", resp.Status))
		}
		return nil, nil, fmt.Errorf("failed to fetch image %q: %s. Body: %q", mediaPath, resp.Status, body)
	}
	bodyBytes, err := cache.ReadAllPooled(io.LimitReader(resp.Body, maxResponseBodySize))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read response body: %w", err)
	}
	loaderResponseSize.Observe(float64(len(bodyBytes)))
	return bodyBytes, metaFromResponse(resp), nil
}

// GetMediaToWriter performs a GET (conditional when validators are non-empty)
// and streams the response body directly into the writer returned by openWriter
// without buffering the full body in memory. Returns ErrNotModified on 304
// without calling openWriter.
func (l *HTTPLoader) GetMediaToWriter(ctx context.Context, mediaPath string, etag, lastModified string, openWriter func() (io.WriteCloser, error)) (*MediaMeta, error) {
	startTime := time.Now()
	statusCode := 0
	defer func() {
		loaderDuration.WithLabelValues(fmt.Sprintf("%d", statusCode)).Observe(time.Since(startTime).Seconds())
	}()
	log.Debug().Msgf("Fetching image from %s%s", l.baseURL, mediaPath)

	resp, err := l.do(ctx, http.MethodGet, mediaPath, MediaMeta{ETag: etag, LastModified: lastModified})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	statusCode = resp.StatusCode
	if resp.StatusCode == http.StatusNotModified {
		return nil, ErrNotModified
	}
	if resp.StatusCode != http.StatusOK {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024))
		if err != nil {
			body = []byte(fmt.Sprintf("failed to read response body: %s", resp.Status))
		}
		return nil, fmt.Errorf("failed to fetch image %q: %s. Body: %q", mediaPath, resp.Status, body)
	}

	w, err := openWriter()
	if err != nil {
		return nil, err
	}

	bufPtr := copyBufPool.Get().(*[]byte)
	written, copyErr := io.CopyBuffer(w, io.LimitReader(resp.Body, maxResponseBodySize), *bufPtr)
	copyBufPool.Put(bufPtr)
	if copyErr != nil {
		if d, ok := w.(interface{ Discard() }); ok {
			d.Discard()
		} else {
			w.Close()
		}
		return nil, fmt.Errorf("failed to stream response body: %w", copyErr)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("failed to commit response body: %w", err)
	}
	loaderResponseSize.Observe(float64(written))
	return metaFromResponse(resp), nil
}

// GetMediaStream streams the upstream response body directly to the response
// writer, sniffing the content type if the upstream does not provide one. The
// body is limited to maxResponseBodySize. cacheWriter, when non-nil, is
// written to in lockstep with the client response and closed (committing the
// cached entry) after the body has been fully consumed.
func (l *HTTPLoader) GetMediaStream(ctx context.Context, mediaPath string, w http.ResponseWriter, cacheWriter io.WriteCloser) error {
	discardCacheWriter := func() {
		if cacheWriter != nil {
			if d, ok := cacheWriter.(interface{ Discard() }); ok {
				d.Discard()
			} else {
				cacheWriter.Close()
			}
		}
	}
	resp, err := l.do(ctx, http.MethodGet, mediaPath, MediaMeta{})
	if err != nil {
		discardCacheWriter()
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		discardCacheWriter()
		return fmt.Errorf("failed to fetch image %q: %s", mediaPath, resp.Status)
	}

	contentType := resp.Header.Get("Content-Type")
	reader := io.Reader(io.LimitReader(resp.Body, maxResponseBodySize))
	if contentType == "" || contentType == "application/octet-stream" {
		// sniff the content type from the first bytes
		head := make([]byte, 512)
		n, _ := io.ReadFull(reader, head)
		head = head[:n]
		contentType = http.DetectContentType(head)
		reader = io.MultiReader(bytes.NewReader(head), reader)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	if resp.ContentLength >= 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", resp.ContentLength))
	}
	w.WriteHeader(http.StatusOK)

	bufPtr := copyBufPool.Get().(*[]byte)
	var copyErr error
	if cacheWriter != nil {
		_, copyErr = io.CopyBuffer(io.MultiWriter(w, cacheWriter), reader, *bufPtr)
		if copyErr != nil {
			// discard the partial cache entry
			if d, ok := cacheWriter.(interface{ Discard() }); ok {
				d.Discard()
			} else {
				cacheWriter.Close()
			}
		} else if err := cacheWriter.Close(); err != nil {
			log.Warn().Err(err).Msg("failed to commit streamed media to cache")
		}
	} else {
		_, copyErr = io.CopyBuffer(w, reader, *bufPtr)
	}
	copyBufPool.Put(bufPtr)
	if copyErr != nil {
		// headers are already written; nothing to recover, just log
		log.Warn().Err(copyErr).Msg("failed to stream media response")
		return nil
	}
	return nil
}
