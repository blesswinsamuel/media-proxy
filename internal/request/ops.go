package request

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

type FocalPoint struct {
	X float64
	Y float64
}

type RGBA struct {
	R, G, B, A uint8
	HasAlpha   bool
}

type TransformOps struct {
	Width          int
	Height         int
	DPR            float64
	Fit            string // scale-down, contain, cover, fill, pad
	Gravity        string // center, smart, entropy, top, bottom, left, right, tl, tr, bl, br
	FocalPoint     *FocalPoint
	Format         string // auto, avif, webp, jpeg, png, gif
	FormatExplicit bool
	Quality        int
	Background     *RGBA
	Blur           float64
	Sharpen        float64
	Rotate         int
	Trim           *float64
	Anim           *bool
	Page           int
	DPI            int
	Exp            int64
	CacheKey       string
}

func defaultTransformOps() TransformOps {
	return TransformOps{
		DPR:     1,
		Fit:     "scale-down",
		Gravity: "center",
		Format:  "auto",
	}
}

func ParseTransformOps(raw string) (TransformOps, error) {
	ops := defaultTransformOps()
	if raw == "" || raw == "_" || raw == "default" {
		return ops, nil
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return ops, fmt.Errorf("%w: empty directive in %q", ErrBadRequest, raw)
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok || k == "" || v == "" {
			return ops, fmt.Errorf("%w: invalid directive %q (expected key=value)", ErrBadRequest, part)
		}
		switch k {
		case "w":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return ops, fmt.Errorf("%w: invalid w=%q", ErrBadRequest, v)
			}
			ops.Width = n
		case "h":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return ops, fmt.Errorf("%w: invalid h=%q", ErrBadRequest, v)
			}
			ops.Height = n
		case "dpr":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || f < 0.5 || f > 4 {
				return ops, fmt.Errorf("%w: invalid dpr=%q (expected 0.5..4)", ErrBadRequest, v)
			}
			ops.DPR = f
		case "fit":
			switch v {
			case "scale-down", "contain", "cover", "fill", "pad":
				ops.Fit = v
			default:
				return ops, fmt.Errorf("%w: invalid fit=%q", ErrBadRequest, v)
			}
		case "g":
			switch v {
			case "center", "smart", "entropy", "top", "bottom", "left", "right", "tl", "tr", "bl", "br":
				ops.Gravity = v
			default:
				return ops, fmt.Errorf("%w: invalid g=%q", ErrBadRequest, v)
			}
		case "fp":
			xs, ys, ok := strings.Cut(v, "x")
			if !ok {
				return ops, fmt.Errorf("%w: invalid fp=%q (expected XxY)", ErrBadRequest, v)
			}
			x, err1 := strconv.ParseFloat(xs, 64)
			y, err2 := strconv.ParseFloat(ys, 64)
			if err1 != nil || err2 != nil || math.IsNaN(x) || math.IsNaN(y) || x < 0 || x > 1 || y < 0 || y > 1 {
				return ops, fmt.Errorf("%w: invalid fp=%q (coordinates must be in 0..1)", ErrBadRequest, v)
			}
			ops.FocalPoint = &FocalPoint{X: x, Y: y}
		case "f":
			switch v {
			case "auto", "avif", "webp", "jpeg", "png", "gif":
				ops.Format = v
				ops.FormatExplicit = v != "auto"
			case "jpg":
				ops.Format = "jpeg"
				ops.FormatExplicit = true
			default:
				return ops, fmt.Errorf("%w: invalid f=%q", ErrBadRequest, v)
			}
		case "q":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 100 {
				return ops, fmt.Errorf("%w: invalid q=%q (expected 1..100)", ErrBadRequest, v)
			}
			ops.Quality = n
		case "bg":
			c, err := parseHexColor(v)
			if err != nil {
				return ops, fmt.Errorf("%w: %v", ErrBadRequest, err)
			}
			ops.Background = c
		case "blur":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || f < 0 || f > 50 {
				return ops, fmt.Errorf("%w: invalid blur=%q (expected 0..50)", ErrBadRequest, v)
			}
			ops.Blur = f
		case "sharpen":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || f < 0 || f > 10 {
				return ops, fmt.Errorf("%w: invalid sharpen=%q (expected 0..10)", ErrBadRequest, v)
			}
			ops.Sharpen = f
		case "rot":
			n, err := strconv.Atoi(v)
			if err != nil || (n != 0 && n != 90 && n != 180 && n != 270) {
				return ops, fmt.Errorf("%w: invalid rot=%q (expected 0, 90, 180, or 270)", ErrBadRequest, v)
			}
			ops.Rotate = n
		case "trim":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || f < 0 || f > 100 {
				return ops, fmt.Errorf("%w: invalid trim=%q (expected 0..100)", ErrBadRequest, v)
			}
			ops.Trim = &f
		case "anim":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return ops, fmt.Errorf("%w: invalid anim=%q", ErrBadRequest, v)
			}
			ops.Anim = &b
		case "page":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return ops, fmt.Errorf("%w: invalid page=%q", ErrBadRequest, v)
			}
			ops.Page = n
		case "dpi":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return ops, fmt.Errorf("%w: invalid dpi=%q", ErrBadRequest, v)
			}
			ops.DPI = n
		case "exp":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 {
				return ops, fmt.Errorf("%w: invalid exp=%q", ErrBadRequest, v)
			}
			ops.Exp = n
		case "ck":
			ops.CacheKey = v
		default:
			return ops, fmt.Errorf("%w: unknown transform directive %q", ErrBadRequest, k)
		}
	}
	return ops, nil
}

