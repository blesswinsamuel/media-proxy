package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/auth"
	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/config"
	"github.com/blesswinsamuel/media-proxy/internal/origin"
	"github.com/blesswinsamuel/media-proxy/internal/processor"
	"github.com/blesswinsamuel/media-proxy/internal/request"
	"github.com/blesswinsamuel/media-proxy/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"golang.org/x/sync/singleflight"
)

type runtimeState struct {
	cfg      *config.Config
	auth     *auth.Authenticator
	registry *origin.Registry
	proc     *processor.VipsProcessor
	refs     atomic.Int64
}

func (rs *runtimeState) acquire() { rs.refs.Add(1) }
func (rs *runtimeState) release() {
	if rs.refs.Add(-1) == 0 {
		_ = rs.registry.Close()
	}
}

type versionEntry struct {
	version    string
	freshUntil int64
}

type versionIndex struct {
	mu    sync.RWMutex
	items map[string]versionEntry
	max   int
}

func newVersionIndex(maxEntries int) *versionIndex {
	return &versionIndex{
		items: make(map[string]versionEntry),
		max:   max(256, maxEntries),
	}
}

func (v *versionIndex) get(key string) (versionEntry, bool) {
	v.mu.RLock()
	e, ok := v.items[key]
	v.mu.RUnlock()
	return e, ok
}

func (v *versionIndex) set(key string, e versionEntry) {
	v.mu.Lock()
	if len(v.items) >= v.max {
		// Evict a small arbitrary batch to keep bounded without maintaining an extra list.
		count := 0
		for k := range v.items {
			delete(v.items, k)
			count++
			if count >= v.max/8 {
				break
			}
		}
	}
	v.items[key] = e
	v.mu.Unlock()
}

func (v *versionIndex) deletePrefix(prefix string) {
	v.mu.Lock()
	for k := range v.items {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			delete(v.items, k)
		}
	}
	v.mu.Unlock()
}

type avifJob struct {
	tenant        string
	sourceCacheID string
	origKey       string
	originTarget  string
	loader        origin.Loader
	ops           request.TransformOps
	derivedKey    string
	originVersion string
	rt            *runtimeState
}

type Server struct {
	cfgStore     *config.Store
	runtime      atomic.Pointer[runtimeState]
	origCache    cache.Cache
	derivedCache *cache.TieredCache
	metaLRU      *cache.MemLRU
	versions     *versionIndex
	fairSem      *FairSemaphore
	metrics      *telemetry.Metrics
	gatherer     prometheus.Gatherer
	logger       zerolog.Logger

	origSF    singleflight.Group
	revalSF   singleflight.Group
	derivedSF singleflight.Group
	metaSF    singleflight.Group

	avifQueue   chan avifJob
	avifMu      sync.Mutex
	avifPending map[string]struct{}

	srv        *http.Server
	metricsSrv *http.Server

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWg     sync.WaitGroup
}

type Options struct {
	ConfigStore  *config.Store
	OrigCache    cache.Cache
	DerivedCache *cache.TieredCache
	Logger       zerolog.Logger
	Registry     *prometheus.Registry // optional; uses DefaultRegisterer/DefaultGatherer when nil
}

func New(ctx context.Context, opts Options) (*Server, error) {
	cfg := opts.ConfigStore.Get()
	rt, err := buildRuntimeState(ctx, cfg)
	if err != nil {
		return nil, err
	}
	rt.acquire() // baseline ref held by Server until swapped or closed

	var reg prometheus.Registerer = prometheus.DefaultRegisterer
	var gatherer prometheus.Gatherer = prometheus.DefaultGatherer
	if opts.Registry != nil {
		reg = opts.Registry
		gatherer = opts.Registry
	}

	metrics := telemetry.NewMetrics(reg)

	origCache := opts.OrigCache
	if origCache == nil {
		origCache = cache.NewNoopCache()
	}
	derivedCache := opts.DerivedCache
	if derivedCache == nil {
		derivedCache = cache.NewTieredCache(cache.NewNoopCache(), nil)
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())

	s := &Server{
		cfgStore:     opts.ConfigStore,
		origCache:    origCache,
		derivedCache: derivedCache,
		metaLRU:      cache.NewMemLRU(int64(cfg.Cache.L1.MetadataMemSize)),
		versions:     newVersionIndex(16384),
		fairSem:      NewFairSemaphore(cfg.Processing.Concurrency, cfg.Processing.PerTenantConcurrency),
		metrics:      metrics,
		gatherer:     gatherer,
		logger:       opts.Logger,
		bgCtx:        bgCtx,
		bgCancel:     bgCancel,
	}
	s.runtime.Store(rt)

	if cfg.Processing.AsyncAvif {
		s.avifQueue = make(chan avifJob, 64)
		s.avifPending = make(map[string]struct{})
		s.bgWg.Add(1)
		go s.avifWorker()
	}

	return s, nil
}

