package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/loader"
	"github.com/blesswinsamuel/media-proxy/internal/mediaprocessor"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"
)

var (
	requestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "media_proxy_request_duration_seconds",
		Help:    "Request duration in seconds",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 5, 10},
	}, []string{"method", "path", "status_code"})
	activeRequests = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "media_proxy_active_requests",
		Help: "Active requests",
	})
	activeConns = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "media_proxy_active_conns",
		Help: "Active connections",
	})
	networkConnsTotal = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "media_proxy_network_conns_count_total",
		Help: "Network connections count",
	}, []string{"state"})
)

type ServerConfig struct {
	Host            string
	Port            string
	MetricsPort     string
	Secret          string
	EnableUnsafe    bool
	Concurrency     int
	RevalidationTTL time.Duration
}

type server struct {
	mediaProcessor     *mediaprocessor.MediaProcessor
	loader             loader.Loader
	config             ServerConfig
	srv                *http.Server
	maxConnectionCount int
	loaderCache        cache.Cache
	metadataCache      cache.Cache
	resultCache        cache.Cache
}

func NewServer(config ServerConfig, mediaProcessor *mediaprocessor.MediaProcessor, loader loader.Loader, loaderCache cache.Cache, metadataCache cache.Cache, resultCache cache.Cache) *server {
	mux := chi.NewRouter()
	srv := &http.Server{
		Addr:              config.Host + ":" + config.Port,
		Handler:           mux,
		ReadTimeout:       5 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       120 * time.Second,
		ConnState: func(c net.Conn, cs http.ConnState) {
			networkConnsTotal.WithLabelValues(cs.String()).Inc()
			switch cs {
			case http.StateNew:
				activeConns.Inc()
			case http.StateHijacked, http.StateClosed:
				activeConns.Dec()
			}
		},
	}
	s := &server{
		config:             config,
		mediaProcessor:     mediaProcessor,
		loader:             loader,
		srv:                srv,
		maxConnectionCount: config.Concurrency,
		loaderCache:        loaderCache,
		metadataCache:      metadataCache,
		resultCache:        resultCache,
	}
	mux.Use(middleware.ThrottleWithOpts(middleware.ThrottleOpts{
		Limit:          s.maxConnectionCount,
		BacklogLimit:   200,
		BacklogTimeout: 60 * time.Second,
	}))
	mux.Use(middleware.RequestID)
	mux.Use(prometheusMiddleware)
	mux.HandleFunc("/{signature}/metadata/*", s.handleMetadataRequest)
	mux.HandleFunc("/{signature}/media/*", s.handleTransformRequest)
	return s
}

type statusWriter struct {
	http.ResponseWriter
	statusCode int
}

func (w *statusWriter) WriteHeader(code int) {
	w.statusCode = code
	w.ResponseWriter.WriteHeader(code)
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func prometheusMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		activeRequests.Inc()
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, statusCode: http.StatusOK}
		next.ServeHTTP(sw, r)
		routePattern := chi.RouteContext(r.Context()).RoutePattern()
		statusCode := strconv.Itoa(sw.statusCode)
		requestDuration.WithLabelValues(r.Method, routePattern, statusCode).Observe(time.Since(start).Seconds())
		activeRequests.Dec()
	})
}

func (s *server) Start() {
	go func() {
		log.Info().Msgf("Server listening on port %s", s.srv.Addr)
		if err := s.srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("")
		}
	}()
	go func() {
		mux := chi.NewRouter()
		mux.HandleFunc("/health", s.health)
		mux.Handle("/metrics", promhttp.Handler())
		srv := &http.Server{
			Addr:              ":" + s.config.MetricsPort,
			Handler:           mux,
			ReadTimeout:       5 * time.Second,
			ReadHeaderTimeout: 5 * time.Second,
			WriteTimeout:      10 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		log.Info().Msgf("Metrics server listening on port %s", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("")
		}
	}()
}

func (s *server) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.srv.Shutdown(ctx)
}

type HTTPError struct {
	Code           int
	Message        string
	OrigError      error
	AdditionalInfo any
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%d: %s: %s", e.Code, e.Message, e.OrigError)
}

func NewHTTPError(code int, message string, err error) *HTTPError {
	return &HTTPError{
		Code:      code,
		Message:   message,
		OrigError: err,
	}
}

type RequestInfo[T any] struct {
	Signature        string
	MediaPath        string
	RequestParamsRaw url.Values
	RequestParams    *T
}

func getRequestInfo[T any](s *server, r *http.Request, requestType string, parseQuery func(query url.Values) (*T, error)) (*RequestInfo[T], error) {
	// validate signature
	signature := chi.URLParam(r, "signature")
	mediaPath := chi.URLParam(r, "*")

	if !s.config.EnableUnsafe {
		mp := requestType + "/" + mediaPath
		if r.URL.RawQuery != "" {
			mp = mp + "?" + r.URL.RawQuery
		}
		if !s.validateSignature(signature, mp) {
			return nil, NewHTTPError(http.StatusForbidden, "Invalid signature", nil)
		}
	}

	mediaPath = strings.TrimSuffix(mediaPath, "/")

	// parse query
	requestParams, err := parseQuery(r.URL.Query())
	if err != nil {
		return nil, NewHTTPError(http.StatusBadRequest, "Failed to parse query", err)
	}

	return &RequestInfo[T]{
		Signature:        signature,
		MediaPath:        mediaPath,
		RequestParams:    requestParams,
		RequestParamsRaw: r.URL.Query(),
	}, nil
}

