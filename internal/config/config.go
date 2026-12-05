package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/joho/godotenv"
	"gopkg.in/yaml.v3"
)

// Duration wraps time.Duration with YAML string/number unmarshaling.
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a scalar")
	}
	if value.Tag == "!!int" {
		secs, err := strconv.ParseInt(value.Value, 10, 64)
		if err != nil {
			return err
		}
		d.Duration = time.Duration(secs) * time.Second
		return nil
	}
	s := strings.TrimSpace(value.Value)
	if s == "" || s == "0" {
		d.Duration = 0
		return nil
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	d.Duration = parsed
	return nil
}

// ByteSize wraps int64 byte counts with human-readable YAML parsing (e.g. "50MiB").
type ByteSize int64

func (b *ByteSize) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("byte size must be a scalar")
	}
	parsed, err := ParseBytesValue(value.Value)
	if err != nil {
		return err
	}
	if parsed < 0 {
		return fmt.Errorf("byte size cannot be negative: %q", value.Value)
	}
	*b = ByteSize(parsed)
	return nil
}

// ParseBytesValue parses a byte size string like "512MiB", "1GiB", or "1048576".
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

type Config struct {
	Server      ServerConfig               `yaml:"server"`
	Auth        AuthConfig                 `yaml:"auth"`
	Sources     map[string]SourceConfig    `yaml:"sources"`
	Watermarks  map[string]WatermarkConfig `yaml:"watermarks"`
	DynamicURLs DynamicURLsConfig          `yaml:"dynamic_urls"`
	Cache       CacheConfig                `yaml:"cache"`
	Processing  ProcessingConfig           `yaml:"processing"`
}

type WatermarkConfig struct {
	AllowedTenants []string `yaml:"allowed_tenants"`
	File           string   `yaml:"file"`
	Source         string   `yaml:"source"` // "<source_name>/<path>"
}

type ServerConfig struct {
	Env          string `yaml:"env"`
	Host         string `yaml:"host"`
	Port         int    `yaml:"port"`
	MetricsPort  int    `yaml:"metrics_port"`
	AdminToken   string `yaml:"admin_token"`
	LogLevel     string `yaml:"log_level"`
	ServerTiming bool   `yaml:"server_timing"`
}

type AuthConfig struct {
	AllowUnsafe   bool     `yaml:"allow_unsafe"`
	MasterSecrets []string `yaml:"master_secrets"`
	Revoked       []string `yaml:"revoked"`
	Salt          string   `yaml:"salt"`
}

type SourceConfig struct {
	Type            string            `yaml:"type"` // s3, http, fs
	AllowedTenants  []string          `yaml:"allowed_tenants"`
	Bucket          string            `yaml:"bucket"`
	Region          string            `yaml:"region"`
	Endpoint        string            `yaml:"endpoint"`
	AccessKeyID     string            `yaml:"access_key_id"`
	SecretAccessKey string            `yaml:"secret_access_key"`
	ForcePathStyle  bool              `yaml:"force_path_style"`
	BaseURL         string            `yaml:"base_url"`
	Headers         map[string]string `yaml:"headers"`
	AllowPrivateIPs bool              `yaml:"allow_private_ips"`
	Timeout         Duration          `yaml:"timeout"`
	Root            string            `yaml:"root"`
	FallbackImage   string            `yaml:"fallback_image"`
}

type DynamicURLsConfig struct {
	Enabled            bool     `yaml:"enabled"`
	AllowedHosts       []string `yaml:"allowed_hosts"`
	BlockedHosts       []string `yaml:"blocked_hosts"`
	MaxRedirects       int      `yaml:"max_redirects"`
	MaxSourceBytes     ByteSize `yaml:"max_source_bytes"`
	ConnectTimeout     Duration `yaml:"connect_timeout"`
	HeaderTimeout      Duration `yaml:"header_timeout"`
	TotalTimeout       Duration `yaml:"total_timeout"`
	StripPresignParams bool     `yaml:"strip_presign_params"`
	AllowPrivateIPs    bool     `yaml:"allow_private_ips"`
}

type CacheConfig struct {
	L1           L1CacheConfig      `yaml:"l1"`
	L2           L2CacheConfig      `yaml:"l2"`
	Revalidation RevalidationConfig `yaml:"revalidation"`
}

