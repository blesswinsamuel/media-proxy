package mediaprocessor

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/davidbyttow/govips/v2/vips"
)

var vipsInitOnce sync.Once

func ensureVips() {
	vipsInitOnce.Do(func() {
		vips.LoggingSettings(nil, vips.LogLevelWarning)
		vips.Startup(&vips.Config{
			ConcurrencyLevel: 1,
			MaxCacheFiles:    0,
			MaxCacheMem:      0,
			MaxCacheSize:     0,
		})
	})
}

func TestParseVipsInteresting(t *testing.T) {
	tests := []struct {
		input   string
		want    vips.Interesting
		wantErr bool
	}{
		{"", vips.InterestingNone, false},
		{"none", vips.InterestingNone, false},
		{"centre", vips.InterestingCentre, false},
		{"entropy", vips.InterestingEntropy, false},
		{"attention", vips.InterestingAttention, false},
		{"low", vips.InterestingLow, false},
		{"high", vips.InterestingHigh, false},
		{"all", vips.InterestingAll, false},
		{"last", vips.InterestingLast, false},
		{"invalid", 0, true},
		{"CENTER", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := parseVipsInteresting(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseVipsInteresting(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
				return
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("parseVipsInteresting(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestParseVipsSize(t *testing.T) {
	tests := []struct {
		input   string
		want    vips.Size
		wantErr bool
	}{
		{"", vips.SizeBoth, false},
		{"both", vips.SizeBoth, false},
		{"up", vips.SizeUp, false},
		{"down", vips.SizeDown, false},
		{"force", vips.SizeForce, false},
		{"last", vips.SizeLast, false},
		{"invalid", 0, true},
		{"DOWN", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := parseVipsSize(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseVipsSize(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
				return
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("parseVipsSize(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func makeTestJPEG(width, height int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func makeTestPNG(width, height int, opaque bool) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	alpha := uint8(255)
	if !opaque {
		alpha = 180
	}
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.NRGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: alpha})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func makeTestGrayPNG(width, height int) []byte {
	img := image.NewGray(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetGray(x, y, color.Gray{Y: uint8((x + y) % 256)})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func TestProcessTransformFromFile(t *testing.T) {
	ensureVips()
	dir := t.TempDir()
	jpgPath := filepath.Join(dir, "sample.jpg")
	if err := os.WriteFile(jpgPath, makeTestJPEG(400, 200), 0o600); err != nil {
		t.Fatal(err)
	}

	mp := NewMediaProcessor(MediaProcessorConfig{
		AvifEffort:     0,
		AvifQuality:    75,
		MaxInputPixels: 10_000_000,
		StripMetadata:  true,
	})

	cases := []struct {
		name   string
		params TransformOptions
		wantCT string
		wantW  int
		wantH  int
	}{
		{"width only", TransformOptions{Resize: &TransformOptionsResize{Width: 100}, OutputFormat: "jpeg"}, "image/jpeg", 100, 50},
		{"height only", TransformOptions{Resize: &TransformOptionsResize{Height: 100}, OutputFormat: "png"}, "image/png", 200, 100},
		{"crop attention webp", TransformOptions{Resize: &TransformOptionsResize{Width: 100, Height: 100, Crop: "attention"}, OutputFormat: "webp"}, "image/webp", 100, 100},
		{"avif", TransformOptions{Resize: &TransformOptionsResize{Width: 80}, OutputFormat: "avif"}, "image/avif", 80, 40},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, ct, err := mp.ProcessTransformFromFile(jpgPath, &tc.params)
			if err != nil {
				t.Fatalf("ProcessTransformFromFile error: %v", err)
			}
			if ct != tc.wantCT {
				t.Errorf("content type = %q, want %q", ct, tc.wantCT)
			}
			ref, err := vips.LoadImageFromBuffer(out, nil)
			if err != nil {
				t.Fatalf("decode output: %v", err)
			}
			defer ref.Close()
			if ref.Width() != tc.wantW || ref.Height() != tc.wantH {
				t.Errorf("dimensions = %dx%d, want %dx%d", ref.Width(), ref.Height(), tc.wantW, tc.wantH)
			}
		})
	}
}

func TestMaxInputPixelsGuard(t *testing.T) {
	ensureVips()
	dir := t.TempDir()
	jpgPath := filepath.Join(dir, "big.jpg")
	if err := os.WriteFile(jpgPath, makeTestJPEG(200, 200), 0o600); err != nil {
		t.Fatal(err)
	}

	mp := NewMediaProcessor(MediaProcessorConfig{MaxInputPixels: 10_000}) // 200*200 = 40,000 > 10,000
	if _, _, err := mp.ProcessTransformFromFile(jpgPath, &TransformOptions{OutputFormat: "webp"}); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("expected ErrImageTooLarge from transform, got %v", err)
	}
	if _, err := mp.ProcessMetadataFromFile(jpgPath, &MetadataOptions{ThumbHash: true}); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("expected ErrImageTooLarge from metadata with hash, got %v", err)
	}
}

func TestProcessMetadataFromFileColorspaces(t *testing.T) {
	ensureVips()
	dir := t.TempDir()
	inputs := map[string][]byte{
		"rgb.jpg":  makeTestJPEG(160, 120),
		"rgba.png": makeTestPNG(160, 120, false),
		"gray.png": makeTestGrayPNG(160, 120),
	}
	mp := NewMediaProcessor(MediaProcessorConfig{})

	for name, data := range inputs {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, data, 0o600); err != nil {
				t.Fatal(err)
			}
			// Header-only
			rawMeta, err := mp.ProcessMetadataFromFile(p, &MetadataOptions{})
			if err != nil {
				t.Fatalf("header metadata error: %v", err)
			}
			var m MetadataResponse
			if err := json.Unmarshal(rawMeta, &m); err != nil {
				t.Fatal(err)
			}
			if m.Width != 160 || m.Height != 120 {
				t.Errorf("dims = %dx%d, want 160x120", m.Width, m.Height)
			}

			// With all placeholders (exercises ToGoImage() on RGB, RGBA, Grayscale)
			rawFull, err := mp.ProcessMetadataFromFile(p, &MetadataOptions{
				BlurHash:   true,
				ThumbHash:  true,
				PotatoWebp: true,
			})
			if err != nil {
				t.Fatalf("full metadata error: %v", err)
			}
			var full MetadataResponse
			if err := json.Unmarshal(rawFull, &full); err != nil {
				t.Fatal(err)
			}
			if full.Blurhash == "" || full.Thumbhash == "" || full.PotatoWebp == "" {
				t.Errorf("missing placeholder fields: %+v", full)
			}
		})
	}
}

func BenchmarkProcessMetadataRequest(b *testing.B) {
	ensureVips()

	imageBytes := makeTestJPEG(2560, 1600)
	params := &MetadataOptions{
		ThumbHash: true,
	}

	mp := NewMediaProcessor(MediaProcessorConfig{})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := mp.ProcessMetadataRequest(imageBytes, params)
		if err != nil {
			b.Fatalf("failed to process metadata: %v", err)
		}
	}
}

func BenchmarkProcessTransformFromFile(b *testing.B) {
	ensureVips()
	p := filepath.Join(b.TempDir(), "bench.jpg")
	if err := os.WriteFile(p, makeTestJPEG(2560, 1600), 0o600); err != nil {
		b.Fatal(err)
	}
	mp := NewMediaProcessor(MediaProcessorConfig{StripMetadata: true})
	params := &TransformOptions{
		Resize:       &TransformOptionsResize{Width: 400},
		OutputFormat: "webp",
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, err := mp.ProcessTransformFromFile(p, params)
		if err != nil {
			b.Fatalf("failed to transform: %v", err)
		}
	}
}
