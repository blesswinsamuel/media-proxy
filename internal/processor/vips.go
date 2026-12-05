package processor

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/bbrks/go-blurhash"
	"github.com/blesswinsamuel/media-proxy/internal/config"
	"github.com/blesswinsamuel/media-proxy/internal/request"
	"github.com/davidbyttow/govips/v2/vips"
	"go.n16f.net/thumbhash"
)

type VipsProcessor struct {
	cfg config.ProcessingConfig
}

func NewVipsProcessor(cfg config.ProcessingConfig) *VipsProcessor {
	return &VipsProcessor{cfg: cfg}
}

// AcceptCaps summarizes the image formats advertised in an HTTP Accept header.
type AcceptCaps struct {
	PrefersAvif bool
	AcceptsAvif bool
	AcceptsWebp bool
	Class       string // auto:avif | auto:webp | auto:legacy
}

// InspectAccept parses the Accept header (respecting ;q= weights).
func InspectAccept(acceptHeader string) AcceptCaps {
	if acceptHeader == "" {
		return AcceptCaps{Class: "auto:legacy"}
	}
	var avifQ, webpQ float64 = -1, -1
	for _, raw := range strings.Split(acceptHeader, ",") {
		parts := strings.Split(raw, ";")
		mt := strings.ToLower(strings.TrimSpace(parts[0]))
		q := 1.0
		for _, p := range parts[1:] {
			kv := strings.SplitN(strings.TrimSpace(p), "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64); err == nil {
					q = parsed
				}
			}
		}
		if q <= 0 {
			continue
		}
		switch mt {
		case "image/avif":
			if q > avifQ {
				avifQ = q
			}
		case "image/webp":
			if q > webpQ {
				webpQ = q
			}
		}
	}
	caps := AcceptCaps{
		AcceptsAvif: avifQ > 0,
		AcceptsWebp: webpQ > 0,
		PrefersAvif: avifQ > 0 && avifQ >= webpQ,
	}
	switch {
	case caps.PrefersAvif:
		caps.Class = "auto:avif"
	case caps.AcceptsWebp:
		caps.Class = "auto:webp"
	default:
		caps.Class = "auto:legacy"
	}
	return caps
}

func ResolveAutoFormat(acceptHeader string, hasAlpha, animated bool, sourceFormat string) string {
	caps := InspectAccept(acceptHeader)
	if animated {
		if caps.AcceptsWebp {
			return "webp"
		}
		return "gif"
	}
	if caps.PrefersAvif {
		return "avif"
	}
	if caps.AcceptsWebp {
		return "webp"
	}
	if hasAlpha || sourceFormat == "png" {
		return "png"
	}
	return "jpeg"
}

func ContentTypeForFormat(format string) string {
	switch format {
	case "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "avif":
		return "image/avif"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "svg":
		return "image/svg+xml"
	default:
		return "application/octet-stream"
	}
}

func (p *VipsProcessor) clampDPI(dpi int) int {
	if dpi <= 0 {
		return 0
	}
	if p.cfg.MaxDPI > 0 && dpi > p.cfg.MaxDPI {
		return p.cfg.MaxDPI
	}
	return dpi
}

func (p *VipsProcessor) checkInputPixels(w, h int) error {
	if p.cfg.MaxInputPixels > 0 && int64(w)*int64(h) > p.cfg.MaxInputPixels {
		return fmt.Errorf("%w: %dx%d", ErrImageTooLarge, w, h)
	}
	return nil
}

func (p *VipsProcessor) checkOutputPixels(w, h int) error {
	if p.cfg.MaxOutputPixels > 0 && int64(w)*int64(h) > p.cfg.MaxOutputPixels {
		return fmt.Errorf("%w: %dx%d", ErrOutputTooLarge, w, h)
	}
	return nil
}