type L1CacheConfig struct {
	Enabled         bool     `yaml:"enabled"`
	Dir             string   `yaml:"dir"`
	MaxSize         ByteSize `yaml:"max_size"`
	TTL             Duration `yaml:"ttl"`
	SweepInterval   Duration `yaml:"sweep_interval"`
	TouchInterval   Duration `yaml:"touch_interval"`
	MetadataMemSize ByteSize `yaml:"metadata_mem_size"`
}

type L2CacheConfig struct {
	Enabled           bool     `yaml:"enabled"`
	Type              string   `yaml:"type"` // s3
	Bucket            string   `yaml:"bucket"`
	Region            string   `yaml:"region"`
	Endpoint          string   `yaml:"endpoint"`
	AccessKeyID       string   `yaml:"access_key_id"`
	SecretAccessKey   string   `yaml:"secret_access_key"`
	ForcePathStyle    bool     `yaml:"force_path_style"`
	Prefix            string   `yaml:"prefix"`
	CacheOriginals    bool     `yaml:"cache_originals"`
	AsyncWriteWorkers int      `yaml:"async_write_workers"`
	AsyncWriteQueue   int      `yaml:"async_write_queue"`
	Timeout           Duration `yaml:"timeout"`
}

type RevalidationConfig struct {
	TTL                  Duration `yaml:"ttl"`
	StaleWhileRevalidate bool     `yaml:"stale_while_revalidate"`
}

type ProcessingConfig struct {
	Concurrency             int                `yaml:"concurrency"`
	PerTenantConcurrency    int                `yaml:"per_tenant_concurrency"`
	PerOriginFetchLimit     int                `yaml:"per_origin_fetch_limit"`
	VipsConcurrency         int                `yaml:"vips_concurrency"`
	GoMemLimit              ByteSize           `yaml:"go_mem_limit"`
	MaxInputPixels          int64              `yaml:"max_input_pixels"`
	MaxOutputPixels         int64              `yaml:"max_output_pixels"`
	MaxDPI                  int                `yaml:"max_dpi"`
	MaxAnimationFrames      int                `yaml:"max_animation_frames"`
	AsyncAvif               bool               `yaml:"async_avif"`
	StripMetadata           bool               `yaml:"strip_metadata"`
	NeverLargerThanOriginal bool               `yaml:"never_larger_than_original"`
	FallbackImage           string             `yaml:"fallback_image"`
	FallbackOnError         bool               `yaml:"fallback_on_error"`
	ClientHints             bool               `yaml:"client_hints"`
	ClientHintsWidthStep    int                `yaml:"client_hints_width_step"`
	Defaults                ProcessingDefaults `yaml:"defaults"`
}

type ProcessingDefaults struct {
	JpegQuality int `yaml:"jpeg_quality"`
	WebpQuality int `yaml:"webp_quality"`
	WebpEffort  int `yaml:"webp_effort"`
	AvifQuality int `yaml:"avif_quality"`
	AvifEffort  int `yaml:"avif_effort"`
	JxlQuality  int `yaml:"jxl_quality"`
	HeifQuality int `yaml:"heif_quality"`
}

