# AGENTS.md

Guidelines for coding agents working in `media-proxy`.

## Architecture & Layout

- `main.go` — CLI entrypoint (`serve`, `keygen`, `sign`) and signal handling (`SIGINT`/`SIGTERM` graceful shutdown, `SIGHUP` config reload).
- `internal/config/` — YAML config loading, `${ENV}` / `${ENV:-default}` / `${file:...}` secret expansion, validation, and atomic hot-reloadable `Store`.
- `internal/auth/` — Zero-DB multi-tenant `HKDF-SHA256` secret derivation, truncated `HMAC-SHA256` verification, master key rotation, revocation, and `exp` expiry enforcement.
- `internal/request/` — Raw `EscapedPath` URL parser (`s/{source}/{path}`, `u/{b64url}`, `plain/{url}`, `raw`, `meta`), transform/meta directive parsing, and presign-stripping cache identity.
- `internal/origin/` — Pluggable origins (`s3`, `http`, `fs` via `os.Root`) with fail-closed `allowed_tenants` ACLs and DNS-pinning SSRF protection (`SafeDialContext`).
- `internal/cache/` — `context.Context`-aware L1 disk LRU/TTL (`FsCache`), `MemLRU` metadata cache, L2 S3/R2 cache with bounded async writes (`S3Cache`), and `TieredCache`.
- `internal/processor/` — `libvips` (`govips`) transform pipeline (EXIF auto-rotate, sRGB ICC normalization, resize/crop/pad/trim/blur/sharpen, smart `f=auto`, SVG passthrough) and single-pass metadata + palette extraction.
- `internal/telemetry/` — Canonical wide-event JSON access logs, Prometheus metrics, and `Server-Timing` header builder.
- `internal/server/` — Proxy HTTP handlers, two-level `FairSemaphore` (per-tenant + global), `singleflight` coalescing, async AVIF worker, and Bearer-protected `/admin/v1/{reload,purge,warm}` endpoints.
- `sdk/go/`, `sdk/ts/` — Zero-dependency signing clients.
- `e2e/` — End-to-end HTTP + origin + cache + admin integration tests.

## Testing Conventions

- **Always use table-driven tests** (`tests := []struct { name string; ... }` with `t.Run(tc.name, ...)`) whenever testing multiple inputs, variants, ACLs, or error paths.
- Run all Go commands inside `nix develop` (provides `go`, `libvips`, and `pkg-config`):
  - `nix develop -c go test -race ./internal/... ./sdk/...`
  - `nix develop -c go test -v -timeout 60s ./e2e/...`
  - `nix develop -c go vet ./...`
  - Or via Taskfile: `task test`, `task test:e2e`, `task vet`.
- Inject `prometheus.Registerer` (or `prometheus.NewRegistry()`) into constructors in tests so parallel/multiple test runs never collide on `prometheus.DefaultRegisterer`.

## Coding & Security Rules

- Avoid baking version labels (such as `v2`) into project names, config defaults, cache prefixes, or comments.
- Enforce `allowed_tenants` ACLs (fail-closed) **before** serving any L1 or L2 cached entry.
- Keep HTTP origins protected with `SafeDialContext` and FS origins confined inside `os.Root`.
- Keep `internal/request` parsing directly from `r.URL.EscapedPath()` without path-cleaning middlewares that collapse `https://` or break HMAC inputs.
- Use conventional commits (`feat:`, `fix:`, `chore:`, `refactor:`, `docs:`, `test:`).
