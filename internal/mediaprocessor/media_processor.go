package mediaprocessor

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/bbrks/go-blurhash"
	"github.com/davidbyttow/govips/v2/vips"
	"github.com/rs/zerolog/log"
	"go.n16f.net/thumbhash"
)

// ErrImageTooLarge is returned when an input image's pixel count exceeds
// MediaProcessorConfig.MaxInputPixels.
var ErrImageTooLarge = errors.New("image exceeds maximum allowed pixels")

type ReadOptions struct {
	Dpi  int `query:"dpi"`
	Page int `query:"page"`
}

type MetadataOptions struct {
	Read ReadOptions `query:"read"`
	// https://evanw.github.io/thumbhash/
	ThumbHash bool `query:"thumbhash"`
	// https://github.com/woltapp/blurhash
	BlurHash   bool `query:"blurhash"`
	PotatoWebp bool `query:"potatowebp"`
}

func (mo *MetadataOptions) String() string {
	jsonStr, err := json.Marshal(mo)
	if err != nil {
		panic(err) // this should never happen if the struct is valid
	}
	return string(jsonStr)
}

type TransformOptionsResize struct {
	Width  int    `query:"width"`
	Height int    `query:"height"`
	Crop   string `query:"crop"`
	Size   string `query:"size"`
	// Method  string // fill or fit
	// Gravity string // valid if method is fill. top, bottom, left, right, center, top right, top left, bottom right, bottom left, smart
}
type TransformOptions struct {
	Raw          bool                    `query:"raw"`
	Read         ReadOptions             `query:"read"`
	Resize       *TransformOptionsResize `query:"resize"`
	OutputFormat string                  `query:"outputFormat"`
}

func (to *TransformOptions) String() string {
	jsonStr, err := json.Marshal(to)
	if err != nil {
		panic(err) // this should never happen if the struct is valid
	}
	return string(jsonStr)
}

type MediaProcessor struct {
	AvifEffort     int
	AvifQuality    int
	MaxInputPixels int64
	StripMetadata  bool
}

type MediaProcessorConfig struct {
	AvifEffort     int
	AvifQuality    int
	MaxInputPixels int64 // 0 = unlimited
	StripMetadata  bool
}

func NewMediaProcessor(config MediaProcessorConfig) *MediaProcessor {
	return &MediaProcessor{
		AvifEffort:     config.AvifEffort,
		AvifQuality:    config.AvifQuality,
		MaxInputPixels: config.MaxInputPixels,
		StripMetadata:  config.StripMetadata,
	}
}

func getContentType(imageBytes []byte) string {
	contentType := http.DetectContentType(imageBytes)
	// http.DetectContentType cannot distinguish SVG from generic XML/text.
	// Check for an <svg element in the first 512 bytes to identify SVGs correctly.
	if contentType == "text/xml; charset=utf-8" || contentType == "text/plain; charset=utf-8" {
		sniff := strings.ToLower(string(imageBytes[:min(512, len(imageBytes))]))
		if strings.Contains(sniff, "<svg") {
			contentType = "image/svg+xml"
		}
	}
	return contentType
}

func parseVipsInteresting(interesting string) (vips.Interesting, error) {
	switch interesting {
	case "none", "":
		return vips.InterestingNone, nil
	case "centre":
		return vips.InterestingCentre, nil
	case "entropy":
		return vips.InterestingEntropy, nil
	case "attention":
		return vips.InterestingAttention, nil
	case "low":
		return vips.InterestingLow, nil
	case "high":
		return vips.InterestingHigh, nil
	case "all":
		return vips.InterestingAll, nil
	case "last":
		return vips.InterestingLast, nil
	default:
		return 0, fmt.Errorf("invalid interesting parameter: %s", interesting)
	}
}

func parseVipsSize(size string) (vips.Size, error) {
	switch size {
	case "both", "":
		return vips.SizeBoth, nil
	case "up":
		return vips.SizeUp, nil
	case "down":
		return vips.SizeDown, nil
	case "force":
		return vips.SizeForce, nil
	case "last":
		return vips.SizeLast, nil
	default:
		return 0, fmt.Errorf("invalid size parameter: %s", size)
	}
}

func buildImportParams(read ReadOptions) *vips.ImportParams {
	importParams := vips.NewImportParams()
	importParams.Access.Set(vips.AccessSequential)
	if read.Dpi > 0 {
		importParams.Density.Set(read.Dpi)
	}
	if read.Page > 0 {
		importParams.Page.Set(read.Page - 1)
	}
	return importParams
}