// getOriginalImage returns the original bytes for the given media path.
// On loader-cache hits, the entry is served as-is while it is fresh; once its
// freshness TTL expires, the upstream is revalidated with a conditional GET
// (ETag/Last-Modified). A 304 refreshes freshness, a 200 replaces the entry,
// and an upstream error falls back to serving the stale entry.
func (s *server) getOriginalImage(ctx context.Context, mediaPath string) ([]byte, error) {
	key := cache.Sha256Hash(mediaPath)
	mc, hasMeta := s.loaderCache.(cache.MetaCache)
	revalidationEnabled := s.config.RevalidationTTL > 0

	if hasMeta {
		cached, err := s.loaderCache.Get(key)
		if err != nil {
			return nil, NewHTTPError(http.StatusInternalServerError, "Failed to fetch from cache", err)
		}
		if cached != nil {
			meta, err := cache.GetOriginalMeta(mc, key)
			if err != nil {
				log.Warn().Err(err).Msg("Failed to read original meta")
				meta = cache.OriginalMeta{}
			}
			hasValidators := meta.ETag != "" || meta.LastModified != ""
			fresh := meta.FreshUntil > time.Now().Unix()
			if fresh || !hasValidators || !revalidationEnabled {
				return cached, nil
			}

			data, newMeta, err := s.loader.GetMediaValidated(ctx, mediaPath, meta.ETag, meta.LastModified)
			if errors.Is(err, loader.ErrNotModified) {
				meta.FreshUntil = time.Now().Add(s.config.RevalidationTTL).Unix()
				if err := cache.SetOriginalMeta(mc, key, meta); err != nil {
					log.Warn().Err(err).Msg("Failed to update original meta after revalidation")
				}
				log.Debug().Str("mediaPath", mediaPath).Msg("Upstream revalidation: not modified")
				return cached, nil
			}
			if err != nil {
				// upstream unavailable: serve the stale entry
				log.Warn().Err(err).Msg("Failed to revalidate with upstream, serving stale entry")
				return cached, nil
			}
			if err := s.loaderCache.Put(key, data); err != nil {
				return nil, NewHTTPError(http.StatusInternalServerError, "Failed to store in cache", err)
			}
			if newMeta != nil {
				if err := cache.SetOriginalMeta(mc, key, cache.OriginalMeta{
					ETag:         newMeta.ETag,
					LastModified: newMeta.LastModified,
					FreshUntil:   time.Now().Add(s.config.RevalidationTTL).Unix(),
				}); err != nil {
					log.Warn().Err(err).Msg("Failed to store original meta")
				}
			} else {
				// upstream stopped sending validators; drop revalidation state
				if err := cache.SetOriginalMeta(mc, key, cache.OriginalMeta{}); err != nil {
					log.Warn().Err(err).Msg("Failed to clear original meta")
				}
			}
			return data, nil
		}
	}

	// cache miss (or no meta support)
	data, meta, err := s.loader.GetMedia(ctx, mediaPath)
	if err != nil {
		return nil, NewHTTPError(http.StatusInternalServerError, "Failed to fetch image", err)
	}
	if err := s.loaderCache.Put(key, data); err != nil {
		return nil, NewHTTPError(http.StatusInternalServerError, "Failed to store in cache", err)
	}
	if hasMeta && revalidationEnabled && meta != nil {
		if err := cache.SetOriginalMeta(mc, key, cache.OriginalMeta{
			ETag:         meta.ETag,
			LastModified: meta.LastModified,
			FreshUntil:   time.Now().Add(s.config.RevalidationTTL).Unix(),
		}); err != nil {
			log.Warn().Err(err).Msg("Failed to store original meta")
		}
	}
	return data, nil
}

func concatenateContentTypeAndData(contentType string, data []byte) []byte {
	sizeBytes := make([]byte, 4, 4+len(contentType)+len(data))
	binary.LittleEndian.PutUint32(sizeBytes, uint32(len(contentType)))
	concatenatedBytes := append(sizeBytes, contentType...)
	concatenatedBytes = append(concatenatedBytes, data...)
	return concatenatedBytes
}

func getContentTypeAndData(concatenatedBytes []byte) (string, []byte) {
	size := binary.LittleEndian.Uint32(concatenatedBytes[:4])
	contentType := string(concatenatedBytes[4 : 4+size])
	data := concatenatedBytes[4+size:]
	return contentType, data
}

// serveCachedResult streams a cached result file (4-byte content-type length
// header + content-type + data) directly from disk. Returns false if the
// cached entry could not be read, so the caller can fall back to the
// buffered path.
//
// Only the data after the header is served: http.ServeContent rewinds a
// ReadSeeker to offset 0 (to size it) before reading, so passing the file
// itself would resend the header as the first body bytes.
func serveCachedResult(w http.ResponseWriter, r *http.Request, reader cache.ReadSeekCloserAt) bool {
	defer reader.Close()
	header := make([]byte, 4)
	if _, err := io.ReadFull(reader, header); err != nil {
		return false
	}
	size := int64(binary.LittleEndian.Uint32(header))
	contentTypeBytes := make([]byte, size)
	if _, err := io.ReadFull(reader, contentTypeBytes); err != nil {
		return false
	}
	end, err := reader.Seek(0, io.SeekEnd)
	if err != nil {
		return false
	}
	offset := 4 + size
	if end <= offset {
		return false
	}
	w.Header().Set("Content-Type", string(contentTypeBytes))
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(reader, offset, end-offset))
	return true
}

func (s *server) validateSignature(signature string, imagePath string) bool {
	hash := hmac.New(sha256.New, []byte(s.config.Secret))
	hash.Write([]byte(imagePath))
	expectedHash := base64.URLEncoding.EncodeToString(hash.Sum(nil))
	return hmac.Equal([]byte(expectedHash), []byte(signature))
}
