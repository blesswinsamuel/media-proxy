package main

import (
	"context"
	"encoding/base64"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/blesswinsamuel/media-proxy/internal/auth"
	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/config"
	"github.com/blesswinsamuel/media-proxy/internal/processor"
	"github.com/blesswinsamuel/media-proxy/internal/server"
	"github.com/davidbyttow/govips/v2/vips"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "serve":
			runServe(args[1:])
			return
		case "keygen":
			runKeygen(args[1:])
			return
		case "sign":
			runSign(args[1:])
			return
		case "help", "-h", "--help":
			printUsage()
			return
		default:
			fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", args[0])
			printUsage()
			os.Exit(2)
		}
	}
	runServe(args)
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `media-proxy

Usage:
  media-proxy [serve] --config config.yaml
  media-proxy keygen --config config.yaml --tenant <name> [--version v1]
  media-proxy sign --secret <tenant_secret> --tenant-key <acme:v1> --ops <w=400,f=auto> --source <s/src/path | https://...> [--enc-key <enc_key>]`)
}

func defaultConfigPath() string {
	if p := os.Getenv("CONFIG"); p != "" {
		return p
	}
	return "config.yaml"
}

func newLogger(level string) zerolog.Logger {
	ll, err := zerolog.ParseLevel(level)
	if err != nil {
		ll = zerolog.InfoLevel
	}
	return zerolog.New(os.Stderr).With().Timestamp().Logger().Level(ll)
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to YAML config file")
	_ = fs.Parse(args)

	store, err := config.NewStore(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config %q: %v\n", *cfgPath, err)
		os.Exit(1)
	}
	cfg := store.Get()
	logger := newLogger(cfg.Server.LogLevel)

	if cfg.Processing.GoMemLimit > 0 {
		debug.SetMemoryLimit(int64(cfg.Processing.GoMemLimit))
		logger.Info().Int64("bytes", int64(cfg.Processing.GoMemLimit)).Msg("Go soft memory limit configured")
	}

	debugEnabled := cfg.Server.LogLevel == "debug" || cfg.Server.LogLevel == "trace"
	vips.LoggingSettings(func(domain string, lvl vips.LogLevel, msg string) {
		logger.Debug().Str("domain", domain).Int("level", int(lvl)).Msg(msg)
	}, vips.LogLevelWarning)
	vips.Startup(&vips.Config{
		ConcurrencyLevel: cfg.Processing.VipsConcurrency,
		MaxCacheFiles:    0,
		MaxCacheMem:      0,
		MaxCacheSize:     0,
		ReportLeaks:      debugEnabled,
		CollectStats:     debugEnabled,
	})
	defer vips.Shutdown()

	prometheus.MustRegister(processor.NewVipsPrometheusCollector())

	var origCache cache.Cache = cache.NewNoopCache()
	var l1Derived cache.Cache = cache.NewNoopCache()
	if cfg.Cache.L1.Enabled {
		fsOpts := cache.FsCacheOptions{
			TTL:           cfg.Cache.L1.TTL.Duration,
			MaxSize:       int64(cfg.Cache.L1.MaxSize),
			SweepInterval: cfg.Cache.L1.SweepInterval.Duration,
			TouchInterval: cfg.Cache.L1.TouchInterval.Duration,
			Registerer:    prometheus.DefaultRegisterer,
		}
		origCache, err = cache.NewFsCache(filepath.Join(cfg.Cache.L1.Dir, "original"), fsOpts)
		if err != nil {
			logger.Fatal().Err(err).Msg("failed to initialize l1 original cache")
		}
		l1Derived, err = cache.NewFsCache(filepath.Join(cfg.Cache.L1.Dir, "derived"), fsOpts)
		if err != nil {
			logger.Fatal().Err(err).Msg("failed to initialize l1 derived cache")
		}
	}

	var l2Cache *cache.S3Cache
	ctx := context.Background()
	if cfg.Cache.L2.Enabled {
		l2Cache, err = cache.NewS3Cache(ctx, cfg.Cache.L2, nil)
		if err != nil {
			logger.Fatal().Err(err).Msg("failed to initialize l2 s3 cache")
		}
	}

	srv, err := server.New(ctx, server.Options{
		ConfigStore:  store,
		OrigCache:    origCache,
		DerivedCache: cache.NewTieredCache(l1Derived, l2Cache),
		Logger:       logger,
	})
	if err != nil {
		logger.Fatal().Err(err).Msg("failed to initialize server")
	}
	if err := srv.Start(); err != nil {
		logger.Fatal().Err(err).Msg("failed to start server")
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	for sig := range sigCh {
		if sig == syscall.SIGHUP {
			if err := srv.Reload(ctx); err != nil {
				logger.Error().Err(err).Msg("SIGHUP config reload failed")
			}
			continue
		}
		logger.Info().Str("signal", sig.String()).Msg("shutting down")
		srv.Stop()
		return
	}
}

func runKeygen(args []string) {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to YAML config file")
	masterFlag := fs.String("master-secret", "", "master secret (overrides --config)")
	saltFlag := fs.String("salt", "media-proxy", "HKDF salt (used with --master-secret)")
	tenant := fs.String("tenant", "", "tenant identifier (lowercase alphanumeric, - or _)")
	version := fs.String("version", "v1", "key version suffix (optional)")
	_ = fs.Parse(args)

	if *tenant == "" {
		fmt.Fprintln(os.Stderr, "--tenant is required")
		os.Exit(2)
	}

	var masterSecret, salt string
	if *masterFlag != "" {
		masterSecret = *masterFlag
		salt = *saltFlag
	} else {
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to load config %q: %v\n", *cfgPath, err)
			os.Exit(1)
		}
		if len(cfg.Auth.MasterSecrets) == 0 {
			fmt.Fprintln(os.Stderr, "auth.master_secrets is empty in config")
			os.Exit(1)
		}
		masterSecret = cfg.Auth.MasterSecrets[0]
		salt = cfg.Auth.Salt
	}

	tenantKey := *tenant
	if *version != "" {
		tenantKey = *tenant + ":" + *version
	}
	secret, err := auth.DeriveTenantSecret([]byte(masterSecret), salt, tenantKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to derive secret: %v\n", err)
		os.Exit(1)
	}
	encKey, err := auth.DeriveTenantEncKey([]byte(masterSecret), salt, tenantKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to derive encryption key: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Tenant Key:     %s\n", tenantKey)
	fmt.Printf("Signing Secret: %s\n", auth.FormatSecret(secret))
	fmt.Printf("Encryption Key: %s\n", auth.FormatSecret(encKey))
}

func runSign(args []string) {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	secretStr := fs.String("secret", "", "base64url tenant signing secret (from keygen)")
	encKeyStr := fs.String("enc-key", "", "optional base64url tenant encryption key to encrypt http(s):// sources as /e/...")
	tenantKey := fs.String("tenant-key", "", "tenant key, e.g. acme:v1")
	ops := fs.String("ops", "w=400,f=auto", "transform directives, raw, or meta/<ops>")
	source := fs.String("source", "", "source path (s/src/path) or http(s):// URL (auto-encoded to u/<b64> or e/<b64>)")
	_ = fs.Parse(args)

	if *secretStr == "" || *tenantKey == "" || *source == "" {
		fmt.Fprintln(os.Stderr, "--secret, --tenant-key, and --source are required")
		os.Exit(2)
	}
	secret, err := auth.DecodeSecret(*secretStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --secret: %v\n", err)
		os.Exit(1)
	}

	srcPart := strings.TrimPrefix(*source, "/")
	if strings.HasPrefix(srcPart, "http://") || strings.HasPrefix(srcPart, "https://") {
		if *encKeyStr != "" {
			encKey, err := auth.DecodeSecret(*encKeyStr)
			if err != nil {
				fmt.Fprintf(os.Stderr, "invalid --enc-key: %v\n", err)
				os.Exit(1)
			}
			ct, err := auth.EncryptURL(encKey, srcPart)
			if err != nil {
				fmt.Fprintf(os.Stderr, "failed to encrypt URL: %v\n", err)
				os.Exit(1)
			}
			srcPart = "e/" + ct
		} else {
			srcPart = "u/" + base64.RawURLEncoding.EncodeToString([]byte(srcPart))
		}
	}
	rest := strings.Trim(*ops, "/") + "/" + srcPart
	sig := auth.Sign(secret, *tenantKey, rest)
	fmt.Printf("/%s/%s/%s\n", *tenantKey, sig, rest)
}
