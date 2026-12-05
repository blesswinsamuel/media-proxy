package request

import (
	"encoding/base64"
	"fmt"
	"math"
	"sort"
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

type CropRect struct {
	Width      float64
	Height     float64
	X          float64
	Y          float64
	HasOffset  bool
	Normalized bool
}

type Padding struct {
	Top, Right, Bottom, Left int
}

type TransformOps struct {
	Width          int
	Height         int
	DPR            float64
	DPRExplicit    bool
	Fit            string // scale-down, contain, cover, fill, pad
	Gravity        string // center, smart, entropy, top, bottom, left, right, tl, tr, bl, br
	FocalPoint     *FocalPoint
	Crop           *CropRect
	CropGravity    string
	Pad            *Padding
	Flip           string // h, v, hv
	Pixelate       int
	Format         string // auto, avif, webp, jpeg, png, gif, jxl, heif, tiff
	FormatExplicit bool
	Quality        int
	Progressive    *bool
	Lossless       *bool
	PngPalette     *bool
	MaxBytes       int
	Strip          *bool
	Keep           string
	Brightness     float64
	Contrast       float64
	Saturation     float64
	Hue            int
	Grayscale      bool
	Background     *RGBA
	Blur           float64
	Sharpen        float64
	Rotate         int
	Trim           *float64
	Anim           *bool
	Page           int
	DPI            int
	Watermark      string
	WatermarkURL   string
	WatermarkPos   string
	WatermarkOpacity float64
	WatermarkScale float64
	WatermarkPad   int
	Download       bool
	Filename       string
	Exp            int64
	CacheKey       string
}

func defaultTransformOps() TransformOps {
	return TransformOps{
		DPR:              1,
		Fit:              "scale-down",
		Gravity:          "center",
		CropGravity:      "center",
		Format:           "auto",
		Brightness:       1,
		Contrast:         1,
		Saturation:       1,
		WatermarkPos:     "br",
		WatermarkOpacity: 0.5,
		WatermarkPad:     16,
	}
}

func isValidGravity(g string) bool {
	switch g {
	case "center", "smart", "entropy", "top", "bottom", "left", "right", "tl", "tr", "bl", "br":
		return true
	}
	return false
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
			ops.DPRExplicit = true
		case "fit":
			switch v {
			case "scale-down", "contain", "cover", "fill", "pad":
				ops.Fit = v
			default:
				return ops, fmt.Errorf("%w: invalid fit=%q", ErrBadRequest, v)
			}
		case "g":
			if !isValidGravity(v) {
				return ops, fmt.Errorf("%w: invalid g=%q", ErrBadRequest, v)
			}
			ops.Gravity = v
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
		case "crop":
			cr, err := parseCropRect(v)
			if err != nil {
				return ops, fmt.Errorf("%w: %v", ErrBadRequest, err)
			}
			ops.Crop = cr
		case "crop_g":
			if !isValidGravity(v) {
				return ops, fmt.Errorf("%w: invalid crop_g=%q", ErrBadRequest, v)
			}
			ops.CropGravity = v
		case "pad":
			pad, err := parsePadding(v)
			if err != nil {
				return ops, fmt.Errorf("%w: %v", ErrBadRequest, err)
			}
			ops.Pad = pad
		case "flip":
			switch v {
			case "h", "v", "hv":
				ops.Flip = v
			default:
				return ops, fmt.Errorf("%w: invalid flip=%q (expected h, v, or hv)", ErrBadRequest, v)
			}
		case "pixelate":
			n, err := strconv.Atoi(v)
			if err != nil || n < 2 || n > 100 {
				return ops, fmt.Errorf("%w: invalid pixelate=%q (expected 2..100)", ErrBadRequest, v)
			}
			ops.Pixelate = n
		case "f":
			switch v {
			case "auto", "avif", "webp", "jpeg", "png", "gif", "jxl", "heif", "tiff":
				ops.Format = v
				ops.FormatExplicit = v != "auto"
			case "jpg":
				ops.Format = "jpeg"
				ops.FormatExplicit = true
			case "heic":
				ops.Format = "heif"
				ops.FormatExplicit = true
			case "tif":
				ops.Format = "tiff"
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
		case "progressive":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return ops, fmt.Errorf("%w: invalid progressive=%q", ErrBadRequest, v)
			}
			ops.Progressive = &b
		case "lossless":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return ops, fmt.Errorf("%w: invalid lossless=%q", ErrBadRequest, v)
			}
			ops.Lossless = &b
		case "png_palette":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return ops, fmt.Errorf("%w: invalid png_palette=%q", ErrBadRequest, v)
			}
			ops.PngPalette = &b
		case "max_bytes":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1024 {
				return ops, fmt.Errorf("%w: invalid max_bytes=%q (expected >= 1024)", ErrBadRequest, v)
			}
			ops.MaxBytes = n
		case "strip":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return ops, fmt.Errorf("%w: invalid strip=%q", ErrBadRequest, v)
			}
			ops.Strip = &b
		case "keep":
			keep, err := parseKeepFlags(v)
			if err != nil {
				return ops, fmt.Errorf("%w: %v", ErrBadRequest, err)
			}
			ops.Keep = keep
		case "brightness":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || f < 0.1 || f > 3.0 {
				return ops, fmt.Errorf("%w: invalid brightness=%q (expected 0.1..3.0)", ErrBadRequest, v)
			}
			ops.Brightness = f
		case "contrast":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || f < 0.1 || f > 3.0 {
				return ops, fmt.Errorf("%w: invalid contrast=%q (expected 0.1..3.0)", ErrBadRequest, v)
			}
			ops.Contrast = f
		case "saturation":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || f < 0.0 || f > 3.0 {
				return ops, fmt.Errorf("%w: invalid saturation=%q (expected 0.0..3.0)", ErrBadRequest, v)
			}
			ops.Saturation = f
		case "hue":
			n, err := strconv.Atoi(v)
			if err != nil || n < -180 || n > 180 {
				return ops, fmt.Errorf("%w: invalid hue=%q (expected -180..180)", ErrBadRequest, v)
			}
			ops.Hue = n
		case "grayscale":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return ops, fmt.Errorf("%w: invalid grayscale=%q", ErrBadRequest, v)
			}
			ops.Grayscale = b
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
		case "wm":
			ops.Watermark = v
		case "wm_url":
			rawURL, err := decodeBase64URLString(v)
			if err != nil {
				return ops, fmt.Errorf("%w: invalid wm_url: %v", ErrBadRequest, err)
			}
			u, err := ValidateHTTPURL(rawURL)
			if err != nil {
				return ops, err
			}
			ops.WatermarkURL = u.String()
		case "wm_pos":
			switch v {
			case "center", "top", "bottom", "left", "right", "tl", "tr", "bl", "br", "tile":
				ops.WatermarkPos = v
			default:
				return ops, fmt.Errorf("%w: invalid wm_pos=%q", ErrBadRequest, v)
			}
		case "wm_opacity":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || f < 0.01 || f > 1.0 {
				return ops, fmt.Errorf("%w: invalid wm_opacity=%q (expected 0.01..1.0)", ErrBadRequest, v)
			}
			ops.WatermarkOpacity = f
		case "wm_scale":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || f < 0.01 || f > 1.0 {
				return ops, fmt.Errorf("%w: invalid wm_scale=%q (expected 0.01..1.0)", ErrBadRequest, v)
			}
			ops.WatermarkScale = f
		case "wm_pad":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > 1024 {
				return ops, fmt.Errorf("%w: invalid wm_pad=%q (expected 0..1024)", ErrBadRequest, v)
			}
			ops.WatermarkPad = n
		case "dl":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return ops, fmt.Errorf("%w: invalid dl=%q", ErrBadRequest, v)
			}
			ops.Download = b
		case "fn":
			ops.Filename = v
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