func isSVGSource(src SourceInput) bool {
	var head [512]byte
	var n int
	if src.FilePath != "" {
		f, err := os.Open(src.FilePath)
		if err != nil {
			return false
		}
		n, _ = io.ReadFull(f, head[:])
		_ = f.Close()
	} else {
		n = min(len(head), len(src.Data))
		copy(head[:n], src.Data[:n])
	}
	ct := http.DetectContentType(head[:n])
	if ct == "text/xml; charset=utf-8" || ct == "text/plain; charset=utf-8" {
		s := strings.ToLower(string(head[:n]))
		return strings.Contains(s, "<svg")
	}
	return false
}

func readSourceBytes(src SourceInput) ([]byte, error) {
	if src.FilePath != "" {
		return os.ReadFile(src.FilePath)
	}
	return src.Data, nil
}

func (p *VipsProcessor) buildThumbnailParams(page, dpi int) *vips.ImportParams {
	dpi = p.clampDPI(dpi)
	if dpi <= 0 && page <= 0 {
		return nil
	}
	ip := &vips.ImportParams{}
	if dpi > 0 {
		ip.Density.Set(dpi)
	}
	if page > 0 {
		ip.Page.Set(page - 1)
	}
	return ip
}

func (p *VipsProcessor) buildImportParams(page, dpi int, animated bool, randomAccess bool) *vips.ImportParams {
	ip := vips.NewImportParams()
	if randomAccess {
		ip.Access.Set(vips.AccessRandom)
	} else {
		ip.Access.Set(vips.AccessSequential)
	}
	if dpi = p.clampDPI(dpi); dpi > 0 {
		ip.Density.Set(dpi)
	}
	if page > 0 {
		ip.Page.Set(page - 1)
	}
	if animated {
		ip.NumPages.Set(-1)
	}
	return ip
}

func loadVipsImage(src SourceInput, ip *vips.ImportParams) (*vips.ImageRef, error) {
	if src.FilePath != "" {
		return vips.LoadImageFromFile(src.FilePath, ip)
	}
	return vips.LoadImageFromBuffer(src.Data, ip)
}

func loadVipsThumb(src SourceInput, w, h int, crop vips.Interesting, size vips.Size, ip *vips.ImportParams) (*vips.ImageRef, error) {
	if src.FilePath != "" {
		return vips.LoadThumbnailFromFile(src.FilePath, w, h, crop, size, ip)
	}
	return vips.LoadThumbnailFromBuffer(src.Data, w, h, crop, size, ip)
}

