package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/jessevdk/go-flags"
	"github.com/joho/godotenv"
)

// https://github.com/jessevdk/go-flags/issues/80#issuecomment-46948148
type Boolean struct{ Value bool }

func (b *Boolean) UnmarshalFlag(value string) error {
	bl, err := strconv.ParseBool(value)
	*b = Boolean{bl}
	return err
}

func (b Boolean) MarshalFlag() string {
	return strconv.FormatBool(b.Value)
}

// Config holds the runtime application config
type Config struct {
	Env string `long:"env" env:"GO_ENV" default:"development"`

	LogLevel string `long:"log-level" env:"LOG_LEVEL" default:"info" choice:"trace" choice:"debug" choice:"info" choice:"warn" choice:"error" choice:"fatal" choice:"panic" description:"Log level"`

	Config      func(s string) error `long:"config" env:"CONFIG" description:"Path to config file" json:"-"`
	Host        string               `long:"host" env:"HOST" default:"localhost" description:"Host to listen on"`
	Port        string               `long:"port" env:"PORT" default:"8080" description:"Port to listen on"`
	MetricsPort string               `long:"metrics-port" env:"METRICS_PORT" default:"8081" description:"Metrics port to listen on"`

	BaseURL            string        `long:"base-url" env:"BASE_URL" default:"" description:"Base URL"`
	EnableLoaderCache  Boolean       `long:"enable-loader-cache" env:"ENABLE_LOADER_CACHE" default:"true" description:"Enable loader cache"`
	EnableResultCache  Boolean       `long:"enable-result-cache" env:"ENABLE_RESULT_CACHE" default:"true" description:"Enable result cache"`
	CacheDir             string        `long:"cache-dir" env:"CACHE_DIR" default:"/tmp/cache" description:"Cache directory"`
	CacheTTL             time.Duration `long:"cache-ttl" env:"CACHE_TTL" default:"720h" description:"Cache entry TTL, e.g. 24h (0 = no TTL)"`
	CacheMaxSize         string        `long:"cache-max-size" env:"CACHE_MAX_SIZE" default:"0" description:"Max total cache size, e.g. 10GiB (0 = unlimited)"`
	CacheSweepInterval   time.Duration `long:"cache-sweep-interval" env:"CACHE_SWEEP_INTERVAL" default:"1m" description:"Cache sweeper interval"`
	CacheTouchInterval   time.Duration `long:"cache-touch-interval" env:"CACHE_TOUCH_INTERVAL" default:"30m" description:"Minimum age before cache reads refresh mtime"`
	RevalidationTTL      time.Duration `long:"revalidation-ttl" env:"UPSTREAM_REVALIDATION_TTL" default:"1h" description:"How long cached originals stay fresh before revalidating with the upstream (0 = never revalidate)"`
	StaleWhileRevalidate Boolean       `long:"stale-while-revalidate" env:"STALE_WHILE_REVALIDATE" default:"true" description:"Serve stale cached originals immediately while revalidating in the background"`
	AsyncAvif            Boolean       `long:"async-avif" env:"ASYNC_AVIF" default:"true" description:"Serve fast WebP on cold negotiated AVIF misses and warm AVIF in the background"`
	EnableUnsafe         Boolean       `long:"enable-unsafe" env:"ENABLE_UNSAFE" default:"false" description:"Enable unsafe operations"`
	Secret               string        `long:"secret" env:"SECRET" default:"" description:"Secret"`

	Concurrency          int    `long:"concurrency" env:"CONCURRENCY" default:"8" description:"Concurrency budget for image processing"`
	VipsConcurrency      int    `long:"vips-concurrency" env:"VIPS_CONCURRENCY" default:"1" description:"libvips concurrency level (threads per image operation)"`
	GoMemLimit           string `long:"go-mem-limit" env:"GOMEMLIMIT" default:"" description:"Go soft memory limit, e.g. 512MiB (sets GOMEMLIMIT)"`
	AvifEffort           int    `long:"avif-effort" env:"AVIF_EFFORT" default:"2" description:"AVIF encode effort (0=fastest, 9=slowest)"`
	AvifQuality          int    `long:"avif-quality" env:"AVIF_QUALITY" default:"80" description:"AVIF quality (1-100)"`
	StripMetadata        Boolean `long:"strip-metadata" env:"STRIP_METADATA" default:"true" description:"Strip non-essential metadata (EXIF/XMP) on export"`
	MaxInputPixels       int64  `long:"max-input-pixels" env:"MAX_INPUT_PIXELS" default:"100000000" description:"Maximum allowed input pixels (0 = unlimited)"`
	MetadataMemCacheSize string `long:"metadata-mem-cache-size" env:"METADATA_MEM_CACHE_SIZE" default:"16MiB" description:"In-memory LRU size for metadata responses (0 = disabled)"`
}

