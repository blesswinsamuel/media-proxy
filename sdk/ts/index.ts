import { createHmac } from "node:crypto";

export interface MediaProxyConfig {
  baseUrl: string;
  tenantKey: string;
  /** Base64url tenant signing secret produced by `media-proxy keygen`. */
  secret: string;
}

export interface TransformOptions {
  w?: number;
  h?: number;
  dpr?: number;
  fit?: "scale-down" | "contain" | "cover" | "fill" | "pad";
  g?: "center" | "smart" | "entropy" | "top" | "bottom" | "left" | "right" | "tl" | "tr" | "bl" | "br";
  fp?: `${number}x${number}`;
  f?: "auto" | "avif" | "webp" | "jpeg" | "png" | "gif";
  q?: number;
  bg?: string;
  blur?: number;
  sharpen?: number;
  rot?: 0 | 90 | 180 | 270;
  trim?: number;
  anim?: boolean;
  page?: number;
  dpi?: number;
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
        parts.push(`${k}=${v}`);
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
