package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadBytes_DefaultsAndTypes(t *testing.T) {
	yaml := `
auth:
  master_secrets:
    - "super-secret-master"
  revoked:
    - "bad:v1"
sources:
  uploads:
    type: s3
    allowed_tenants: ["acme"]
    bucket: "acme-bucket"
  cms:
    type: http
    allowed_tenants: ["*"]
    base_url: "https://cms.example.com/assets"
  local:
    type: fs
    allowed_tenants: ["acme"]
    root: "/tmp"
dynamic_urls:
  max_source_bytes: "25MiB"
  connect_timeout: "2s"
cache:
  l1:
    max_size: "5GiB"
    touch_interval: "15m"
    metadata_mem_size: "16MiB"
`
	cfg, err := LoadBytes([]byte(yaml))
	if err != nil {
		t.Fatalf("LoadBytes failed: %v", err)
	}
	if cfg.Server.Port != 8080 || cfg.Server.MetricsPort != 8081 {
		t.Fatalf("unexpected ports: %+v", cfg.Server)
	}
	if cfg.DynamicURLs.MaxSourceBytes != 25<<20 {
		t.Fatalf("expected 25MiB, got %d", cfg.DynamicURLs.MaxSourceBytes)
	}
	if cfg.DynamicURLs.ConnectTimeout.Duration != 2*time.Second {
		t.Fatalf("expected 2s connect timeout, got %v", cfg.DynamicURLs.ConnectTimeout.Duration)
	}
	if cfg.Cache.L1.MaxSize != 5<<30 {
		t.Fatalf("expected 5GiB, got %d", cfg.Cache.L1.MaxSize)
	}
	if cfg.Cache.L1.TouchInterval.Duration != 15*time.Minute {
		t.Fatalf("expected 15m touch_interval, got %v", cfg.Cache.L1.TouchInterval.Duration)
	}
	if cfg.Cache.L1.MetadataMemSize != 16<<20 {
		t.Fatalf("expected 16MiB metadata_mem_size, got %d", cfg.Cache.L1.MetadataMemSize)
	}
	if cfg.Sources["cms"].BaseURL != "https://cms.example.com/assets/" {
		t.Fatalf("expected trailing slash normalized, got %q", cfg.Sources["cms"].BaseURL)
	}
}

func TestLoadBytes_SecretPlaceholders(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "master.key")
	// Include ':', '#', quotes to ensure post-YAML scalar expansion does not break parsing.
	if err := os.WriteFile(secretFile, []byte("sec:ret#\"value\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_MP_TOKEN", "tok-123")

	yaml := `
server:
  admin_token: "${TEST_MP_TOKEN}"
  host: "${TEST_MP_HOST:-127.0.0.1}"
auth:
  master_secrets:
    - "${file:` + secretFile + `}"
`
	cfg, err := LoadBytes([]byte(yaml))
	if err != nil {
		t.Fatalf("LoadBytes failed: %v", err)
	}
	if cfg.Server.AdminToken != "tok-123" {
		t.Fatalf("expected admin_token tok-123, got %q", cfg.Server.AdminToken)
	}
	if cfg.Server.Host != "127.0.0.1" {
		t.Fatalf("expected host fallback 127.0.0.1, got %q", cfg.Server.Host)
	}
	if got := cfg.Auth.MasterSecrets[0]; got != "sec:ret#\"value\"" {
		t.Fatalf("unexpected secret: %q", got)
	}
}

func TestLoadBytes_FailFastValidation(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "missing master secret",
			yaml: "server:\n  port: 8080\n",
			want: "master_secrets",
		},
		{
			name: "missing env placeholder",
			yaml: "auth:\n  master_secrets: [\"${DEFINITELY_MISSING_VAR_XYZ}\"]\n",
			want: "DEFINITELY_MISSING_VAR_XYZ",
		},
		{
			name: "missing secret file",
			yaml: "auth:\n  master_secrets: [\"${file:/nonexistent/secret/file}\"]\n",
			want: "failed to read secret file",
		},
		{
			name: "bad source type",
			yaml: "auth:\n  allow_unsafe: true\nsources:\n  x:\n    type: ftp\n",
			want: "unsupported type",
		},
		{
			name: "l2 enabled without bucket",
			yaml: "auth:\n  allow_unsafe: true\ncache:\n  l2:\n    enabled: true\n",
			want: "cache.l2.bucket",
		},
		{
			name: "watermark missing file and source",
			yaml: "auth:\n  allow_unsafe: true\nwatermarks:\n  logo:\n    allowed_tenants: [\"acme\"]\n",
			want: "specify exactly one of file or source",
		},
		{
			name: "watermark unknown source",
			yaml: "auth:\n  allow_unsafe: true\nwatermarks:\n  logo:\n    source: \"missing/logo.png\"\n",
			want: "unknown source",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadBytes([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestStore_Reload(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("auth:\n  master_secrets: [\"s1\"]\nserver:\n  port: 8080\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.Get().Auth.Revoked) != 0 {
		t.Fatalf("expected 0 revoked")
	}

	// Valid reload
	if err := os.WriteFile(cfgPath, []byte("auth:\n  master_secrets: [\"s1\"]\n  revoked: [\"acme:v1\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reload(); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	if len(store.Get().Auth.Revoked) != 1 || store.Get().Auth.Revoked[0] != "acme:v1" {
		t.Fatalf("unexpected revoked after reload: %v", store.Get().Auth.Revoked)
	}

	// Invalid reload keeps previous valid config intact
	if err := os.WriteFile(cfgPath, []byte("auth:\n  allow_unsafe: false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reload(); err == nil {
		t.Fatal("expected error on invalid config reload")
	}
	if len(store.Get().Auth.Revoked) != 1 {
		t.Fatal("expected previous config to remain active after failed reload")
	}
}