func (p *VipsProcessor) Transform(ctx context.Context, src SourceInput, ops request.TransformOps, acceptHeader string) (*TransformResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Pass SVGs through raw unless explicit rasterization/transform is requested.
	if isSVGSource(src) && !ops.FormatExplicit && ops.Width == 0 && ops.Height == 0 &&
		ops.Blur == 0 && ops.Sharpen == 0 && ops.Rotate == 0 && ops.Trim == nil {
		raw, err := readSourceBytes(src)
		if err != nil {
			return nil, err
		}
		return &TransformResult{
			Data:        raw,
			ContentType: "image/svg+xml",
			Format:      "svg",
			InputFormat: "svg",
		}, nil
	}

	wantAnim := ops.Anim == nil || *ops.Anim
	// Load header/image first with random access if we need multi-step edits, or sequential for fast path.
	needsRandom := ops.Trim != nil || ops.Rotate != 0 || ops.FocalPoint != nil ||
		ops.Fit == "pad" || (ops.Fit == "cover" && isDirectionalGravity(ops.Gravity))

	ip := p.buildImportParams(ops.Page, ops.DPI, wantAnim, needsRandom)
	img, err := loadVipsImage(src, ip)
	if err != nil {
		return nil, fmt.Errorf("load image: %w", err)
	}
	defer func() {
		if img != nil {
			img.Close()
		}
	}()

	rawW, rawH := img.Width(), img.Height()
	if err := p.checkInputPixels(rawW, rawH); err != nil {
		return nil, err
	}

	pages := img.Pages()
	if pages > 1 && wantAnim && p.cfg.MaxAnimationFrames > 0 && pages > p.cfg.MaxAnimationFrames {
		return nil, fmt.Errorf("%w: %d > %d", ErrTooManyFrames, pages, p.cfg.MaxAnimationFrames)
	}
	animated := pages > 1 && wantAnim && ops.Page == 0

	inputFormat := vips.ImageTypes[img.Format()]
	if inputFormat == "" {
		inputFormat = "unknown"
	}

	// Auto-orient EXIF before calculating aspect ratio / dimensions / crops.
	_ = img.AutoRotate()

	// Normalize color space to sRGB before stripping metadata so Display-P3 / CMYK
	// images retain accurate colors.
	if p.cfg.StripMetadata {
		if img.HasICCProfile() {
			_ = img.TransformICCProfile("srgb")
		} else if img.Interpretation() == vips.InterpretationCMYK {
			_ = img.ToColorSpace(vips.InterpretationSRGB)
		}
	}

	origW, origH := img.Width(), img.Height()
	hasAlpha := img.HasAlpha()

	targetFormat := ops.Format
	if targetFormat == "" || targetFormat == "auto" {
		targetFormat = ResolveAutoFormat(acceptHeader, hasAlpha, animated, inputFormat)
	}

	// Trim uniform borders if requested.
	if ops.Trim != nil {
		var bg *vips.Color
		if ops.Background != nil {
			bg = &vips.Color{R: ops.Background.R, G: ops.Background.G, B: ops.Background.B}
		}
		if l, t, w, h, trimErr := img.FindTrim(*ops.Trim, bg); trimErr == nil && w > 0 && h > 0 {
			_ = img.ExtractArea(l, t, w, h)
		}
	}

	// Explicit rotation after EXIF auto-rotate.
	if ops.Rotate != 0 {
		switch ops.Rotate {
		case 90:
			_ = img.Rotate(vips.Angle90)
		case 180:
			_ = img.Rotate(vips.Angle180)
		case 270:
			_ = img.Rotate(vips.Angle270)
		}
	}

	curW, curH := img.Width(), img.Height()
	reqW, reqH := ops.EffectiveDimensions()

	// Compute target dimensions and guard output pixels.
	if reqW > 0 || reqH > 0 {
		targetW, targetH := resolveTargetDims(curW, curH, reqW, reqH, ops.Fit)
		if err := p.checkOutputPixels(targetW, targetH); err != nil {
			return nil, err
		}

		// Use shrink-on-load fast path when there are no pre-resize pixel edits.
		canShrinkOnLoad := !needsRandom && !animated && ops.Blur == 0 && ops.Sharpen == 0
		if canShrinkOnLoad && ops.Fit != "pad" {
			crop := mapInteresting(ops.Gravity)
			size := vips.SizeBoth
			switch ops.Fit {
			case "scale-down":
				size = vips.SizeDown
			case "fill":
				size = vips.SizeForce
				crop = vips.InterestingNone
			case "contain":
				size = vips.SizeBoth
				crop = vips.InterestingNone
			case "cover":
				size = vips.SizeBoth
			}
			if ops.Fit != "cover" {
				crop = vips.InterestingNone
			}
			img.Close()
			img = nil
			thumbIP := p.buildThumbnailParams(ops.Page, ops.DPI)
			img, err = loadVipsThumb(src, targetW, targetH, crop, size, thumbIP)
			if err != nil {
				return nil, fmt.Errorf("thumbnail resize: %w", err)
			}
			if p.cfg.StripMetadata {
				if img.HasICCProfile() {
					_ = img.TransformICCProfile("srgb")
				} else if img.Interpretation() == vips.InterpretationCMYK {
					_ = img.ToColorSpace(vips.InterpretationSRGB)
				}
			}
		} else {
			if err := applyInMemoryResize(img, curW, curH, targetW, targetH, ops, targetFormat); err != nil {
				return nil, err
			}
		}
	} else {
		if err := p.checkOutputPixels(curW, curH); err != nil {
			return nil, err
		}
	}

	if ops.Blur > 0 {
		if err := img.GaussianBlur(ops.Blur); err != nil {
			return nil, fmt.Errorf("blur: %w", err)
		}
	}
	if ops.Sharpen > 0 {
		if err := img.Sharpen(ops.Sharpen, 2, 1); err != nil {
			return nil, fmt.Errorf("sharpen: %w", err)
		}
	}

	// Flatten alpha if requested background or exporting to JPEG.
	if img.HasAlpha() && (ops.Background != nil || targetFormat == "jpeg") {
		bg := vips.Color{R: 255, G: 255, B: 255}
		if ops.Background != nil {
			bg = vips.Color{R: ops.Background.R, G: ops.Background.G, B: ops.Background.B}
		}
		if err := img.Flatten(&bg); err != nil {
			return nil, fmt.Errorf("flatten alpha: %w", err)
		}
	}

	outW, outH := img.Width(), img.Height()
	outBytes, err := p.export(img, targetFormat, ops.Quality)
	if err != nil {
		return nil, err
	}

	// Never-larger-than-original guard for pure re-encodes.
	noVisualEdits := reqW == 0 && reqH == 0 && ops.Blur == 0 && ops.Sharpen == 0 &&
		ops.Rotate == 0 && ops.Trim == nil && ops.Background == nil && ops.Page == 0
	if p.cfg.NeverLargerThanOriginal && noVisualEdits && !animated {
		if targetFormat == inputFormat || !ops.FormatExplicit {
			if origBytes, readErr := readSourceBytes(src); readErr == nil && len(origBytes) > 0 && len(outBytes) >= len(origBytes) {
				if isFormatAcceptable(acceptHeader, inputFormat) {
					outBytes = origBytes
					targetFormat = inputFormat
					outW, outH = origW, origH
				}
			}
		}
	}

	return &TransformResult{
		Data:         outBytes,
		ContentType:  ContentTypeForFormat(targetFormat),
		Format:       targetFormat,
		InputFormat:  inputFormat,
		InputWidth:   origW,
		InputHeight:  origH,
		OutputWidth:  outW,
		OutputHeight: outH,
	}, nil
}

