package processor

import (
	"bytes"
	"context"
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

func TestVipsProcessor_TransformsAndAutoFormat(t *testing.T) {
	p := NewVipsProcessor(config.DefaultConfig().Processing)
	ctx := context.Background()

	// Opaque JPEG loaded from testdata
	jpgBytes, err := os.ReadFile(filepath.Join("testdata", "christmas-tree.jpg"))
	if err != nil {
		t.Fatal(err)
	}

	// Smart auto format: opaque source + Accept: */* -> JPEG (not PNG!)
	res, err := p.Transform(ctx, SourceInput{Data: jpgBytes}, request.TransformOps{
		Width: 200, Fit: "scale-down", Gravity: "center", Format: "auto", DPR: 1,
	}, "*/*")
	if err != nil {
		t.Fatal(err)
	}
	if res.Format != "jpeg" || res.OutputWidth != 200 {
		t.Fatalf("expected jpeg width=200, got format=%s dims=%dx%d", res.Format, res.OutputWidth, res.OutputHeight)
	}

	// Alpha PNG + Accept: */* -> PNG
	alphaPNG := makePNG(120, 80, color.RGBA{R: 255, G: 0, B: 0, A: 128})
	resAlpha, err := p.Transform(ctx, SourceInput{Data: alphaPNG}, request.TransformOps{
		Fit: "scale-down", Format: "auto", DPR: 1,
	}, "*/*")
	if err != nil {
		t.Fatal(err)
	}
	if resAlpha.Format != "png" {
		t.Fatalf("expected png fallback for alpha image, got %s", resAlpha.Format)
	}

	// Focal-point cover crop
	resFP, err := p.Transform(ctx, SourceInput{Data: jpgBytes}, request.TransformOps{
		Width: 150, Height: 150, Fit: "cover", FocalPoint: &request.FocalPoint{X: 0.2, Y: 0.8}, Format: "webp", DPR: 1,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if resFP.OutputWidth != 150 || resFP.OutputHeight != 150 || resFP.Format != "webp" {
		t.Fatalf("expected 150x150 webp, got %dx%d %s", resFP.OutputWidth, resFP.OutputHeight, resFP.Format)
	}

	// Pad fit with background color
	resPad, err := p.Transform(ctx, SourceInput{Data: alphaPNG}, request.TransformOps{
		Width: 200, Height: 200, Fit: "pad", Background: &request.RGBA{R: 10, G: 20, B: 30, A: 255}, Format: "png", DPR: 1,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if resPad.OutputWidth != 200 || resPad.OutputHeight != 200 {
		t.Fatalf("expected 200x200 padded output, got %dx%d", resPad.OutputWidth, resPad.OutputHeight)
	}

	// scale-down never upscales
	resNoUp, err := p.Transform(ctx, SourceInput{Data: alphaPNG}, request.TransformOps{
		Width: 500, Fit: "scale-down", Format: "png", DPR: 1,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if resNoUp.OutputWidth != 120 || resNoUp.OutputHeight != 80 {
		t.Fatalf("expected scale-down to keep 120x80, got %dx%d", resNoUp.OutputWidth, resNoUp.OutputHeight)
	}

	// SVG raw passthrough
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="50" height="50"><rect width="50" height="50"/></svg>`)
	resSVG, err := p.Transform(ctx, SourceInput{Data: svg}, request.TransformOps{Fit: "scale-down", Format: "auto", DPR: 1}, "image/webp")
	if err != nil {
		t.Fatal(err)
	}
	if resSVG.ContentType != "image/svg+xml" || !bytes.Equal(resSVG.Data, svg) {
		t.Fatalf("expected raw SVG passthrough, got ct=%s", resSVG.ContentType)
	}
}

func TestVipsProcessor_SinglePassMetadataAndPalette(t *testing.T) {
	p := NewVipsProcessor(config.DefaultConfig().Processing)
	ctx := context.Background()

	jpgBytes, err := os.ReadFile(filepath.Join("testdata", "christmas-tree.jpg"))
	if err != nil {
		t.Fatal(err)
	}

	meta, err := p.Metadata(ctx, SourceInput{Data: jpgBytes}, request.MetaOps{
		ThumbHash:  true,
		BlurHash:   true,
		PotatoWebp: true,
		Palette:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Width <= 0 || meta.Height <= 0 || meta.Format != "jpeg" {
		t.Fatalf("unexpected basic metadata: %+v", meta)
	}
	if meta.Thumbhash == "" || meta.Blurhash == "" || meta.PotatoWebp == "" || len(meta.Palette) == 0 {
		t.Fatalf("expected all placeholders & palette populated, got %+v", meta)
	}
}

func TestVipsProcessor_OutputPixelGuard(t *testing.T) {
	cfg := config.DefaultConfig().Processing
	cfg.MaxOutputPixels = 10000
	p := NewVipsProcessor(cfg)

	small := makePNG(50, 50, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	_, err := p.Transform(context.Background(), SourceInput{Data: small}, request.TransformOps{
		Width: 200, Height: 200, Fit: "contain", Format: "png", DPR: 1,
	}, "")
	if err == nil {
		t.Fatal("expected ErrOutputTooLarge")
	}
}
