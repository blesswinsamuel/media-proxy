package main

import (
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"

	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/config"
	"github.com/blesswinsamuel/media-proxy/internal/loader"
	"github.com/blesswinsamuel/media-proxy/internal/mediaprocessor"
	"github.com/blesswinsamuel/media-proxy/internal/server"
	"github.com/davidbyttow/govips/v2/vips"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
)

// NewLogger creates a new logger based on the current configuration
func NewLogger(logLevel string) zerolog.Logger {
	// Setup logger
	log := zerolog.New(os.Stderr).With().Timestamp().Logger()
	ll, err := zerolog.ParseLevel(logLevel)
	if err != nil {
		ll = zerolog.DebugLevel
	}
	return log.With().Logger().Level(ll)
}

func main() {
	config, err := config.ParseConfig(nil)
	if err != nil {
		log := NewLogger(zerolog.DebugLevel.String())
		log.Fatal().Err(err).Msg("failed to parse config")
	}

	// Setup logger
	log := NewLogger(config.LogLevel)

	// Perform config validation
	config.Validate()

	// Set up libvips concurrency level
	if limit, err := config.MemLimitBytes(); err != nil {
		log.Warn().Err(err).Msg("failed to parse go-mem-limit, ignoring")
	} else if limit > 0 {
		debug.SetMemoryLimit(limit)
		log.Info().Msgf("Go soft memory limit set to %d bytes", limit)
	}
	log.Info().Int("concurrency", config.VipsConcurrency).Msg("Setting libvips concurrency level")
	debugEnabled := config.LogLevel == "debug" || config.LogLevel == "trace"
	vips.LoggingSettings(func(messageDomain string, messageLevel vips.LogLevel, message string) {
		var messageLevelDescription string
		switch messageLevel {
		case vips.LogLevelError:
			messageLevelDescription = "error"
		case vips.LogLevelCritical:
			messageLevelDescription = "critical"
		case vips.LogLevelWarning:
			messageLevelDescription = "warning"
		case vips.LogLevelMessage:
			messageLevelDescription = "message"
		case vips.LogLevelInfo:
			messageLevelDescription = "info"
		case vips.LogLevelDebug:
			messageLevelDescription = "debug"
		}
		log.Debug().Str("domain", messageDomain).Str("level", messageLevelDescription).Msg(message)
	}, vips.LogLevelWarning)
	vips.Startup(&vips.Config{
		// https://www.libvips.org/API/current/VipsOperation.html#vips-concurrency-set
		ConcurrencyLevel: config.VipsConcurrency,
		// https://www.libvips.org/API/current/VipsOperation.html#vips-cache-set-max-files
		MaxCacheFiles: 0,
		// https://www.libvips.org/API/current/VipsOperation.html#vips-cache-set-max-mem
		MaxCacheMem: 0,
		// https://www.libvips.org/API/current/VipsOperation.html#vips-cache-set-max
		MaxCacheSize: 0,
		// https://www.libvips.org/API/current/libvips-vips.html#vips-leak-set
		ReportLeaks: debugEnabled,
		// https://www.libvips.org/API/current/VipsOperation.html#vips-cache-set-trace
		// CacheTrace       :
		CollectStats: debugEnabled,
	})
	defer vips.Shutdown()

	prometheus.MustRegister(mediaprocessor.NewVipsPrometheusCollector())

	maxCacheSize, err := config.MaxCacheSizeBytes()
	if err != nil {
		log.Warn().Err(err).Msg("failed to parse cache-max-size, ignoring")
		maxCacheSize = 0
	}
	metadataMemCacheSize, err := config.MetadataMemCacheSizeBytes()
	if err != nil {
		log.Warn().Err(err).Msg("failed to parse metadata-mem-cache-size, ignoring")
		metadataMemCacheSize = 0
	}
	cacheOptions := cache.FsCacheOptions{
		TTL:           config.CacheTTL,
		MaxSize:       maxCacheSize,
		SweepInterval: config.CacheSweepInterval,
		TouchInterval: config.CacheTouchInterval,
	}

	var loaderCache, metadataCache, resultCache cache.Cache
	if config.EnableLoaderCache.Value {
		loaderCache = cache.NewFsCache(filepath.Join(config.CacheDir, "original"), cacheOptions)
	} else {
		loaderCache = cache.NewNoopCache()
	}
	if config.EnableResultCache.Value {
		metadataCache = cache.NewFsCache(filepath.Join(config.CacheDir, "metadata"), cacheOptions)
		resultCache = cache.NewFsCache(filepath.Join(config.CacheDir, "result"), cacheOptions)
	} else {
		metadataCache = cache.NewNoopCache()
		resultCache = cache.NewNoopCache()
	}
	defer func() {
		for _, c := range []cache.Cache{loaderCache, metadataCache, resultCache} {
			if s, ok := c.(interface{ Stop() }); ok {
				s.Stop()
			}
		}
	}()

	mediaProcessor := mediaprocessor.NewMediaProcessor(mediaprocessor.MediaProcessorConfig{
		AvifEffort:     config.AvifEffort,
		AvifQuality:    config.AvifQuality,
		MaxInputPixels: config.MaxInputPixels,
		StripMetadata:  config.StripMetadata.Value,
	})
	loader := loader.NewHTTPLoader(config.BaseURL)

	server := server.NewServer(server.ServerConfig{
		Host:                 config.Host,
		Port:                 config.Port,
		MetricsPort:          config.MetricsPort,
		Secret:               config.Secret,
		EnableUnsafe:         bool(config.EnableUnsafe.Value),
		Concurrency:          config.Concurrency,
		RevalidationTTL:      config.RevalidationTTL,
		StaleWhileRevalidate: config.StaleWhileRevalidate.Value,
		AsyncAvif:            config.AsyncAvif.Value,
		MetadataMemCacheSize: metadataMemCacheSize,
	}, mediaProcessor, loader, loaderCache, metadataCache, resultCache)

	// Start the server
	server.Start()

	// graceful shutdown
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	log.Info().Msg("Shutting down...")
	server.Stop()
}