func isFormatAcceptable(acceptHeader, format string) bool {
	if acceptHeader == "" || strings.Contains(acceptHeader, "*/*") || strings.Contains(acceptHeader, "image/*") {
		return true
	}
	return strings.Contains(strings.ToLower(acceptHeader), "image/"+format)
}

func resolveTargetDims(curW, curH, reqW, reqH int, fit string) (int, int) {
	if curW <= 0 || curH <= 0 {
		return max(1, reqW), max(1, reqH)
	}
	if reqW == 0 {
		reqW = max(1, int(math.Round(float64(reqH)*float64(curW)/float64(curH))))
	}
	if reqH == 0 {
		reqH = max(1, int(math.Round(float64(reqW)*float64(curH)/float64(curW))))
	}
	if fit == "scale-down" {
		if reqW > curW {
			reqW = curW
		}
		if reqH > curH {
			reqH = curH
		}
	}
	return max(1, reqW), max(1, reqH)
}

func applyInMemoryResize(img *vips.ImageRef, curW, curH, targetW, targetH int, ops request.TransformOps, targetFormat string) error {
	switch ops.Fit {
	case "fill":
		hScale := float64(targetW) / float64(curW)
		vScale := float64(targetH) / float64(curH)
		return img.ResizeWithVScale(hScale, vScale, vips.KernelLanczos3)

	case "cover":
		scale := max(float64(targetW)/float64(curW), float64(targetH)/float64(curH))
		if err := img.Resize(scale, vips.KernelLanczos3); err != nil {
			return err
		}
		sw, sh := img.Width(), img.Height()
		if sw <= targetW && sh <= targetH {
			return nil
		}
		cropW := min(targetW, sw)
		cropH := min(targetH, sh)
		left, top := computeCropOffset(sw, sh, cropW, cropH, ops.Gravity, ops.FocalPoint)
		return img.ExtractArea(left, top, cropW, cropH)

	case "pad":
		scale := min(float64(targetW)/float64(curW), float64(targetH)/float64(curH))
		if scale < 1 || ops.Width > 0 || ops.Height > 0 {
			if err := img.Resize(scale, vips.KernelLanczos3); err != nil {
				return err
			}
		}
		sw, sh := img.Width(), img.Height()
		left := max(0, (targetW-sw)/2)
		top := max(0, (targetH-sh)/2)
		bg := vips.ColorRGBA{R: 0, G: 0, B: 0, A: 0}
		if ops.Background != nil {
			bg = vips.ColorRGBA{R: ops.Background.R, G: ops.Background.G, B: ops.Background.B, A: ops.Background.A}
		} else if targetFormat == "jpeg" {
			bg = vips.ColorRGBA{R: 255, G: 255, B: 255, A: 255}
		}
		return img.EmbedBackgroundRGBA(left, top, targetW, targetH, &bg)

	case "scale-down", "contain":
		scale := min(float64(targetW)/float64(curW), float64(targetH)/float64(curH))
		if ops.Fit == "scale-down" && scale >= 1 {
			return nil
		}
		return img.Resize(scale, vips.KernelLanczos3)

	default:
		return fmt.Errorf("unsupported fit %q", ops.Fit)
	}
}