// DefaultConfig returns a Config populated with production-ready defaults.
func DefaultConfig() *Config {
	env := os.Getenv("GO_ENV")
	if env == "" {
		env = "development"
	}
	return &Config{
		Server: ServerConfig{
			Env:          env,
			Host:         "0.0.0.0",
			Port:         8080,
			MetricsPort:  8081,
			LogLevel:     "info",
			ServerTiming: true,
		},
		Auth: AuthConfig{
			Salt: "media-proxy",
		},
		Sources:    make(map[string]SourceConfig),
		Watermarks: make(map[string]WatermarkConfig),
		DynamicURLs: DynamicURLsConfig{
			Enabled:            true,
			MaxRedirects:       3,
			MaxSourceBytes:     50 << 20, // 50 MiB
			ConnectTimeout:     Duration{3 * time.Second},
			HeaderTimeout:      Duration{5 * time.Second},
			TotalTimeout:       Duration{15 * time.Second},
			StripPresignParams: true,
		},
		Cache: CacheConfig{
			L1: L1CacheConfig{
				Enabled:         true,
				Dir:             "/tmp/media-proxy-cache",
				MaxSize:         10 << 30, // 10 GiB
				TTL:             Duration{720 * time.Hour},
				SweepInterval:   Duration{5 * time.Minute},
				TouchInterval:   Duration{30 * time.Minute},
				MetadataMemSize: 32 << 20, // 32 MiB
			},
			L2: L2CacheConfig{
				Type:              "s3",
				Region:            "auto",
				Prefix:            "cache",
				AsyncWriteWorkers: 8,
				AsyncWriteQueue:   256,
				Timeout:           Duration{10 * time.Second},
			},
			Revalidation: RevalidationConfig{
				TTL:                  Duration{time.Hour},
				StaleWhileRevalidate: true,
			},
		},
		Processing: ProcessingConfig{
			Concurrency:             8,
			PerTenantConcurrency:    4,
			PerOriginFetchLimit:     16,
			VipsConcurrency:         1,
			MaxInputPixels:          100_000_000,
			MaxOutputPixels:         25_000_000,
			MaxDPI:                  300,
			MaxAnimationFrames:      150,
			AsyncAvif:               true,
			StripMetadata:           true,
			NeverLargerThanOriginal: true,
			ClientHintsWidthStep:    100,
			Defaults: ProcessingDefaults{
				JpegQuality: 82,
				WebpQuality: 80,
				WebpEffort:  3,
				AvifQuality: 75,
				AvifEffort:  2,
				JxlQuality:  80,
				HeifQuality: 80,
			},
		},
	}
}

// LoadDotEnv loads .env files in development/test environments before config expansion.
func LoadDotEnv() {
	env := os.Getenv("GO_ENV")
	if env == "" {
		env = "development"
	}
	if env == "production" {
		return
	}
	_ = godotenv.Load(".env." + env + ".local")
	if env != "test" {
		_ = godotenv.Load(".env.local")
	}
	_ = godotenv.Load(".env." + env)
	_ = godotenv.Load()
}

// Load reads, expands placeholders, unmarshals, and validates a YAML config file.
func Load(path string) (*Config, error) {
	LoadDotEnv()

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	return LoadBytes(raw)
}

