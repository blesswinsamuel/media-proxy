# media-proxy

A high-performance, zero-DB multi-tenant media transformation proxy powered by [libvips](https://www.libvips.org/). Supports pluggable private origins (S3/R2, HTTP, local filesystem), SSRF-hardened arbitrary dynamic HTTP URLs, HKDF-SHA256 per-tenant URL signing, two-tier caching (local NVMe L1 + async S3/R2 L2), PDF rasterization, single-pass placeholder/palette metadata, and wide-event observability.

## Key Features

- **Zero-DB Multi-Tenancy (HKDF-SHA256)** — one `master_secrets` config derives isolated per-tenant secrets (`acme:v1`) on the fly, with zero-downtime key rotation, instant key/tenant revocation, and `exp` expiring URLs.
- **Pluggable Private Origins (`/s/{source}/{path}`)** — S3/R2, internal HTTP (with custom auth headers), and traversal-proof local FS (`os.Root`), each guarded by fail-closed `allowed_tenants` ACLs.
- **Dynamic & Encrypted URLs (`/u/{base64url}`, `/e/{ciphertext}`, `/plain/{url}`)** — proxy any public URL on the fly with DNS-pinning SSRF protection, redirect re-validation, per-host concurrency caps, per-tenant AES-256-GCM URL obfuscation (`/e/`), and automatic presigned-URL param stripping (`ck` cache-key override supported).
- **Two-Tier Cache (L1 + L2)** — local NVMe/disk L1 cache (with `touch_interval` lazy LRU mtime updates and `metadata_mem_size` RAM LRU) backed by an optional S3/R2 L2 cache with bounded async writes and ETag-versioned derived keys.
- **Revamped Image Pipeline** — EXIF auto-rotation, sRGB ICC normalization before metadata stripping (with `strip` and fine-grained `keep` overrides), `scale-down` / `contain` / `cover` / `fill` / `pad`, pre-resize `crop`, asymmetric `pad`, `flip`, `pixelate`, color adjustments (`brightness`/`contrast`/`saturation`/`hue`/`grayscale`), named/dynamic `wm` watermarks, smart/entropy/focal-point (`fp=x,y`) cropping, `trim`, `blur`, `sharpen`, `rot`, animated GIF/WebP, SVG passthrough, `jxl`/`heif`/`tiff`/`avif`/`webp`/`jpeg`/`png`, `max_bytes` quality search, fallback images, Client Hints, download headers (`dl`/`fn`), async AVIF upgrade, and `never_larger_than_original`.
- **Single-Pass Metadata** — `width`, `height`, `pages`, `format`, `hasAlpha`, `animated`, `aspectRatio`, `thumbhash`, `blurhash`, `potatowebp`, and 5-color `palette`.
- **Observability & Admin API** — canonical wide-event JSON access logs, Prometheus `/metrics`, `Server-Timing` & `X-Cache` headers, live `SIGHUP` / `POST /admin/v1/reload`, `/admin/v1/purge`, and `/admin/v1/warm`.

## Quick Start

1. Copy [config.example.yaml](config.example.yaml) to `config.yaml` and set `MASTER_SECRET` (or `${file:/run/secrets/master_secret}`).
2. Start the server:
   ```bash
   MASTER_SECRET=my-master-secret go run . serve --config config.yaml
   ```
3. Derive a tenant signing secret (zero DB):
   ```bash
   MASTER_SECRET=my-master-secret go run . keygen --config config.yaml --tenant acme --version v1
   ```
4. Sign a URL using the CLI or the zero-dep SDKs ([sdk/go/client.go](sdk/go/client.go), [sdk/ts/index.ts](sdk/ts/index.ts)):
   ```bash
   go run . sign --secret <tenant_secret> --tenant-key acme:v1 --ops w=400,h=300,fit=cover,g=smart,f=auto --source https://example.com/cat.jpg
   ```

## URL & API Reference

### Proxy Endpoints (`:8080`)

```text
GET /{tenant_key}/{sig}/{ops}/s/{source}/{path}
GET /{tenant_key}/{sig}/{ops}/u/{base64url_url}[.{ext}]
GET /{tenant_key}/{sig}/{ops}/e/{aes_gcm_ciphertext}[.{ext}]
GET /{tenant_key}/{sig}/{ops}/plain/{https://...}
GET /{tenant_key}/{sig}/raw/{s|u|e|plain}/...
GET /{tenant_key}/{sig}/meta/{meta_ops}/{s|u|e|plain}/...
```

**Transform Directives (`{ops}`):**
`w`, `h`, `dpr` (`0.5`–`4`), `fit` (`scale-down` | `contain` | `cover` | `fill` | `pad`), `g` (`center` | `smart` | `entropy` | `top` | `bottom` | `left` | `right` | `tl` | `tr` | `bl` | `br`), `fp` (`XxY`, e.g. `0.4x0.25`), `crop` (`WxH` or `WxH:XxY`, normalized `0..1` or px), `crop_g`, `pad` (`N` | `VxH` | `TxRxBxL`), `flip` (`h` | `v` | `hv`), `pixelate` (`2`–`100`), `f` (`auto` | `avif` | `webp` | `jpeg` | `png` | `gif` | `jxl` | `heif` | `tiff`), `q` (`1`–`100`), `progressive`, `lossless`, `png_palette`, `max_bytes`, `strip`, `keep` (`none` | `all` | `exif` | `icc` | `xmp` | `iptc` | `copyright`), `brightness`, `contrast`, `saturation`, `hue`, `grayscale`, `bg` (`RRGGBB` / `RRGGBBAA`), `blur`, `sharpen`, `rot` (`0|90|180|270`), `trim`, `anim` (`true|false`), `page`, `dpi`, `wm`, `wm_url` (`base64url`), `wm_pos` (`center|top|bottom|left|right|tl|tr|bl|br|tile`), `wm_opacity`, `wm_scale`, `wm_pad`, `dl`, `fn`, `exp` (unix ts), `ck` (custom cache key). Use `_` for default auto-optimize.

**Metadata Directives (`{meta_ops}`):**
Comma-separated flags/options: `basic`, `thumbhash`, `blurhash`, `potatowebp`, `palette`, `page=N`, `dpi=N`, `exp=N`, `ck=...`.

### Admin & Metrics Endpoints (`:8081`)

- `GET /health` — liveness check
- `GET /ready` — L1 writability + L2 S3 bucket reachability check
- `GET /metrics` — Prometheus metrics
- `POST /admin/v1/reload` *(Bearer `server.admin_token`)* — hot-reloads `config.yaml`
- `POST /admin/v1/purge` *(Bearer `server.admin_token`)* — `{"prefix": "acme/"}` or `{"tenant": "acme"}`
- `POST /admin/v1/warm` *(Bearer `server.admin_token`)* — `{"tenant_key": "acme:v1", "source": "s/uploads/cat.jpg", "ops": ["w=400,f=webp"]}`

## Secret Management

`config.yaml` supports placeholder expansion on every string field:
- `${ENV_VAR}` — required environment variable (fails fast if missing)
- `${ENV_VAR:-default}` — optional environment variable with fallback
- `${file:/run/secrets/name}` — reads and trims a mounted secret file (recommended for Docker/Podman/systemd/Kubernetes)

## Development

```bash
task test      # unit tests (-race)
task test:e2e  # end-to-end tests
task vet       # go vet
```