func buildThumbnailParams(read ReadOptions) *vips.ImportParams {
	if read.Dpi <= 0 && read.Page <= 0 {
		return nil
	}
	p := &vips.ImportParams{}
	if read.Dpi > 0 {
		p.Density.Set(read.Dpi)
	}
	if read.Page > 0 {
		p.Page.Set(read.Page - 1)
	}
	return p
}

func loadImage(filePath string, imageBytes []byte, importParams *vips.ImportParams) (*vips.ImageRef, error) {
	if filePath != "" {
		return vips.LoadImageFromFile(filePath, importParams)
	}
	return vips.LoadImageFromBuffer(imageBytes, importParams)
}

func loadThumbnail(filePath string, imageBytes []byte, width, height int, crop vips.Interesting, size vips.Size, thumbParams *vips.ImportParams) (*vips.ImageRef, error) {
	if filePath != "" {
		return vips.LoadThumbnailFromFile(filePath, width, height, crop, size, thumbParams)
	}
	return vips.LoadThumbnailFromBuffer(imageBytes, width, height, crop, size, thumbParams)
}

func (mp *MediaProcessor) checkPixelLimit(width, height int) error {
	if mp.MaxInputPixels > 0 && int64(width)*int64(height) > mp.MaxInputPixels {
		return fmt.Errorf("%w: %dx%d (%d > %d)", ErrImageTooLarge, width, height, int64(width)*int64(height), mp.MaxInputPixels)
	}
	return nil
}

// ProcessTransformRequest transforms an in-memory image buffer according to params.
func (mp *MediaProcessor) ProcessTransformRequest(imageBytes []byte, params *TransformOptions) ([]byte, string, error) {
	log.Debug().Int("size", len(imageBytes)).Interface("params", params).Msg("Processing transform request")
	if params.Raw {
		return imageBytes, getContentType(imageBytes), nil
	}
	return mp.processTransform("", imageBytes, params)
}

// ProcessTransformFromFile transforms an image directly from filePath using
// libvips shrink-on-load and sequential streaming without buffering the input
// in Go memory.
func (mp *MediaProcessor) ProcessTransformFromFile(filePath string, params *TransformOptions) ([]byte, string, error) {
	log.Debug().Str("filePath", filePath).Interface("params", params).Msg("Processing transform request from file")
	if params.Raw {
		data, err := os.ReadFile(filePath)
		if err != nil {
			return nil, "", fmt.Errorf("failed to read file: %w", err)
		}
		return data, getContentType(data), nil
	}
	return mp.processTransform(filePath, nil, params)
}

func (mp *MediaProcessor) processTransform(filePath string, imageBytes []byte, params *TransformOptions) ([]byte, string, error) {
	importParams := buildImportParams(params.Read)

	img, err := loadImage(filePath, imageBytes, importParams)
	if err != nil {
		return nil, "", fmt.Errorf("failed to load image: %v", err)
	}
	defer func() {
		if img != nil {
			img.Close()
		}
	}()

	origW := img.Width()
	origH := img.Height()
	if err := mp.checkPixelLimit(origW, origH); err != nil {
		return nil, "", err
	}

	if resize := params.Resize; resize != nil {
		crop, err := parseVipsInteresting(resize.Crop)
		if err != nil {
			return nil, "", fmt.Errorf("invalid crop parameter: %w", err)
		}
		size, err := parseVipsSize(resize.Size)
		if err != nil {
			return nil, "", fmt.Errorf("invalid size parameter: %w", err)
		}

		width := resize.Width
		height := resize.Height
		if width > 0 || height > 0 {
			if width == 0 && origH > 0 {
				width = max(1, height*origW/origH)
			}
			if height == 0 && origW > 0 {
				height = max(1, width*origH/origW)
			}
			// Re-open with vips_thumbnail so libvips uses shrink-on-load
			// (JPEG DCT scaling, WebP/PDF/SVG preshrink) instead of decoding full-res.
			img.Close()
			img = nil
			img, err = loadThumbnail(filePath, imageBytes, width, height, crop, size, buildThumbnailParams(params.Read))
			if err != nil {
				return nil, "", fmt.Errorf("failed to resize image: %w", err)
			}
		}
	}

	switch params.OutputFormat {
	case "jpeg":
		ep := vips.NewJpegExportParams()
		ep.Interlace = false
		ep.StripMetadata = mp.StripMetadata
		outputBytes, _, err := img.ExportJpeg(ep)
		return outputBytes, "image/jpeg", err
	case "png":
		ep := vips.NewPngExportParams()
		ep.StripMetadata = mp.StripMetadata
		outputBytes, _, err := img.ExportPng(ep)
		return outputBytes, "image/png", err
	case "avif":
		ep := vips.NewAvifExportParams()
		ep.StripMetadata = mp.StripMetadata
		// Lower effort = much faster encoding with a small size penalty.
		// Effort 0 (fastest) can produce visibly worse output; 0-2 is a good
		// CPU/size tradeoff for serving on small containers.
		if mp.AvifEffort >= 0 && mp.AvifEffort <= 9 {
			ep.Effort = mp.AvifEffort
		}
		if mp.AvifQuality > 0 {
			ep.Quality = mp.AvifQuality
		}
		outputBytes, _, err := img.ExportAvif(ep)
		return outputBytes, "image/avif", err
	case "webp":
		ep := vips.NewWebpExportParams()
		ep.StripMetadata = mp.StripMetadata
		ep.ReductionEffort = 3
		outputBytes, _, err := img.ExportWebp(ep)
		return outputBytes, "image/webp", err
	default:
		return nil, "", fmt.Errorf("invalid output format: %s", params.OutputFormat)
	}
}

