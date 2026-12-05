import { createCipheriv, createHmac, randomBytes } from "node:crypto";

export interface MediaProxyConfig {
  baseUrl: string;
  tenantKey: string;
  /** Base64url tenant signing secret produced by `media-proxy keygen`. */
  secret: string;
}

export type Gravity =
  | "center"
  | "smart"
  | "entropy"
  | "top"
  | "bottom"
  | "left"
  | "right"
  | "tl"
  | "tr"
  | "bl"
  | "br";

export interface TransformOptions {
  w?: number;
  h?: number;
  dpr?: number;
  fit?: "scale-down" | "contain" | "cover" | "fill" | "pad";
  g?: Gravity;
  fp?: `${number}x${number}`;
  crop?: string;
  crop_g?: Gravity;
  pad?: string;
  flip?: "h" | "v" | "hv";
  pixelate?: number;
  f?: "auto" | "avif" | "webp" | "jpeg" | "png" | "gif" | "jxl" | "heif" | "tiff";
  q?: number;
  progressive?: boolean;
  lossless?: boolean;
  png_palette?: boolean;
  max_bytes?: number;
  strip?: boolean;
  keep?: string;
  brightness?: number;
  contrast?: number;
  saturation?: number;
  hue?: number;
  grayscale?: boolean;
  bg?: string;
  blur?: number;
  sharpen?: number;
  rot?: 0 | 90 | 180 | 270;
  trim?: number;
  anim?: boolean;
  page?: number;
  dpi?: number;
  wm?: string;
  wm_url?: string;
  wm_pos?: Gravity | "tile";
  wm_opacity?: number;
  wm_scale?: number;
  wm_pad?: number;
  dl?: boolean;
  fn?: string;
  exp?: number;
  ck?: string;
}

export interface MetaOptions {
  thumbhash?: boolean;
  blurhash?: boolean;
  potatowebp?: boolean;
  palette?: boolean;
  page?: number;
  dpi?: number;
  exp?: number;
  ck?: string;
}

export function namedSource(sourceName: string, path: string): string {
  const s = sourceName.replace(/^\/+|\/+$/g, "");
  const p = path.replace(/^\/+/, "");
  return `s/${s}/${p}`;
}

export function dynamicUrl(url: string): string {
  const b64 = Buffer.from(url, "utf8").toString("base64url");
  return `u/${b64}`;
}

export function encryptedUrl(base64EncKey: string, url: string): string {
  const key = Buffer.from(base64EncKey.trim(), "base64url");
  const iv = randomBytes(12);
  const cipher = createCipheriv("aes-256-gcm", key, iv);
  const encrypted = Buffer.concat([cipher.update(url, "utf8"), cipher.final()]);
  const tag = cipher.getAuthTag();
  return `e/${Buffer.concat([iv, encrypted, tag]).toString("base64url")}`;
}

export class MediaProxyClient {
  private readonly baseUrl: string;
  private readonly tenantKey: string;
  private readonly secretBytes: Buffer;

  constructor(cfg: MediaProxyConfig) {
    this.baseUrl = cfg.baseUrl.replace(/\/+$/, "");
    this.tenantKey = cfg.tenantKey;
    this.secretBytes = Buffer.from(cfg.secret.trim(), "base64url");
  }

  transformUrl(source: string, opts: TransformOptions = {}): string {
    const parts: string[] = [];
    for (const [k, v] of Object.entries(opts)) {
      if (v !== undefined && v !== null) {
        if (k === "wm_url" && (String(v).startsWith("http://") || String(v).startsWith("https://"))) {
          parts.push(`wm_url=${Buffer.from(String(v), "utf8").toString("base64url")}`);
        } else {
          parts.push(`${k}=${v}`);
        }
      }
    }
    const ops = parts.length > 0 ? parts.join(",") : "_";
    return this.signRest(`${ops}/${source.replace(/^\/+/, "")}`);
  }

  metaUrl(source: string, opts: MetaOptions = {}): string {
    const parts: string[] = [];
    if (opts.thumbhash) parts.push("thumbhash");
    if (opts.blurhash) parts.push("blurhash");
    if (opts.potatowebp) parts.push("potatowebp");
    if (opts.palette) parts.push("palette");
    if (opts.page) parts.push(`page=${opts.page}`);
    if (opts.dpi) parts.push(`dpi=${opts.dpi}`);
    if (opts.exp) parts.push(`exp=${opts.exp}`);
    if (opts.ck) parts.push(`ck=${opts.ck}`);
    const ops = parts.length > 0 ? parts.join(",") : "basic";
    return this.signRest(`meta/${ops}/${source.replace(/^\/+/, "")}`);
  }

  rawUrl(source: string): string {
    return this.signRest(`raw/${source.replace(/^\/+/, "")}`);
  }

  private signRest(rest: string): string {
    const sig = createHmac("sha256", this.secretBytes)
      .update(`${this.tenantKey}/${rest}`)
      .digest()
      .subarray(0, 16)
      .toString("base64url");
    return `${this.baseUrl}/${this.tenantKey}/${sig}/${rest}`;
  }
}
