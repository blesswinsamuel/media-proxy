package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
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
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
)

const immutableCacheControl = "public, max-age=31536000, immutable"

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
	processingWeightInUse = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "media_proxy_processing_weight_in_use",
		Help: "Current weighted processing units in use",
	})
	cacheHitsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "media_proxy_cache_hits_total",
		Help: "Total cache hits by cache tier",
	}, []string{"cache"})
	cacheMissesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "media_proxy_cache_misses_total",
		Help: "Total cache misses by cache tier",
	}, []string{"cache"})
)

type ServerConfig struct {
	Host                 string
	Port                 string
	MetricsPort          string
	Secret               string
	EnableUnsafe         bool
	Concurrency          int
	RevalidationTTL      time.Duration
	StaleWhileRevalidate bool
	AsyncAvif            bool
	MetadataMemCacheSize int64
}

type avifJob struct {
	mediaPath       string
	params          mediaprocessor.TransformOptions
	resultKeyHashed string
}

type server struct {
	mediaProcessor     *mediaprocessor.MediaProcessor
	loader             loader.Loader
	config             ServerConfig
	srv                *http.Server
	metricsSrv         *http.Server
	maxConnectionCount int
	loaderCache        cache.Cache
	metadataCache      cache.Cache
	resultCache        cache.Cache

	processSem    *semaphore.Weighted
	processBudget int64
	metadataLRU   *cache.MemLRU

	originalSF singleflight.Group
	revalSF    singleflight.Group
	resultSF   singleflight.Group
	metadataSF singleflight.Group

	avifQueue   chan avifJob
	avifMu      sync.Mutex
	avifPending map[string]struct{}

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWg     sync.WaitGroup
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

	processBudget := int64(max(1, config.Concurrency)) * 2
	bgCtx, bgCancel := context.WithCancel(context.Background())

	s := &server{
		config:             config,
		mediaProcessor:     mediaProcessor,
		loader:             loader,
		srv:                srv,
		maxConnectionCount: config.Concurrency,
		loaderCache:        loaderCache,
		metadataCache:      metadataCache,
		resultCache:        resultCache,
		processSem:         semaphore.NewWeighted(processBudget),
		processBudget:      processBudget,
		metadataLRU:        cache.NewMemLRU(config.MetadataMemCacheSize),
		bgCtx:              bgCtx,
		bgCancel:           bgCancel,
	}

	if _, isNoop := resultCache.(*cache.NoopCache); config.AsyncAvif && !isNoop && resultCache != nil {
		s.avifQueue = make(chan avifJob, 64)
		s.avifPending = make(map[string]struct{})
		s.bgWg.Add(1)
		go s.avifWorker()
	}

	// Note: no global router throttle — cache hits and raw streams bypass the
	// processing semaphore and serve concurrently at full speed.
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

func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *statusWriter) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(w.ResponseWriter, r)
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
	metricsMux := chi.NewRouter()
	metricsMux.HandleFunc("/health", s.health)
	metricsMux.Handle("/metrics", promhttp.Handler())
	s.metricsSrv = &http.Server{
		Addr:              ":" + s.config.MetricsPort,
		Handler:           metricsMux,
		ReadTimeout:       5 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Info().Msgf("Server listening on port %s", s.srv.Addr)
		if err := s.srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("")
		}
	}()
	go func() {
		log.Info().Msgf("Metrics server listening on port %s", s.metricsSrv.Addr)
		if err := s.metricsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("")
		}
	}()
}