// LoadBytes parses, expands placeholders, and validates raw YAML bytes.
func LoadBytes(raw []byte) (*Config, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("parse YAML: %w", err)
	}
	if err := expandYAMLNode(&root); err != nil {
		return nil, fmt.Errorf("expand placeholders: %w", err)
	}
	cfg := DefaultConfig()
	if len(root.Content) > 0 {
		if err := root.Decode(cfg); err != nil {
			return nil, fmt.Errorf("decode config: %w", err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate checks configuration invariants and normalizes fields.
func (c *Config) Validate() error {
	if c.Server.Port <= 0 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server.port: %d", c.Server.Port)
	}
	if c.Server.MetricsPort < 0 || c.Server.MetricsPort > 65535 {
		return fmt.Errorf("invalid server.metrics_port: %d", c.Server.MetricsPort)
	}
	if !c.Auth.AllowUnsafe && len(c.Auth.MasterSecrets) == 0 {
		return fmt.Errorf("auth.master_secrets must contain at least one secret when auth.allow_unsafe=false")
	}
	for i, s := range c.Auth.MasterSecrets {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("auth.master_secrets[%d] must not be empty", i)
		}
	}
	if c.Auth.Salt == "" {
		c.Auth.Salt = "media-proxy"
	}

	for name, src := range c.Sources {
		if name == "" || strings.ContainsAny(name, "/\\ ") {
			return fmt.Errorf("invalid source name %q", name)
		}
		switch src.Type {
		case "s3":
			if src.Bucket == "" {
				return fmt.Errorf("source %q (s3): bucket is required", name)
			}
			if src.Region == "" {
				src.Region = "us-east-1"
			}
		case "http":
			if src.BaseURL == "" {
				return fmt.Errorf("source %q (http): base_url is required", name)
			}
			u, err := url.Parse(src.BaseURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("source %q (http): invalid base_url %q", name, src.BaseURL)
			}
			src.BaseURL = strings.TrimRight(src.BaseURL, "/") + "/"
		case "fs":
			if src.Root == "" {
				return fmt.Errorf("source %q (fs): root is required", name)
			}
			abs, err := filepath.Abs(src.Root)
			if err != nil {
				return fmt.Errorf("source %q (fs): invalid root %q: %w", name, src.Root, err)
			}
			src.Root = abs
		default:
			return fmt.Errorf("source %q: unsupported type %q (expected s3, http, or fs)", name, src.Type)
		}
		c.Sources[name] = src
	}

	for name, wm := range c.Watermarks {
		if name == "" || strings.ContainsAny(name, "/\\ ,") {
			return fmt.Errorf("invalid watermark name %q", name)
		}
		hasFile := wm.File != ""
		hasSource := wm.Source != ""
		if hasFile == hasSource {
			return fmt.Errorf("watermark %q: specify exactly one of file or source", name)
		}
		if hasSource {
			srcName, itemPath, ok := strings.Cut(strings.TrimPrefix(wm.Source, "/"), "/")
			if !ok || srcName == "" || itemPath == "" {
				return fmt.Errorf("watermark %q: source must be in format \"<source_name>/<path>\"", name)
			}
			if _, exists := c.Sources[srcName]; !exists {
				return fmt.Errorf("watermark %q: unknown source %q", name, srcName)
			}
		}
	}

	if c.Processing.ClientHintsWidthStep <= 0 {
		c.Processing.ClientHintsWidthStep = 100
	}

	if c.Cache.L1.Enabled && c.Cache.L1.Dir == "" {
		return fmt.Errorf("cache.l1.dir is required when cache.l1.enabled=true")
	}
	if c.Cache.L2.Enabled {
		if c.Cache.L2.Type != "" && c.Cache.L2.Type != "s3" {
			return fmt.Errorf("cache.l2.type %q is unsupported (expected s3)", c.Cache.L2.Type)
		}
		if c.Cache.L2.Bucket == "" {
			return fmt.Errorf("cache.l2.bucket is required when cache.l2.enabled=true")
		}
		if c.Cache.L2.AsyncWriteWorkers <= 0 {
			c.Cache.L2.AsyncWriteWorkers = 4
		}
		if c.Cache.L2.AsyncWriteQueue <= 0 {
			c.Cache.L2.AsyncWriteQueue = 128
		}
	}

	if c.Processing.Concurrency <= 0 {
		c.Processing.Concurrency = 1
	}
	if c.Processing.PerTenantConcurrency <= 0 {
		c.Processing.PerTenantConcurrency = c.Processing.Concurrency
	}
	if c.Processing.PerOriginFetchLimit <= 0 {
		c.Processing.PerOriginFetchLimit = 16
	}
	if c.Processing.VipsConcurrency <= 0 {
		c.Processing.VipsConcurrency = 1
	}
	if c.Processing.MaxDPI <= 0 {
		c.Processing.MaxDPI = 300
	}
	if c.Processing.MaxAnimationFrames <= 0 {
		c.Processing.MaxAnimationFrames = 150
	}
	return nil
}

// Store holds the active Config atomically for lock-free reads and safe hot reloads.
type Store struct {
	path    string
	current atomic.Pointer[Config]
	mu      sync.Mutex
}

// NewStore loads the config from path and initializes a Store.
func NewStore(path string) (*Store, error) {
	cfg, err := Load(path)
	if err != nil {
		return nil, err
	}
	s := &Store{path: path}
	s.current.Store(cfg)
	return s, nil
}

// NewStaticStore wraps an in-memory Config in a Store (primarily for tests).
func NewStaticStore(cfg *Config) *Store {
	s := &Store{}
	s.current.Store(cfg)
	return s
}

// Get returns the active configuration snapshot.
func (s *Store) Get() *Config {
	return s.current.Load()
}

// Reload re-reads the config file from disk and atomically swaps it in if valid.
func (s *Store) Reload() (*Config, error) {
	if s.path == "" {
		return s.Get(), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := Load(s.path)
	if err != nil {
		return nil, err
	}
	s.current.Store(cfg)
	return cfg, nil
}