// ParseConfig parses and validates provided configuration into a config object
func ParseConfig(args []string) (*Config, error) {
	if args == nil {
		args = os.Args[1:]
	}
	var config = new(Config)
	config.Env = os.Getenv("GO_ENV")
	if config.Env == "" {
		config.Env = "development"
	}

	_ = godotenv.Load(".env." + config.Env + ".local")
	if config.Env != "test" {
		_ = godotenv.Load(".env.local")
	}
	_ = godotenv.Load(".env." + config.Env)
	_ = godotenv.Load() // The Original .env

	c := &Config{}

	err := c.parseFlags(args)
	if err != nil {
		return c, err
	}

	c.BaseURL = strings.TrimSuffix(c.BaseURL, "/")
	if c.BaseURL != "" {
		c.BaseURL = c.BaseURL + "/"
	}

	return c, nil
}

func (c *Config) parseFlags(args []string) error {
	p := flags.NewParser(c, flags.Default)

	i := flags.NewIniParser(p)
	c.Config = func(s string) error {
		return i.ParseFile(s)
	}

	_, err := p.ParseArgs(args)
	if err != nil {
		return handleFlagError(err)
	}

	return nil
}

func handleFlagError(err error) error {
	flagsErr, ok := err.(*flags.Error)
	if ok && flagsErr.Type == flags.ErrHelp {
		// Library has just printed cli help
		os.Exit(0)
	}

	return err
}

// ParseBytesValue parses a byte size string like "512MiB", "1GiB" or "1048576"
func ParseBytesValue(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty byte size")
	}
	multiplier := int64(1)
	numStr := s
	suffixes := []struct {
		suffix string
		mult   int64
	}{
		{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3},
		{"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}, {"B", 1},
	}
	upper := strings.ToUpper(s)
	for _, suf := range suffixes {
		if strings.HasSuffix(upper, strings.ToUpper(suf.suffix)) {
			multiplier = suf.mult
			numStr = strings.TrimSpace(s[:len(s)-len(suf.suffix)])
			break
		}
	}
	num, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid byte size %q: %w", s, err)
	}
	return int64(num * float64(multiplier)), nil
}

// MemLimitBytes parses the GoMemLimit config value into bytes. Returns 0 if unset.
func (c *Config) MemLimitBytes() (int64, error) {
	if c.GoMemLimit == "" {
		return 0, nil
	}
	return ParseBytesValue(c.GoMemLimit)
}

// MaxCacheSizeBytes parses the CacheMaxSize config value into bytes. Returns 0 if unset.
func (c *Config) MaxCacheSizeBytes() (int64, error) {
	if c.CacheMaxSize == "" {
		return 0, nil
	}
	return ParseBytesValue(c.CacheMaxSize)
}

// MetadataMemCacheSizeBytes parses the MetadataMemCacheSize config value into bytes. Returns 0 if unset.
func (c *Config) MetadataMemCacheSizeBytes() (int64, error) {
	if c.MetadataMemCacheSize == "" {
		return 0, nil
	}
	return ParseBytesValue(c.MetadataMemCacheSize)
}

// Validate validates a config object
func (c *Config) Validate() {
	if !c.EnableUnsafe.Value {
		if c.Secret == "" {
			log.Fatal().Msg("SECRET must be set when ENABLE_UNSAFE=false")
		}
	}
}

func (c Config) String() string {
	jsonConf, _ := json.Marshal(c)
	return string(jsonConf)
}