func buildRuntimeState(ctx context.Context, cfg *config.Config) (*runtimeState, error) {
	reg, err := origin.NewRegistry(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &runtimeState{
		cfg:      cfg,
		auth:     auth.NewAuthenticator(cfg.Auth.MasterSecrets, cfg.Auth.Salt, cfg.Auth.Revoked, cfg.Auth.AllowUnsafe),
		registry: reg,
		proc:     processor.NewVipsProcessor(cfg.Processing),
	}, nil
}

// Reload re-reads config from ConfigStore and swaps authenticator/origins/processor atomically.
func (s *Server) Reload(ctx context.Context) error {
	cfg, err := s.cfgStore.Reload()
	if err != nil {
		return err
	}
	next, err := buildRuntimeState(ctx, cfg)
	if err != nil {
		return err
	}
	next.acquire()
	old := s.runtime.Swap(next)
	if old != nil {
		old.release()
	}
	s.logger.Info().Msg("configuration reloaded")
	return nil
}

func (s *Server) acquireRuntime() *runtimeState {
	for {
		rt := s.runtime.Load()
		rt.acquire()
		if s.runtime.Load() == rt {
			return rt
		}
		rt.release()
	}
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveProxy)
}

func (s *Server) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /ready", s.handleReady)
	mux.Handle("GET /metrics", s.metricsHandler())
	mux.Handle("POST /admin/v1/reload", s.withAdminAuth(http.HandlerFunc(s.handleAdminReload)))
	mux.Handle("POST /admin/v1/purge", s.withAdminAuth(http.HandlerFunc(s.handleAdminPurge)))
	mux.Handle("POST /admin/v1/warm", s.withAdminAuth(http.HandlerFunc(s.handleAdminWarm)))
	return mux
}

func (s *Server) Start() error {
	cfg := s.cfgStore.Get()
	s.srv = &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port),
		Handler:           s.Handler(),
		ReadTimeout:       10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		ConnState: func(_ net.Conn, cs http.ConnState) {
			switch cs {
			case http.StateNew:
				s.metrics.ActiveConns.Inc()
			case http.StateHijacked, http.StateClosed:
				s.metrics.ActiveConns.Dec()
			}
		},
	}

	go func() {
		s.logger.Info().Str("addr", s.srv.Addr).Msg("proxy server listening")
		if err := s.srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			s.logger.Fatal().Err(err).Msg("proxy server failed")
		}
	}()

	if cfg.Server.MetricsPort > 0 {
		s.metricsSrv = &http.Server{
			Addr:              fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.MetricsPort),
			Handler:           s.AdminHandler(),
			ReadTimeout:       10 * time.Second,
			ReadHeaderTimeout: 5 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		go func() {
			s.logger.Info().Str("addr", s.metricsSrv.Addr).Msg("admin/metrics server listening")
			if err := s.metricsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				s.logger.Fatal().Err(err).Msg("admin/metrics server failed")
			}
		}()
	}
	return nil
}

func (s *Server) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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
	s.bgWg.Wait()
	if rt := s.runtime.Swap(nil); rt != nil {
		rt.release()
	}
	_ = s.derivedCache.Close()
	_ = s.origCache.Close()
}