func decodeBase64URLString(s string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		b, err = base64.URLEncoding.DecodeString(s)
		if err != nil {
			return "", err
		}
	}
	return string(b), nil
}

func parseCropRect(v string) (*CropRect, error) {
	dimsPart, offsetPart, hasOffset := strings.Cut(v, ":")
	ws, hs, ok := strings.Cut(dimsPart, "x")
	if !ok {
		return nil, fmt.Errorf("invalid crop=%q (expected WxH or WxH:XxY)", v)
	}
	w, err1 := strconv.ParseFloat(ws, 64)
	h, err2 := strconv.ParseFloat(hs, 64)
	if err1 != nil || err2 != nil || math.IsNaN(w) || math.IsNaN(h) || w <= 0 || h <= 0 {
		return nil, fmt.Errorf("invalid crop dimensions in %q", v)
	}
	cr := &CropRect{Width: w, Height: h}
	if hasOffset {
		xs, ys, ok := strings.Cut(offsetPart, "x")
		if !ok {
			return nil, fmt.Errorf("invalid crop offset in %q (expected XxY)", v)
		}
		x, err1 := strconv.ParseFloat(xs, 64)
		y, err2 := strconv.ParseFloat(ys, 64)
		if err1 != nil || err2 != nil || math.IsNaN(x) || math.IsNaN(y) || x < 0 || y < 0 {
			return nil, fmt.Errorf("invalid crop offset in %q", v)
		}
		cr.X = x
		cr.Y = y
		cr.HasOffset = true
	}
	if w <= 1 && h <= 1 && (!hasOffset || (cr.X <= 1 && cr.Y <= 1)) {
		cr.Normalized = true
	}
	return cr, nil
}