func (s *server) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.srv != nil {
		_ = s.srv.Shutdown(ctx)
	}
	if s.metricsSrv != nil {
		_ = s.metricsSrv.Shutdown(ctx)
	}
	if s.bgCancel != nil {
		s.bgCancel()
	}
	done := make(chan struct{})
	go func() {
		s.bgWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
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

func writeRequestError(w http.ResponseWriter, err error) {
	if errors.Is(err, mediaprocessor.ErrImageTooLarge) {
		http.Error(w, "Image exceeds maximum allowed dimensions", http.StatusUnprocessableEntity)
		return
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		http.Error(w, httpErr.Message, httpErr.Code)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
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

func (s *server) workContext(reqCtx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	base := context.WithoutCancel(reqCtx)
	if s.bgCtx != nil {
		ctx, cancel := context.WithTimeout(base, timeout)
		stop := context.AfterFunc(s.bgCtx, cancel)
		return ctx, func() {
			stop()
			cancel()
		}
	}
	return context.WithTimeout(base, timeout)
}

func (s *server) transformWeight(mediaPath string, params *mediaprocessor.TransformOptions) int64 {
	if params.OutputFormat == "avif" || params.Read.Dpi > 0 || params.Read.Page > 0 || strings.HasSuffix(strings.ToLower(mediaPath), ".pdf") {
		return 4
	}
	if params.OutputFormat == "png" || params.Resize == nil || params.Resize.Width > 1200 || params.Resize.Height > 1200 {
		return 2
	}
	return 1
}

func (s *server) metadataWeight(params *mediaprocessor.MetadataOptions) int64 {
	if params.Read.Dpi > 0 || params.Read.Page > 0 {
		return 2
	}
	return 1
}

func (s *server) acquireProcessSlot(ctx context.Context, weight int64) (func(), error) {
	if s.processSem == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := weight
	if w < 1 {
		w = 1
	}
	if s.processBudget > 0 && w > s.processBudget {
		w = s.processBudget
	}
	if err := s.processSem.Acquire(ctx, w); err != nil {
		return nil, err
	}
	processingWeightInUse.Add(float64(w))
	return func() {
		processingWeightInUse.Sub(float64(w))
		s.processSem.Release(w)
	}, nil
}

type originalSource struct {
	FilePath string
	Data     []byte
	shared   bool
}

func (o originalSource) Release() {
	if o.Data != nil && !o.shared {
		cache.PutBuf(o.Data)
	}
}

func (s *server) fetchAndCacheOriginalToDisk(ctx context.Context, mediaPath, key string, sc cache.StreamCache, mc cache.MetaCache, hasMeta bool) error {
	revalidationEnabled := s.config.RevalidationTTL > 0
	meta, err := s.loader.GetMediaToWriter(ctx, mediaPath, "", "", func() (io.WriteCloser, error) {
		return sc.NewWriter(key)
	})
	if err != nil {
		return NewHTTPError(http.StatusInternalServerError, "Failed to fetch image", err)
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
	return nil
}

func (s *server) revalidateOriginalToDisk(ctx context.Context, mediaPath, key string, sc cache.StreamCache, mc cache.MetaCache, meta cache.OriginalMeta) error {
	newMeta, err := s.loader.GetMediaToWriter(ctx, mediaPath, meta.ETag, meta.LastModified, func() (io.WriteCloser, error) {
		return sc.NewWriter(key)
	})
	if errors.Is(err, loader.ErrNotModified) {
		meta.FreshUntil = time.Now().Add(s.config.RevalidationTTL).Unix()
		if err := cache.SetOriginalMeta(mc, key, meta); err != nil {
			log.Warn().Err(err).Msg("Failed to update original meta after revalidation")
		}
		log.Debug().Str("mediaPath", mediaPath).Msg("Upstream revalidation: not modified")
		return nil
	}
	if err != nil {
		log.Warn().Err(err).Msg("Failed to revalidate with upstream, serving stale entry")
		return nil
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
		if err := cache.SetOriginalMeta(mc, key, cache.OriginalMeta{}); err != nil {
			log.Warn().Err(err).Msg("Failed to clear original meta")
		}
	}
	return nil
}

func (s *server) revalidateOriginalAsync(mediaPath, key string, sc cache.StreamCache, mc cache.MetaCache, meta cache.OriginalMeta) {
	if s.bgCtx != nil && s.bgCtx.Err() != nil {
		return
	}
	s.bgWg.Add(1)
	go func() {
		defer s.bgWg.Done()
		_, _, _ = s.revalSF.Do(key, func() (any, error) {
			base := s.bgCtx
			if base == nil {
				base = context.Background()
			}
			ctx, cancel := context.WithTimeout(base, 20*time.Second)
			defer cancel()
			return nil, s.revalidateOriginalToDisk(ctx, mediaPath, key, sc, mc, meta)
		})
	}()
}

// getOriginalSource returns either a direct disk path (when backed by a
// FilePathCache + StreamCache, avoiding buffering into Go memory) or an
// in-memory byte slice for non-file caches (e.g. NoopCache).
func (s *server) getOriginalSource(ctx context.Context, mediaPath string) (originalSource, error) {
	key := cache.Sha256Hash(mediaPath)
	mc, hasMeta := s.loaderCache.(cache.MetaCache)
	revalidationEnabled := s.config.RevalidationTTL > 0

	fpc, isFileCache := s.loaderCache.(cache.FilePathCache)
	sc, isStreamCache := s.loaderCache.(cache.StreamCache)

	if isFileCache && isStreamCache {
		fp, err := fpc.GetPath(key)
		if err != nil {
			return originalSource{}, NewHTTPError(http.StatusInternalServerError, "Failed to fetch from cache", err)
		}
		if fp != "" {
			if !hasMeta || !revalidationEnabled {
				cacheHitsTotal.WithLabelValues("original").Inc()
				return originalSource{FilePath: fp}, nil
			}
			meta, err := cache.GetOriginalMeta(mc, key)
			if err != nil {
				log.Warn().Err(err).Msg("Failed to read original meta")
				meta = cache.OriginalMeta{}
			}
			hasValidators := meta.ETag != "" || meta.LastModified != ""
			fresh := meta.FreshUntil > time.Now().Unix()
			if fresh || !hasValidators {
				cacheHitsTotal.WithLabelValues("original").Inc()
				return originalSource{FilePath: fp}, nil
			}
			if s.config.StaleWhileRevalidate {
				cacheHitsTotal.WithLabelValues("original").Inc()
				s.revalidateOriginalAsync(mediaPath, key, sc, mc, meta)
				return originalSource{FilePath: fp}, nil
			}

			// Synchronous revalidation (coalesced via singleflight)
			wctx, cancel := s.workContext(ctx, 25*time.Second)
			defer cancel()
			v, err, _ := s.originalSF.Do("reval:"+key, func() (any, error) {
				if err := s.revalidateOriginalToDisk(wctx, mediaPath, key, sc, mc, meta); err != nil {
					return "", err
				}
				return fpc.GetPath(key)
			})
			if err != nil {
				return originalSource{}, err
			}
			if newPath, _ := v.(string); newPath != "" {
				fp = newPath
			}
			return originalSource{FilePath: fp}, nil
		}

		// Cache miss: coalesce concurrent fetches and stream straight to disk
		cacheMissesTotal.WithLabelValues("original").Inc()
		if err := ctx.Err(); err != nil {
			return originalSource{}, err
		}
		wctx, cancel := s.workContext(ctx, 25*time.Second)
		defer cancel()
		v, err, _ := s.originalSF.Do(key, func() (any, error) {
			if existing, err := fpc.GetPath(key); err == nil && existing != "" {
				return existing, nil
			}
			if err := s.fetchAndCacheOriginalToDisk(wctx, mediaPath, key, sc, mc, hasMeta); err != nil {
				return "", err
			}
			newPath, err := fpc.GetPath(key)
			if err != nil {
				return "", NewHTTPError(http.StatusInternalServerError, "Failed to fetch from cache", err)
			}
			return newPath, nil
		})
		if err != nil {
			return originalSource{}, err
		}
		return originalSource{FilePath: v.(string)}, nil
	}

	// Non-file cache path (e.g. NoopCache): coalesce in-memory upstream fetches
	if hasMeta {
		cached, err := s.loaderCache.Get(key)
		if err != nil {
			return originalSource{}, NewHTTPError(http.StatusInternalServerError, "Failed to fetch from cache", err)
		}
		if cached != nil {
			cacheHitsTotal.WithLabelValues("original").Inc()
			return originalSource{Data: cached}, nil
		}
	}

	cacheMissesTotal.WithLabelValues("original").Inc()
	if err := ctx.Err(); err != nil {
		return originalSource{}, err
	}
	wctx, cancel := s.workContext(ctx, 25*time.Second)
	defer cancel()
	v, err, shared := s.originalSF.Do(key, func() (any, error) {
		data, meta, err := s.loader.GetMedia(wctx, mediaPath)
		if err != nil {
			return nil, NewHTTPError(http.StatusInternalServerError, "Failed to fetch image", err)
		}
		if err := s.loaderCache.Put(key, data); err != nil {
			return nil, NewHTTPError(http.StatusInternalServerError, "Failed to store in cache", err)
		}
		if hasMeta && revalidationEnabled && meta != nil {
			_ = cache.SetOriginalMeta(mc, key, cache.OriginalMeta{
				ETag:         meta.ETag,
				LastModified: meta.LastModified,
				FreshUntil:   time.Now().Add(s.config.RevalidationTTL).Unix(),
			})
		}
		return data, nil
	})
	if err != nil {
		return originalSource{}, err
	}
	return originalSource{Data: v.([]byte), shared: shared}, nil
}

// getOriginalImage returns the original bytes for the given media path.
// Retained for callers/tests expecting the raw slice; production handlers use
// getOriginalSource to stream from disk without buffering into Go memory.
func (s *server) getOriginalImage(ctx context.Context, mediaPath string) ([]byte, error) {
	src, err := s.getOriginalSource(ctx, mediaPath)
	if err != nil {
		return nil, err
	}
	if src.FilePath != "" {
		return os.ReadFile(src.FilePath)
	}
	return src.Data, nil
}

func contentTypeForFormat(format string) string {
	switch format {
	case "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "avif":
		return "image/avif"
	case "webp":
		return "image/webp"
	case "apng":
		return "image/apng"
	default:
		return "application/octet-stream"
	}
}

// serveCachedFile streams a cached result directly from reader using
// http.ServeContent (enabling kernel sendfile(2), Range requests, and ETag/304
// revalidation).
func serveCachedFile(w http.ResponseWriter, r *http.Request, reader cache.ReadSeekCloserAt, contentType, etag, cacheControl string, varyAccept bool) bool {
	defer reader.Close()
	var modTime time.Time
	if st, ok := reader.(interface{ Stat() (os.FileInfo, error) }); ok {
		if info, err := st.Stat(); err == nil {
			if info.Size() == 0 {
				return false
			}
			modTime = info.ModTime()
		}
	}
	if cacheControl == "" {
		cacheControl = immutableCacheControl
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	if etag != "" {
		w.Header().Set("ETag", `"`+etag+`"`)
	}
	if varyAccept {
		w.Header().Add("Vary", "Accept")
	}
	http.ServeContent(w, r, "", modTime, reader)
	return true
}

func (s *server) validateSignature(signature string, imagePath string) bool {
	hash := hmac.New(sha256.New, []byte(s.config.Secret))
	hash.Write([]byte(imagePath))
	expectedHash := base64.URLEncoding.EncodeToString(hash.Sum(nil))
	return hmac.Equal([]byte(expectedHash), []byte(signature))
}
