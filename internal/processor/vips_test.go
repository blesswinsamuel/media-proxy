package processor

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/blesswinsamuel/media-proxy/internal/config"
	"github.com/blesswinsamuel/media-proxy/internal/request"
	"github.com/davidbyttow/govips/v2/vips"
)

func TestMain(m *testing.M) {
	vips.LoggingSettings(nil, vips.LogLevelWarning)
	vips.Startup(&vips.Config{ConcurrencyLevel: 2})
	code := m.Run()
	vips.Shutdown()
	os.Exit(code)
}

func makePNG(w, h int, c color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func boolPtr(b bool) *bool { return &b }

func TestVipsProcessor_Transform(t *testing.T) {
	jpgBytes, err := os.ReadFile(filepath.Join("testdata", "christmas-tree.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	alphaPNG := makePNG(120, 80, color.RGBA{R: 255, G: 0, B: 0, A: 128})
	smallPNG := makePNG(50, 50, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	wmPNG := makePNG(40, 20, color.RGBA{R: 255, G: 255, B: 255, A: 200})
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="50" height="50"><rect width="50" height="50"/></svg>`)

	tests := []struct {
		name      string
		maxOutPx  int64
		src       SourceInput
		ops       request.TransformOps
		accept    string
		wantFmt   string
		wantCT    string
		wantW     int
		wantH     int
		wantMaxB  int
		wantBytes []byte
		wantErr   error
	}{
		{
			name:    "opaque auto fallback chooses jpeg",
			src:     SourceInput{Data: jpgBytes},
			ops:     request.TransformOps{Width: 200, Fit: "scale-down", Gravity: "center", Format: "auto", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			accept:  "*/*",
			wantFmt: "jpeg",
			wantW:   200,
		},
		{
			name:    "alpha auto fallback chooses png",
			src:     SourceInput{Data: alphaPNG},
			ops:     request.TransformOps{Fit: "scale-down", Format: "auto", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			accept:  "*/*",
			wantFmt: "png",
			wantW:   120,
			wantH:   80,
		},
		{
			name:    "focal point cover crop",
			src:     SourceInput{Data: jpgBytes},
			ops:     request.TransformOps{Width: 150, Height: 150, Fit: "cover", FocalPoint: &request.FocalPoint{X: 0.2, Y: 0.8}, Format: "webp", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			wantFmt: "webp",
			wantW:   150,
			wantH:   150,
		},
		{
			name:    "smart cover crop combined with blur uses SmartCrop",
			src:     SourceInput{Data: jpgBytes},
			ops:     request.TransformOps{Width: 160, Height: 120, Fit: "cover", Gravity: "smart", Blur: 1.5, Format: "webp", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			wantFmt: "webp",
			wantW:   160,
			wantH:   120,
		},
		{
			name:    "pre-resize normalized crop",
			src:     SourceInput{Data: jpgBytes},
			ops:     request.TransformOps{Crop: &request.CropRect{Width: 0.5, Height: 0.5, X: 0.25, Y: 0.25, HasOffset: true, Normalized: true}, Width: 100, Fit: "scale-down", Format: "jpeg", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			wantFmt: "jpeg",
			wantW:   100,
		},
		{
			name:    "pad fit with tl gravity",
			src:     SourceInput{Data: alphaPNG},
			ops:     request.TransformOps{Width: 200, Height: 200, Fit: "pad", Gravity: "tl", Background: &request.RGBA{R: 10, G: 20, B: 30, A: 255}, Format: "png", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			wantFmt: "png",
			wantW:   200,
			wantH:   200,
		},
		{
			name:    "explicit asymmetric padding",
			src:     SourceInput{Data: smallPNG},
			ops:     request.TransformOps{Pad: &request.Padding{Top: 10, Right: 20, Bottom: 30, Left: 40}, Background: &request.RGBA{R: 255, G: 255, B: 255, A: 255}, Fit: "scale-down", Format: "png", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			wantFmt: "png",
			wantW:   110,
			wantH:   90,
		},
		{
			name:    "flip pixelate and color adjustments",
			src:     SourceInput{Data: jpgBytes},
			ops:     request.TransformOps{Width: 120, Flip: "hv", Pixelate: 6, Brightness: 1.1, Contrast: 1.2, Saturation: 0.8, Hue: 10, Grayscale: true, Fit: "scale-down", Format: "png", DPR: 1},
			wantFmt: "png",
			wantW:   120,
		},
		{
			name:    "watermark positioned and tiled",
			src:     SourceInput{Data: jpgBytes, WatermarkData: wmPNG},
			ops:     request.TransformOps{Width: 200, Fit: "scale-down", Format: "webp", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1, WatermarkPos: "br", WatermarkOpacity: 0.4, WatermarkScale: 0.25, WatermarkPad: 10},
			wantFmt: "webp",
			wantW:   200,
		},
		{
			name:    "watermark tiled",
			src:     SourceInput{Data: jpgBytes, WatermarkData: wmPNG},
			ops:     request.TransformOps{Width: 200, Fit: "scale-down", Format: "webp", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1, WatermarkPos: "tile", WatermarkOpacity: 0.3, WatermarkScale: 0.2},
			wantFmt: "webp",
			wantW:   200,
		},
		{
			name:    "progressive jpeg and keep copyright",
			src:     SourceInput{Data: jpgBytes},
			ops:     request.TransformOps{Width: 180, Fit: "scale-down", Format: "jpeg", FormatExplicit: true, Progressive: boolPtr(true), Keep: "copyright", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			wantFmt: "jpeg",
			wantW:   180,
		},
		{
			name:    "png palette quantization",
			src:     SourceInput{Data: jpgBytes},
			ops:     request.TransformOps{Width: 120, Fit: "scale-down", Format: "png", FormatExplicit: true, PngPalette: boolPtr(true), Quality: 70, DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			wantFmt: "png",
			wantW:   120,
		},
		{
			name:    "jxl output",
			src:     SourceInput{Data: jpgBytes},
			ops:     request.TransformOps{Width: 120, Fit: "scale-down", Format: "jxl", FormatExplicit: true, DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			wantFmt: "jxl",
			wantCT:  "image/jxl",
			wantW:   120,
		},
		{
			name:     "max_bytes search fits budget",
			src:      SourceInput{Data: jpgBytes},
			ops:      request.TransformOps{Width: 300, Fit: "scale-down", Format: "jpeg", FormatExplicit: true, MaxBytes: 12000, DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			wantFmt:  "jpeg",
			wantW:    300,
			wantMaxB: 12000,
		},
		{
			name:    "scale-down never upscales",
			src:     SourceInput{Data: alphaPNG},
			ops:     request.TransformOps{Width: 500, Fit: "scale-down", Format: "png", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			wantFmt: "png",
			wantW:   120,
			wantH:   80,
		},
		{
			name:      "svg raw passthrough",
			src:       SourceInput{Data: svgBytes},
			ops:       request.TransformOps{Fit: "scale-down", Format: "auto", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			accept:    "image/webp",
			wantFmt:   "svg",
			wantCT:    "image/svg+xml",
			wantBytes: svgBytes,
		},
		{
			name:     "max_output_pixels guard",
			maxOutPx: 10000,
			src:      SourceInput{Data: smallPNG},
			ops:      request.TransformOps{Width: 200, Height: 200, Fit: "contain", Format: "png", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			wantErr:  ErrOutputTooLarge,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig().Processing
			if tc.maxOutPx > 0 {
				cfg.MaxOutputPixels = tc.maxOutPx
			}
			p := NewVipsProcessor(cfg)
			res, err := p.Transform(context.Background(), tc.src, tc.ops, tc.accept)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantFmt != "" && res.Format != tc.wantFmt {
				t.Fatalf("expected format %q, got %q", tc.wantFmt, res.Format)
			}
			if tc.wantCT != "" && res.ContentType != tc.wantCT {
				t.Fatalf("expected content-type %q, got %q", tc.wantCT, res.ContentType)
			}
			if tc.wantW > 0 && res.OutputWidth != tc.wantW {
				t.Fatalf("expected width %d, got %d", tc.wantW, res.OutputWidth)
			}
			if tc.wantH > 0 && res.OutputHeight != tc.wantH {
				t.Fatalf("expected height %d, got %d", tc.wantH, res.OutputHeight)
			}
			if tc.wantMaxB > 0 && len(res.Data) > tc.wantMaxB {
				t.Fatalf("expected output <= %d bytes, got %d", tc.wantMaxB, len(res.Data))
			}
			if tc.wantBytes != nil && !bytes.Equal(res.Data, tc.wantBytes) {
				t.Fatalf("expected exact passthrough bytes")
			}
		})
	}
}

func TestVipsProcessor_Metadata(t *testing.T) {
	jpgBytes, err := os.ReadFile(filepath.Join("testdata", "christmas-tree.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	p := NewVipsProcessor(config.DefaultConfig().Processing)

	tests := []struct {
		name             string
		ops              request.MetaOps
		wantPlaceholders bool
	}{
		{name: "basic metadata only", ops: request.MetaOps{}, wantPlaceholders: false},
		{
			name:             "single-pass placeholders and palette",
			ops:              request.MetaOps{ThumbHash: true, BlurHash: true, PotatoWebp: true, Palette: true},
			wantPlaceholders: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			meta, err := p.Metadata(context.Background(), SourceInput{Data: jpgBytes}, tc.ops)
			if err != nil {
				t.Fatal(err)
			}
			if meta.Width <= 0 || meta.Height <= 0 || meta.Format != "jpeg" {
				t.Fatalf("unexpected basic metadata: %+v", meta)
			}
			hasAll := meta.Thumbhash != "" && meta.Blurhash != "" && meta.PotatoWebp != "" && len(meta.Palette) > 0
			if hasAll != tc.wantPlaceholders {
				t.Fatalf("placeholders=%v, want %v (meta=%+v)", hasAll, tc.wantPlaceholders, meta)
			}
		})
	}
}