// EffectiveDimensions returns the DPR-scaled width and height.
func (o TransformOps) EffectiveDimensions() (int, int) {
	dpr := o.DPR
	if dpr <= 0 {
		dpr = 1
	}
	w := int(math.Round(float64(o.Width) * dpr))
	h := int(math.Round(float64(o.Height) * dpr))
	return w, h
}

// CanonicalKey returns a deterministic string representing all visual transform
// operations with resolvedFormat, deliberately excluding Exp and CacheKey so
// expiring links and custom cache aliases share cached artifacts.
func (o TransformOps) CanonicalKey(resolvedFormat string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "w=%d,h=%d,dpr=%.2f,fit=%s,g=%s", o.Width, o.Height, o.DPR, o.Fit, o.Gravity)
	if o.FocalPoint != nil {
		fmt.Fprintf(&b, ",fp=%.4fx%.4f", o.FocalPoint.X, o.FocalPoint.Y)
	}
	fmt.Fprintf(&b, ",f=%s,q=%d", resolvedFormat, o.Quality)
	if o.Background != nil {
		fmt.Fprintf(&b, ",bg=%02x%02x%02x%02x", o.Background.R, o.Background.G, o.Background.B, o.Background.A)
	}
	if o.Blur > 0 {
		fmt.Fprintf(&b, ",blur=%.2f", o.Blur)
	}
	if o.Sharpen > 0 {
		fmt.Fprintf(&b, ",sharpen=%.2f", o.Sharpen)
	}
	if o.Rotate != 0 {
		fmt.Fprintf(&b, ",rot=%d", o.Rotate)
	}
	if o.Trim != nil {
		fmt.Fprintf(&b, ",trim=%.2f", *o.Trim)
	}
	if o.Anim != nil {
		fmt.Fprintf(&b, ",anim=%t", *o.Anim)
	}
	if o.Page > 0 {
		fmt.Fprintf(&b, ",page=%d", o.Page)
	}
	if o.DPI > 0 {
		fmt.Fprintf(&b, ",dpi=%d", o.DPI)
	}
	return b.String()
}

type MetaOps struct {
	ThumbHash  bool
	BlurHash   bool
	PotatoWebp bool
	Palette    bool
	Page       int
	DPI        int
	Exp        int64
	CacheKey   string
}

func ParseMetaOps(raw string) (MetaOps, error) {
	var ops MetaOps
	if raw == "" || raw == "_" || raw == "basic" {
		return ops, nil
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return ops, fmt.Errorf("%w: empty meta directive", ErrBadRequest)
		}
		if k, v, ok := strings.Cut(part, "="); ok {
			switch k {
			case "page":
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 {
					return ops, fmt.Errorf("%w: invalid page=%q", ErrBadRequest, v)
				}
				ops.Page = n
			case "dpi":
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 {
					return ops, fmt.Errorf("%w: invalid dpi=%q", ErrBadRequest, v)
				}
				ops.DPI = n
			case "exp":
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil || n <= 0 {
					return ops, fmt.Errorf("%w: invalid exp=%q", ErrBadRequest, v)
				}
				ops.Exp = n
			case "ck":
				if v == "" {
					return ops, fmt.Errorf("%w: empty ck", ErrBadRequest)
				}
				ops.CacheKey = v
			default:
				return ops, fmt.Errorf("%w: unknown meta directive %q", ErrBadRequest, part)
			}
			continue
		}
		switch part {
		case "basic":
		case "thumbhash":
			ops.ThumbHash = true
		case "blurhash":
			ops.BlurHash = true
		case "potatowebp":
			ops.PotatoWebp = true
		case "palette":
			ops.Palette = true
		default:
			return ops, fmt.Errorf("%w: unknown meta directive %q", ErrBadRequest, part)
		}
	}
	return ops, nil
}

// CanonicalKey returns a deterministic string for metadata caching (excluding Exp and CacheKey).
func (m MetaOps) CanonicalKey() string {
	return fmt.Sprintf("th=%t,bh=%t,pw=%t,pal=%t,page=%d,dpi=%d",
		m.ThumbHash, m.BlurHash, m.PotatoWebp, m.Palette, m.Page, m.DPI)
}

func parseHexColor(s string) (*RGBA, error) {
	s = strings.TrimPrefix(s, "#")
	if len(s) != 6 && len(s) != 8 {
		return nil, fmt.Errorf("invalid bg hex color %q (expected RRGGBB or RRGGBBAA)", s)
	}
	val, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid bg hex color %q: %w", s, err)
	}
	if len(s) == 6 {
		return &RGBA{
			R: uint8(val >> 16),
			G: uint8(val >> 8),
			B: uint8(val),
			A: 255,
		}, nil
	}
	return &RGBA{
		R:        uint8(val >> 24),
		G:        uint8(val >> 16),
		B:        uint8(val >> 8),
		A:        uint8(val),
		HasAlpha: uint8(val) < 255,
	}, nil
}
