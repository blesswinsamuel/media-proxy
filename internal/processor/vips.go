package processor

import (
	"bytes"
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
	case "jxl":
		return "image/jxl"
	case "heif":
		return "image/heif"
	case "tiff":
		return "image/tiff"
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

func readSourceHead(src SourceInput, buf []byte) int {
	if src.FilePath != "" {
		f, err := os.Open(src.FilePath)
		if err != nil {
			return 0
		}
		n, _ := io.ReadFull(f, buf)
		_ = f.Close()
		return n
	}
	n := min(len(buf), len(src.Data))
	copy(buf[:n], src.Data[:n])
	return n
}

func isSVGSource(src SourceInput) bool {
	var head [512]byte
	n := readSourceHead(src, head[:])
	ct := http.DetectContentType(head[:n])
	if ct == "text/xml; charset=utf-8" || ct == "text/plain; charset=utf-8" {
		s := strings.ToLower(string(head[:n]))
		return strings.Contains(s, "<svg")
	}
	return false
}

// isAnimatableSource reports whether src's magic bytes indicate an image
// format that supports frame-based animation in libvips (excluding PDF/TIFF).
func isAnimatableSource(src SourceInput) bool {
	var head [32]byte
	n := readSourceHead(src, head[:])
	h := head[:n]
	if n >= 6 && (bytes.HasPrefix(h, []byte("GIF87a")) || bytes.HasPrefix(h, []byte("GIF89a"))) {
		return true
	}
	if n >= 12 && bytes.HasPrefix(h, []byte("RIFF")) && bytes.Equal(h[8:12], []byte("WEBP")) {
		return true
	}
	if (n >= 2 && h[0] == 0xff && h[1] == 0x0a) || (n >= 12 && bytes.HasPrefix(h, []byte{0x00, 0x00, 0x00, 0x0c, 'J', 'X', 'L', ' ', 0x0d, 0x0a, 0x87, 0x0a})) {
		return true
	}
	if n >= 12 && bytes.Equal(h[4:8], []byte("ftyp")) {
		brand := string(h[8:12])
		if brand == "avis" || brand == "msf1" {
			return true
		}
	}
	return false
}

func isAnimatableFormat(format string) bool {
	switch format {
	case "gif", "webp", "jxl", "avif", "heif":
		return true
	default:
		return false
	}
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
	if animated && page <= 0 {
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

func parseForeignKeep(keep string) vips.ForeignKeep {
	if keep == "" {
		return 0
	}
	var flags vips.ForeignKeep
	for _, tok := range strings.Split(keep, "+") {
		switch tok {
		case "none":
			flags |= vips.ForeignKeepNone
		case "all":
			flags |= vips.ForeignKeepAll
		case "exif":
			flags |= vips.ForeignKeepExif
		case "icc":
			flags |= vips.ForeignKeepIcc
		case "xmp":
			flags |= vips.ForeignKeepXmp
		case "iptc":
			flags |= vips.ForeignKeepIptc
		case "copyright":
			flags |= vips.ForeignKeepExif | vips.ForeignKeepXmp | vips.ForeignKeepIptc
		}
	}
	return flags
}

func (p *VipsProcessor) Transform(ctx context.Context, src SourceInput, ops request.TransformOps, acceptHeader string) (*TransformResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	hasVisualEdits := ops.Width != 0 || ops.Height != 0 || ops.Crop != nil || ops.Pad != nil ||
		ops.Flip != "" || ops.Pixelate > 0 || ops.Blur > 0 || ops.Sharpen > 0 ||
		ops.Rotate != 0 || ops.Trim != nil || ops.Background != nil ||
		ops.Brightness != 1 || ops.Contrast != 1 || ops.Saturation != 1 || ops.Hue != 0 ||
		ops.Grayscale || len(src.WatermarkData) > 0

	// Pass SVGs through raw unless explicit rasterization/transform is requested.
	if isSVGSource(src) && !ops.FormatExplicit && !hasVisualEdits {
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

	shouldStrip := p.cfg.StripMetadata
	if ops.Strip != nil {
		shouldStrip = *ops.Strip
	}
	keepFlags := parseForeignKeep(ops.Keep)
	keepICC := keepFlags&(vips.ForeignKeepIcc|vips.ForeignKeepAll) != 0

	wantAnim := (ops.Anim == nil || *ops.Anim) && ops.Page == 0 && isAnimatableSource(src)
	canShrinkOnLoad := (ops.Width > 0 || ops.Height > 0) &&
		ops.Crop == nil && ops.Trim == nil && ops.Rotate == 0 && ops.FocalPoint == nil &&
		ops.Flip == "" && ops.Pixelate == 0 && ops.Pad == nil &&
		ops.Brightness == 1 && ops.Contrast == 1 && ops.Saturation == 1 && ops.Hue == 0 && !ops.Grayscale &&
		len(src.WatermarkData) == 0 &&
		ops.Fit != "pad" && !(ops.Fit == "cover" && isDirectionalGravity(ops.Gravity)) &&
		!wantAnim && ops.Blur == 0 && ops.Sharpen == 0 && ops.MaxBytes == 0
	// Wait: wantAnim defaults to true on static JPEGs/PNGs too (only animated when pages > 1).
	// Use !canShrinkOnLoad for AccessRandom whenever multi-step edits, SmartCrop, or max_bytes may run.
	needsRandom := !canShrinkOnLoad || wantAnim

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

	inputFormat := vips.ImageTypes[img.Format()]
	if inputFormat == "" {
		inputFormat = "unknown"
	}

	pages := img.Pages()
	if pages > 1 && wantAnim && isAnimatableFormat(inputFormat) && p.cfg.MaxAnimationFrames > 0 && pages > p.cfg.MaxAnimationFrames {
		return nil, fmt.Errorf("%w: %d > %d", ErrTooManyFrames, pages, p.cfg.MaxAnimationFrames)
	}
	animated := pages > 1 && wantAnim && ops.Page == 0 && isAnimatableFormat(inputFormat)

	_ = img.AutoRotate()

	if shouldStrip && !keepICC {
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

	// Pre-resize explicit crop.
	if ops.Crop != nil {
		if err := applyPreCrop(img, ops.Crop, ops.CropGravity); err != nil {
			return nil, fmt.Errorf("crop: %w", err)
		}
	}

	// Explicit rotation after EXIF auto-rotate and crop.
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

	if reqW > 0 || reqH > 0 {
		targetW, targetH := resolveTargetDims(curW, curH, reqW, reqH, ops.Fit)
		if err := p.checkOutputPixels(targetW, targetH); err != nil {
			return nil, err
		}

		canShrinkOnLoad := !animated &&
			ops.Crop == nil && ops.Trim == nil && ops.Rotate == 0 && ops.FocalPoint == nil &&
			ops.Flip == "" && ops.Pixelate == 0 && ops.Pad == nil &&
			ops.Brightness == 1 && ops.Contrast == 1 && ops.Saturation == 1 && ops.Hue == 0 && !ops.Grayscale &&
			len(src.WatermarkData) == 0 &&
			ops.Fit != "pad" && !(ops.Fit == "cover" && isDirectionalGravity(ops.Gravity)) &&
			ops.Blur == 0 && ops.Sharpen == 0 && ops.MaxBytes == 0
		if canShrinkOnLoad {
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
			if shouldStrip && !keepICC {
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

	// Flip / mirror.
	switch ops.Flip {
	case "h":
		if err := img.Flip(vips.DirectionHorizontal); err != nil {
			return nil, fmt.Errorf("flip h: %w", err)
		}
	case "v":
		if err := img.Flip(vips.DirectionVertical); err != nil {
			return nil, fmt.Errorf("flip v: %w", err)
		}
	case "hv":
		if err := img.Flip(vips.DirectionHorizontal); err != nil {
			return nil, fmt.Errorf("flip h: %w", err)
		}
		if err := img.Flip(vips.DirectionVertical); err != nil {
			return nil, fmt.Errorf("flip v: %w", err)
		}
	}

	// Pixelate.
	if ops.Pixelate >= 2 {
		pw, ph := img.Width(), img.Height()
		dw := max(1, pw/ops.Pixelate)
		dh := max(1, ph/ops.Pixelate)
		if dw < pw || dh < ph {
			if err := img.ResizeWithVScale(float64(dw)/float64(pw), float64(dh)/float64(ph), vips.KernelLinear); err != nil {
				return nil, fmt.Errorf("pixelate shrink: %w", err)
			}
			if err := img.ResizeWithVScale(float64(pw)/float64(img.Width()), float64(ph)/float64(img.Height()), vips.KernelNearest); err != nil {
				return nil, fmt.Errorf("pixelate expand: %w", err)
			}
		}
	}

	// Color & tone adjustments.
	if ops.Brightness != 1 || ops.Saturation != 1 || ops.Hue != 0 {
		if err := img.ModulateHSV(ops.Brightness, ops.Saturation, ops.Hue); err != nil {
			return nil, fmt.Errorf("modulate: %w", err)
		}
	}
	if ops.Contrast != 1 {
		if err := applyContrast(img, ops.Contrast); err != nil {
			return nil, fmt.Errorf("contrast: %w", err)
		}
	}
	if ops.Grayscale {
		if err := img.ToColorSpace(vips.InterpretationBW); err != nil {
			return nil, fmt.Errorf("grayscale: %w", err)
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

	// Explicit asymmetric padding (top, right, bottom, left).
	if ops.Pad != nil {
		pw, ph := img.Width(), img.Height()
		newW := pw + ops.Pad.Left + ops.Pad.Right
		newH := ph + ops.Pad.Top + ops.Pad.Bottom
		if err := p.checkOutputPixels(newW, newH); err != nil {
			return nil, err
		}
		bg := vips.ColorRGBA{R: 0, G: 0, B: 0, A: 0}
		if ops.Background != nil {
			bg = vips.ColorRGBA{R: ops.Background.R, G: ops.Background.G, B: ops.Background.B, A: ops.Background.A}
		} else if targetFormat == "jpeg" {
			bg = vips.ColorRGBA{R: 255, G: 255, B: 255, A: 255}
		}
		if err := img.EmbedBackgroundRGBA(ops.Pad.Left, ops.Pad.Top, newW, newH, &bg); err != nil {
			return nil, fmt.Errorf("pad: %w", err)
		}
	}

	// Watermark compositing.
	if len(src.WatermarkData) > 0 {
		if err := applyWatermark(img, src.WatermarkData, ops); err != nil {
			return nil, fmt.Errorf("watermark: %w", err)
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
	outBytes, err := p.exportWithBudget(img, targetFormat, ops, shouldStrip, keepFlags)
	if err != nil {
		return nil, err
	}

	noVisualEdits := !hasVisualEdits && ops.Page == 0 && ops.MaxBytes == 0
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

func applyPreCrop(img *vips.ImageRef, cr *request.CropRect, gravity string) error {
	sw, sh := img.Width(), img.Height()
	var cw, ch, left, top int
	if cr.Normalized {
		cw = clampInt(int(math.Round(cr.Width*float64(sw))), 1, sw)
		ch = clampInt(int(math.Round(cr.Height*float64(sh))), 1, sh)
		if cr.HasOffset {
			left = clampInt(int(math.Round(cr.X*float64(sw))), 0, max(0, sw-cw))
			top = clampInt(int(math.Round(cr.Y*float64(sh))), 0, max(0, sh-ch))
		}
	} else {
		cw = clampInt(int(math.Round(cr.Width)), 1, sw)
		ch = clampInt(int(math.Round(cr.Height)), 1, sh)
		if cr.HasOffset {
			left = clampInt(int(math.Round(cr.X)), 0, max(0, sw-cw))
			top = clampInt(int(math.Round(cr.Y)), 0, max(0, sh-ch))
		}
	}
	if !cr.HasOffset {
		if gravity == "smart" || gravity == "entropy" {
			return img.SmartCrop(cw, ch, mapInteresting(gravity))
		}
		left, top = computeCropOffset(sw, sh, cw, ch, gravity, nil)
	}
	return img.ExtractArea(left, top, cw, ch)
}

func applyContrast(img *vips.ImageRef, c float64) error {
	off := 128.0 * (1.0 - c)
	bands := img.Bands()
	if img.HasAlpha() && bands > 1 {
		a := make([]float64, bands)
		b := make([]float64, bands)
		for i := range bands - 1 {
			a[i] = c
			b[i] = off
		}
		a[bands-1] = 1
		b[bands-1] = 0
		return img.Linear(a, b)
	}
	return img.Linear1(c, off)
}

func applyWatermark(img *vips.ImageRef, wmBytes []byte, ops request.TransformOps) error {
	ip := vips.NewImportParams()
	ip.Access.Set(vips.AccessRandom)
	wm, err := vips.LoadImageFromBuffer(wmBytes, ip)
	if err != nil {
		return err
	}
	defer wm.Close()

	_ = wm.AutoRotate()
	if wm.ColorSpace() != vips.InterpretationSRGB {
		_ = wm.ToColorSpace(vips.InterpretationSRGB)
	}
	if !wm.HasAlpha() {
		if err := wm.AddAlpha(); err != nil {
			return err
		}
	}

	outW, outH := img.Width(), img.Height()
	if ops.WatermarkScale > 0 {
		targetW := max(1, int(math.Round(float64(outW)*ops.WatermarkScale)))
		scale := float64(targetW) / float64(max(1, wm.Width()))
		if err := wm.Resize(scale, vips.KernelLanczos3); err != nil {
			return err
		}
	} else if wm.Width() > outW || wm.Height() > outH {
		scale := min(float64(outW)/float64(wm.Width()), float64(outH)/float64(wm.Height()))
		if err := wm.Resize(scale, vips.KernelLanczos3); err != nil {
			return err
		}
	}

	if ops.WatermarkOpacity < 1.0 {
		bands := wm.Bands()
		if bands >= 4 {
			if err := wm.Linear([]float64{1, 1, 1, ops.WatermarkOpacity}, []float64{0, 0, 0, 0}); err != nil {
				return err
			}
		} else if bands == 2 {
			if err := wm.Linear([]float64{1, ops.WatermarkOpacity}, []float64{0, 0}); err != nil {
				return err
			}
		}
	}

	wmW, wmH := max(1, wm.Width()), max(1, wm.Height())
	if ops.WatermarkPos == "tile" {
		across := max(1, (outW+wmW-1)/wmW)
		down := max(1, (outH+wmH-1)/wmH)
		if err := wm.Replicate(across, down); err != nil {
			return err
		}
		if err := wm.ExtractArea(0, 0, outW, outH); err != nil {
			return err
		}
		return img.Composite(wm, vips.BlendModeOver, 0, 0)
	}

	x, y := computeWatermarkOffset(outW, outH, wmW, wmH, ops.WatermarkPos, ops.WatermarkPad)
	return img.Composite(wm, vips.BlendModeOver, x, y)
}

func computeWatermarkOffset(cw, ch, ww, wh int, pos string, pad int) (int, int) {
	maxX := max(0, cw-ww)
	maxY := max(0, ch-wh)
	switch pos {
	case "center":
		return maxX / 2, maxY / 2
	case "top":
		return maxX / 2, min(pad, maxY)
	case "bottom":
		return maxX / 2, max(0, maxY-pad)
	case "left":
		return min(pad, maxX), maxY / 2
	case "right":
		return max(0, maxX-pad), maxY / 2
	case "tl":
		return min(pad, maxX), min(pad, maxY)
	case "tr":
		return max(0, maxX-pad), min(pad, maxY)
	case "bl":
		return min(pad, maxX), max(0, maxY-pad)
	case "br":
		fallthrough
	default:
		return max(0, maxX-pad), max(0, maxY-pad)
	}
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
		if ops.FocalPoint == nil && (ops.Gravity == "smart" || ops.Gravity == "entropy") {
			return img.SmartCrop(cropW, cropH, mapInteresting(ops.Gravity))
		}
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
		left, top := computePadOffset(targetW, targetH, sw, sh, ops.Gravity)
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

func computePadOffset(tw, th, sw, sh int, gravity string) (int, int) {
	maxL := max(0, tw-sw)
	maxT := max(0, th-sh)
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

func (p *VipsProcessor) exportWithBudget(img *vips.ImageRef, format string, ops request.TransformOps, strip bool, keep vips.ForeignKeep) ([]byte, error) {
	startQ := p.defaultQuality(format, ops.Quality)
	out, err := p.export(img, format, startQ, ops, strip, keep)
	if err != nil || ops.MaxBytes <= 0 || len(out) <= ops.MaxBytes || !formatSupportsQuality(format) {
		return out, err
	}

	// Binary search quality in [10, startQ-1] (up to 5 passes) to satisfy max_bytes.
	lo, hi := 10, max(10, startQ-1)
	best := out
	for range 5 {
		if lo > hi {
			break
		}
		mid := (lo + hi) / 2
		cand, cerr := p.export(img, format, mid, ops, strip, keep)
		if cerr != nil {
			break
		}
		if len(cand) <= ops.MaxBytes {
			best = cand
			lo = mid + 1
		} else {
			if len(cand) < len(best) {
				best = cand
			}
			hi = mid - 1
		}
	}
	return best, nil
}

func formatSupportsQuality(format string) bool {
	switch format {
	case "jpeg", "webp", "avif", "jxl", "heif":
		return true
	}
	return false
}

func (p *VipsProcessor) defaultQuality(format string, override int) int {
	switch format {
	case "jpeg":
		return firstPositive(override, p.cfg.Defaults.JpegQuality, 82)
	case "webp":
		return firstPositive(override, p.cfg.Defaults.WebpQuality, 80)
	case "avif":
		return firstPositive(override, p.cfg.Defaults.AvifQuality, 75)
	case "jxl":
		return firstPositive(override, p.cfg.Defaults.JxlQuality, 80)
	case "heif":
		return firstPositive(override, p.cfg.Defaults.HeifQuality, 80)
	default:
		return override
	}
}

func (p *VipsProcessor) export(img *vips.ImageRef, format string, quality int, ops request.TransformOps, strip bool, keep vips.ForeignKeep) ([]byte, error) {
	lossless := ops.Lossless != nil && *ops.Lossless
	switch format {
	case "jpeg":
		ep := vips.NewJpegExportParams()
		ep.StripMetadata = strip
		ep.Keep = keep
		ep.Quality = quality
		if ops.Progressive != nil {
			ep.Interlace = *ops.Progressive
		}
		b, _, err := img.ExportJpeg(ep)
		return b, err
	case "png":
		ep := vips.NewPngExportParams()
		ep.StripMetadata = strip
		ep.Keep = keep
		if ops.PngPalette != nil && *ops.PngPalette {
			ep.Palette = true
			if quality > 0 {
				ep.Quality = quality
			}
		}
		b, _, err := img.ExportPng(ep)
		return b, err
	case "webp":
		ep := vips.NewWebpExportParams()
		ep.StripMetadata = strip
		ep.Quality = quality
		ep.Lossless = lossless
		ep.ReductionEffort = clampInt(p.cfg.Defaults.WebpEffort, 0, 6)
		b, _, err := img.ExportWebp(ep)
		return b, err
	case "avif":
		ep := vips.NewAvifExportParams()
		ep.StripMetadata = strip
		ep.Keep = keep
		ep.Quality = quality
		ep.Lossless = lossless
		ep.Effort = clampInt(p.cfg.Defaults.AvifEffort, 0, 9)
		b, _, err := img.ExportAvif(ep)
		return b, err
	case "jxl":
		ep := vips.NewJxlExportParams()
		ep.Keep = keep
		if keep == 0 && strip {
			ep.Keep = vips.ForeignKeepNone
		}
		ep.Quality = quality
		ep.Lossless = lossless
		b, _, err := img.ExportJxl(ep)
		return b, err
	case "heif":
		ep := vips.NewHeifExportParams()
		ep.Keep = keep
		if keep == 0 && strip {
			ep.Keep = vips.ForeignKeepNone
		}
		ep.Quality = quality
		ep.Lossless = lossless
		b, _, err := img.ExportHeif(ep)
		return b, err
	case "tiff":
		ep := vips.NewTiffExportParams()
		ep.StripMetadata = strip
		ep.Keep = keep
		if quality > 0 {
			ep.Quality = quality
		}
		b, _, err := img.ExportTiff(ep)
		return b, err
	case "gif":
		ep := vips.NewGifExportParams()
		ep.StripMetadata = strip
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
	format := vips.ImageTypes[img.Format()]
	res := &MetadataResult{
		Width:       w,
		Height:      h,
		Pages:       pages,
		Format:      format,
		HasAlpha:    img.HasAlpha(),
		Animated:    pages > 1 && isAnimatableFormat(format),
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
