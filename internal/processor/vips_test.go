package processor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"os"
	"path/filepath"
	"strings"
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

func makeAnimatedGIF(frames, w, h int) []byte {
	palette := color.Palette{
		color.RGBA{R: 255, G: 0, B: 0, A: 255},
		color.RGBA{R: 0, G: 255, B: 0, A: 255},
		color.RGBA{R: 0, G: 0, B: 255, A: 255},
	}
	g := &gif.GIF{}
	for i := range frames {
		img := image.NewPaletted(image.Rect(0, 0, w, h), palette)
		idx := uint8(i % len(palette))
		for y := range h {
			for x := range w {
				img.SetColorIndex(x, y, idx)
			}
		}
		g.Image = append(g.Image, img)
		g.Delay = append(g.Delay, 10)
	}
	var buf bytes.Buffer
	_ = gif.EncodeAll(&buf, g)
	return buf.Bytes()
}

func makeMultiPagePDF(numPages, widthPt, heightPt int) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")

	totalObjs := 2 + numPages
	offsets := make([]int, totalObjs+1)

	offsets[1] = buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")

	var kids strings.Builder
	for i := range numPages {
		if i > 0 {
			kids.WriteByte(' ')
		}
		fmt.Fprintf(&kids, "%d 0 R", 3+i)
	}
	offsets[2] = buf.Len()
	fmt.Fprintf(&buf, "2 0 obj\n<< /Type /Pages /Kids [%s] /Count %d >>\nendobj\n", kids.String(), numPages)

	for i := range numPages {
		id := 3 + i
		offsets[id] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] >>\nendobj\n", id, widthPt, heightPt)
	}

	xrefPos := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", totalObjs+1)
	for id := 1; id <= totalObjs; id++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[id])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", totalObjs+1, xrefPos)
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
	pdfBytes := makeMultiPagePDF(24, 612, 792)
	animGIF := makeAnimatedGIF(3, 60, 40)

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
		wantMaxW  int
		wantMaxH  int
		wantPages int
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
		{
			name:      "24-page pdf page=1 dpi=300 webp loads single page",
			src:       SourceInput{Data: pdfBytes},
			ops:       request.TransformOps{Page: 1, DPI: 300, Fit: "scale-down", Format: "auto", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			accept:    "image/webp,*/*",
			wantFmt:   "webp",
			wantW:     2550,
			wantH:     3300,
			wantPages: 1,
		},
		{
			name:      "24-page pdf page=2 dpi=300 avif loads single page",
			src:       SourceInput{Data: pdfBytes},
			ops:       request.TransformOps{Page: 2, DPI: 300, Fit: "scale-down", Format: "auto", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			accept:    "image/avif,image/webp,*/*",
			wantFmt:   "avif",
			wantW:     2550,
			wantH:     3300,
			wantPages: 1,
		},
		{
			name:      "24-page pdf thumbnail scale-down single page",
			src:       SourceInput{Data: pdfBytes},
			ops:       request.TransformOps{Width: 300, Height: 450, Fit: "scale-down", Page: 1, DPI: 200, Format: "auto", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			accept:    "image/webp,*/*",
			wantFmt:   "webp",
			wantW:     300,
			wantMaxH:  450,
			wantPages: 1,
		},
		{
			name:      "24-page pdf without page param renders only page 1",
			src:       SourceInput{Data: pdfBytes},
			ops:       request.TransformOps{Width: 300, Fit: "scale-down", Format: "auto", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			accept:    "image/webp,*/*",
			wantFmt:   "webp",
			wantW:     300,
			wantMaxH:  450,
			wantPages: 1,
		},
		{
			name:      "animated gif preserves frames by default",
			src:       SourceInput{Data: animGIF},
			ops:       request.TransformOps{Fit: "scale-down", Format: "auto", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			accept:    "image/avif,image/webp,*/*",
			wantFmt:   "webp",
			wantW:     60,
			wantH:     120, // libvips toilet-roll height: 3 frames * 40px
			wantPages: 3,
		},
		{
			name:      "animated gif with page=1 renders single static frame",
			src:       SourceInput{Data: animGIF},
			ops:       request.TransformOps{Page: 1, Fit: "scale-down", Format: "auto", DPR: 1, Brightness: 1, Contrast: 1, Saturation: 1},
			accept:    "image/avif,image/webp,*/*",
			wantFmt:   "avif",
			wantW:     60,
			wantH:     40,
			wantPages: 1,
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
			if tc.wantMaxW > 0 && res.OutputWidth > tc.wantMaxW {
				t.Fatalf("expected width <= %d, got %d", tc.wantMaxW, res.OutputWidth)
			}
			if tc.wantMaxH > 0 && res.OutputHeight > tc.wantMaxH {
				t.Fatalf("expected height <= %d, got %d", tc.wantMaxH, res.OutputHeight)
			}
			if tc.wantPages > 0 {
				ip := vips.NewImportParams()
				ip.NumPages.Set(-1)
				dec, decErr := vips.LoadImageFromBuffer(res.Data, ip)
				if decErr != nil {
					t.Fatalf("decode output for pages check: %v", decErr)
				}
				gotPages := dec.Pages()
				dec.Close()
				if gotPages != tc.wantPages {
					t.Fatalf("expected %d output pages/frames, got %d", tc.wantPages, gotPages)
				}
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
	pdfBytes := makeMultiPagePDF(24, 612, 792)
	animGIF := makeAnimatedGIF(3, 60, 40)
	p := NewVipsProcessor(config.DefaultConfig().Processing)

	tests := []struct {
		name             string
		data             []byte
		ops              request.MetaOps
		wantFmt          string
		wantW            int
		wantH            int
		wantPages        int
		wantAnimated     bool
		wantPlaceholders bool
	}{
		{name: "basic metadata only", data: jpgBytes, ops: request.MetaOps{}, wantFmt: "jpeg", wantPages: 1},
		{
			name:             "single-pass placeholders and palette",
			data:             jpgBytes,
			ops:              request.MetaOps{ThumbHash: true, BlurHash: true, PotatoWebp: true, Palette: true},
			wantFmt:          "jpeg",
			wantPages:        1,
			wantPlaceholders: true,
		},
		{
			name:         "24-page pdf metadata reports pages=24 animated=false",
			data:         pdfBytes,
			ops:          request.MetaOps{DPI: 300, Page: 1},
			wantFmt:      "pdf",
			wantW:        2550,
			wantH:        3300,
			wantPages:    24,
			wantAnimated: false,
		},
		{
			name:         "animated gif metadata reports pages=3 animated=true",
			data:         animGIF,
			ops:          request.MetaOps{},
			wantFmt:      "gif",
			wantW:        60,
			wantH:        40,
			wantPages:    3,
			wantAnimated: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			meta, err := p.Metadata(context.Background(), SourceInput{Data: tc.data}, tc.ops)
			if err != nil {
				t.Fatal(err)
			}
			if meta.Width <= 0 || meta.Height <= 0 || meta.Format != tc.wantFmt {
				t.Fatalf("unexpected basic metadata: %+v", meta)
			}
			if tc.wantW > 0 && meta.Width != tc.wantW {
				t.Fatalf("width=%d, want %d", meta.Width, tc.wantW)
			}
			if tc.wantH > 0 && meta.Height != tc.wantH {
				t.Fatalf("height=%d, want %d", meta.Height, tc.wantH)
			}
			if tc.wantPages > 0 && meta.Pages != tc.wantPages {
				t.Fatalf("pages=%d, want %d", meta.Pages, tc.wantPages)
			}
			if meta.Animated != tc.wantAnimated {
				t.Fatalf("animated=%v, want %v", meta.Animated, tc.wantAnimated)
			}
			hasAll := meta.Thumbhash != "" && meta.Blurhash != "" && meta.PotatoWebp != "" && len(meta.Palette) > 0
			if hasAll != tc.wantPlaceholders {
				t.Fatalf("placeholders=%v, want %v (meta=%+v)", hasAll, tc.wantPlaceholders, meta)
			}
		})
	}
}