type MetadataResponse struct {
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	NoOfPages  int    `json:"noOfPages"`
	Format     string `json:"format"`
	Blurhash   string `json:"blurhash,omitempty"`
	Thumbhash  string `json:"thumbhash,omitempty"`
	PotatoWebp string `json:"potatowebp,omitempty"`
}

// ProcessMetadataRequest extracts image metadata and optional placeholders from imageBytes.
func (mp *MediaProcessor) ProcessMetadataRequest(imageBytes []byte, params *MetadataOptions) ([]byte, error) {
	return mp.processMetadata("", imageBytes, params)
}

// ProcessMetadataFromFile extracts image metadata and optional placeholders directly
// from filePath without buffering the source image in Go memory.
func (mp *MediaProcessor) ProcessMetadataFromFile(filePath string, params *MetadataOptions) ([]byte, error) {
	return mp.processMetadata(filePath, nil, params)
}

func (mp *MediaProcessor) processMetadata(filePath string, imageBytes []byte, params *MetadataOptions) ([]byte, error) {
	importParams := buildImportParams(params.Read)

	img, err := loadImage(filePath, imageBytes, importParams)
	if err != nil {
		return nil, fmt.Errorf("failed to load image: %v", err)
	}
	defer func() {
		if img != nil {
			img.Close()
		}
	}()

	origW := img.Width()
	origH := img.Height()
	metadata := MetadataResponse{
		Width:     origW,
		Height:    origH,
		NoOfPages: img.Pages(),
		Format:    vips.ImageTypes[img.Format()],
	}

	if params.BlurHash || params.ThumbHash || params.PotatoWebp {
		if err := mp.checkPixelLimit(origW, origH); err != nil {
			return nil, err
		}
		thumbW := 16
		thumbH := 16
		if origW > 0 && origH > 0 {
			thumbH = max(1, 16*origH/origW)
		}
		img.Close()
		img = nil
		img, err = loadThumbnail(filePath, imageBytes, thumbW, thumbH, vips.InterestingNone, vips.SizeBoth, buildThumbnailParams(params.Read))
		if err != nil {
			return nil, fmt.Errorf("failed to resize image: %v", err)
		}

		if params.BlurHash || params.ThumbHash {
			gimg, err := img.ToGoImage()
			if err != nil {
				return nil, fmt.Errorf("failed to convert image: %v", err)
			}
			if params.BlurHash {
				hash, err := blurhash.Encode(5, 5, gimg)
				if err != nil {
					return nil, fmt.Errorf("failed to encode blurhash: %v", err)
				}
				metadata.Blurhash = hash
			}
			if params.ThumbHash {
				metadata.Thumbhash = base64.StdEncoding.EncodeToString(thumbhash.EncodeImage(gimg))
			}
		}
		if params.PotatoWebp {
			if params.BlurHash || params.ThumbHash {
				// Previous ToGoImage() consumed the sequential thumbnail stream;
				// reload the tiny shrink-on-load thumbnail for WebP export.
				img.Close()
				img = nil
				img, err = loadThumbnail(filePath, imageBytes, thumbW, thumbH, vips.InterestingNone, vips.SizeBoth, buildThumbnailParams(params.Read))
				if err != nil {
					return nil, fmt.Errorf("failed to resize image: %v", err)
				}
			}
			ep := vips.NewWebpExportParams()
			ep.Quality = 0
			ep.StripMetadata = true
			outputBytes, _, err := img.ExportWebp(ep)
			if err != nil {
				return nil, fmt.Errorf("failed to export image: %v", err)
			}
			metadata.PotatoWebp = base64.StdEncoding.EncodeToString(outputBytes)
		}
	}

	res, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal metadata: %v", err)
	}
	return res, nil
}