func parsePadding(v string) (*Padding, error) {
	parts := strings.Split(v, "x")
	vals := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 4096 {
			return nil, fmt.Errorf("invalid pad=%q (values must be 0..4096)", v)
		}
		vals = append(vals, n)
	}
	switch len(vals) {
	case 1:
		return &Padding{Top: vals[0], Right: vals[0], Bottom: vals[0], Left: vals[0]}, nil
	case 2:
		return &Padding{Top: vals[0], Right: vals[1], Bottom: vals[0], Left: vals[1]}, nil
	case 4:
		return &Padding{Top: vals[0], Right: vals[1], Bottom: vals[2], Left: vals[3]}, nil
	default:
		return nil, fmt.Errorf("invalid pad=%q (expected N, VxH, or TxRxBxL)", v)
	}
}

func parseKeepFlags(v string) (string, error) {
	parts := strings.Split(v, "+")
	seen := make(map[string]struct{}, len(parts))
	tokens := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.ToLower(strings.TrimSpace(p))
		switch p {
		case "none", "all", "exif", "icc", "xmp", "iptc", "copyright":
		default:
			return "", fmt.Errorf("invalid keep flag %q", p)
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			tokens = append(tokens, p)
		}
	}
	sort.Strings(tokens)
	return strings.Join(tokens, "+"), nil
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
// operations with resolvedFormat, deliberately excluding Exp, CacheKey,
// Download, and Filename so expiring links, custom cache aliases, and inline vs
// download requests share cached artifacts.
func (o TransformOps) CanonicalKey(resolvedFormat string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "w=%d,h=%d,dpr=%.2f,fit=%s,g=%s", o.Width, o.Height, o.DPR, o.Fit, o.Gravity)
	if o.FocalPoint != nil {
		fmt.Fprintf(&b, ",fp=%.4fx%.4f", o.FocalPoint.X, o.FocalPoint.Y)
	}
	if o.Crop != nil {
		fmt.Fprintf(&b, ",crop=%.4fx%.4f", o.Crop.Width, o.Crop.Height)
		if o.Crop.HasOffset {
			fmt.Fprintf(&b, ":%.4fx%.4f", o.Crop.X, o.Crop.Y)
		}
		fmt.Fprintf(&b, ",crop_g=%s", o.CropGravity)
	}
	if o.Pad != nil {
		fmt.Fprintf(&b, ",pad=%dx%dx%dx%d", o.Pad.Top, o.Pad.Right, o.Pad.Bottom, o.Pad.Left)
	}
	if o.Flip != "" {
		fmt.Fprintf(&b, ",flip=%s", o.Flip)
	}
	if o.Pixelate > 0 {
		fmt.Fprintf(&b, ",px=%d", o.Pixelate)
	}
	fmt.Fprintf(&b, ",f=%s,q=%d", resolvedFormat, o.Quality)
	if o.Progressive != nil {
		fmt.Fprintf(&b, ",prog=%t", *o.Progressive)
	}
	if o.Lossless != nil {
		fmt.Fprintf(&b, ",ll=%t", *o.Lossless)
	}
	if o.PngPalette != nil {
		fmt.Fprintf(&b, ",pal=%t", *o.PngPalette)
	}
	if o.MaxBytes > 0 {
		fmt.Fprintf(&b, ",maxb=%d", o.MaxBytes)
	}
	if o.Strip != nil {
		fmt.Fprintf(&b, ",strip=%t", *o.Strip)
	}
	if o.Keep != "" {
		fmt.Fprintf(&b, ",keep=%s", o.Keep)
	}
	if o.Brightness != 1 {
		fmt.Fprintf(&b, ",br=%.2f", o.Brightness)
	}
	if o.Contrast != 1 {
		fmt.Fprintf(&b, ",ct=%.2f", o.Contrast)
	}
	if o.Saturation != 1 {
		fmt.Fprintf(&b, ",sat=%.2f", o.Saturation)
	}
	if o.Hue != 0 {
		fmt.Fprintf(&b, ",hue=%d", o.Hue)
	}
	if o.Grayscale {
		b.WriteString(",gray=true")
	}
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
	if o.Watermark != "" {
		fmt.Fprintf(&b, ",wm=%s,wmp=%s,wmo=%.2f,wms=%.2f,wmpad=%d",
			o.Watermark, o.WatermarkPos, o.WatermarkOpacity, o.WatermarkScale, o.WatermarkPad)
	} else if o.WatermarkURL != "" {
		fmt.Fprintf(&b, ",wmu=%s,wmp=%s,wmo=%.2f,wms=%.2f,wmpad=%d",
			o.WatermarkURL, o.WatermarkPos, o.WatermarkOpacity, o.WatermarkScale, o.WatermarkPad)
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