func computeCropOffset(sw, sh, cw, ch int, gravity string, fp *request.FocalPoint) (int, int) {
	maxL := max(0, sw-cw)
	maxT := max(0, sh-ch)
	if fp != nil {
		cx := int(math.Round(fp.X * float64(sw)))
		cy := int(math.Round(fp.Y * float64(sh)))
		left := clampInt(cx-cw/2, 0, maxL)
		top := clampInt(cy-ch/2, 0, maxT)
		return left, top
	}
	switch gravity {
	case "top":
		return maxL / 2, 0
	case "bottom":
		return maxL / 2, maxT
	case "left":
		return 0, maxT / 2
	case "right":
		return maxL, maxT / 2
	case "tl":
		return 0, 0
	case "tr":
		return maxL, 0
	case "bl":
		return 0, maxT
	case "br":
		return maxL, maxT
	default:
		return maxL / 2, maxT / 2
	}
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func isDirectionalGravity(g string) bool {
	switch g {
	case "top", "bottom", "left", "right", "tl", "tr", "bl", "br":
		return true
	}
	return false
}

func mapInteresting(g string) vips.Interesting {
	switch g {
	case "smart":
		return vips.InterestingAttention
	case "entropy":
		return vips.InterestingEntropy
	case "center", "":
		return vips.InterestingCentre
	default:
		return vips.InterestingCentre
	}
}

func (p *VipsProcessor) export(img *vips.ImageRef, format string, quality int) ([]byte, error) {
	switch format {
	case "jpeg":
		ep := vips.NewJpegExportParams()
		ep.StripMetadata = p.cfg.StripMetadata
		ep.Quality = firstPositive(quality, p.cfg.Defaults.JpegQuality, 82)
		b, _, err := img.ExportJpeg(ep)
		return b, err
	case "png":
		ep := vips.NewPngExportParams()
		ep.StripMetadata = p.cfg.StripMetadata
		b, _, err := img.ExportPng(ep)
		return b, err
	case "webp":
		ep := vips.NewWebpExportParams()
		ep.StripMetadata = p.cfg.StripMetadata
		ep.Quality = firstPositive(quality, p.cfg.Defaults.WebpQuality, 80)
		ep.ReductionEffort = clampInt(p.cfg.Defaults.WebpEffort, 0, 6)
		b, _, err := img.ExportWebp(ep)
		return b, err
	case "avif":
		ep := vips.NewAvifExportParams()
		ep.StripMetadata = p.cfg.StripMetadata
		ep.Quality = firstPositive(quality, p.cfg.Defaults.AvifQuality, 75)
		ep.Effort = clampInt(p.cfg.Defaults.AvifEffort, 0, 9)
		b, _, err := img.ExportAvif(ep)
		return b, err
	case "gif":
		ep := vips.NewGifExportParams()
		ep.StripMetadata = p.cfg.StripMetadata
		b, _, err := img.ExportGIF(ep)
		return b, err
	default:
		return nil, fmt.Errorf("%w: %s", ErrInvalidFormat, format)
	}
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 80
}

// Metadata extracts image dimensions and optional placeholders/palette in a single pass.
func (p *VipsProcessor) Metadata(ctx context.Context, src SourceInput, ops request.MetaOps) (*MetadataResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if isSVGSource(src) {
		ip := p.buildImportParams(ops.Page, ops.DPI, false, true)
		img, err := loadVipsImage(src, ip)
		if err != nil {
			return nil, fmt.Errorf("load svg: %w", err)
		}
		defer img.Close()
		w, h := img.Width(), img.Height()
		ar := 0.0
		if h > 0 {
			ar = math.Round(float64(w)/float64(h)*10000) / 10000
		}
		return &MetadataResult{
			Width:       w,
			Height:      h,
			Pages:       1,
			Format:      "svg",
			HasAlpha:    img.HasAlpha(),
			AspectRatio: ar,
		}, nil
	}

	ip := p.buildImportParams(ops.Page, ops.DPI, false, true)
	img, err := loadVipsImage(src, ip)
	if err != nil {
		return nil, fmt.Errorf("load image: %w", err)
	}
	defer img.Close()

	if err := p.checkInputPixels(img.Width(), img.Height()); err != nil {
		return nil, err
	}
	_ = img.AutoRotate()

	w, h := img.Width(), img.Height()
	pages := img.Pages()
	ar := 0.0
	if h > 0 {
		ar = math.Round(float64(w)/float64(h)*10000) / 10000
	}
	res := &MetadataResult{
		Width:       w,
		Height:      h,
		Pages:       pages,
		Format:      vips.ImageTypes[img.Format()],
		HasAlpha:    img.HasAlpha(),
		Animated:    pages > 1,
		AspectRatio: ar,
	}

	if ops.ThumbHash || ops.BlurHash || ops.PotatoWebp || ops.Palette {
		thumbW := 32
		thumbH := 32
		if w > 0 && h > 0 {
			if w >= h {
				thumbH = max(1, 32*h/w)
			} else {
				thumbW = max(1, 32*w/h)
			}
		}
		// Resize the already-loaded image once rather than reopening the source multiple times.
		scale := min(float64(thumbW)/float64(max(1, w)), float64(thumbH)/float64(max(1, h)))
		if scale < 1 {
			if err := img.Resize(scale, vips.KernelLinear); err != nil {
				return nil, fmt.Errorf("thumbnail for metadata: %w", err)
			}
		}

		if ops.PotatoWebp {
			ep := vips.NewWebpExportParams()
			ep.Quality = 0
			ep.StripMetadata = true
			cp, err := img.Copy()
			if err != nil {
				return nil, fmt.Errorf("copy thumbnail: %w", err)
			}
			wp, _, err := cp.ExportWebp(ep)
			cp.Close()
			if err != nil {
				return nil, fmt.Errorf("export potatowebp: %w", err)
			}
			res.PotatoWebp = base64.StdEncoding.EncodeToString(wp)
		}

		if ops.ThumbHash || ops.BlurHash || ops.Palette {
			gimg, err := img.ToImage(nil)
			if err != nil {
				return nil, fmt.Errorf("to go image: %w", err)
			}
			if ops.BlurHash {
				bh, err := blurhash.Encode(4, 3, gimg)
				if err != nil {
					return nil, fmt.Errorf("blurhash: %w", err)
				}
				res.Blurhash = bh
			}
			if ops.ThumbHash {
				res.Thumbhash = base64.StdEncoding.EncodeToString(thumbhash.EncodeImage(gimg))
			}
			if ops.Palette {
				res.Palette = ExtractPalette(gimg, 5)
			}
		}
	}

	return res, nil
}
