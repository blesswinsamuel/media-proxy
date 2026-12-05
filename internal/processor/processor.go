package processor

import (
	"context"
	"errors"

	"github.com/blesswinsamuel/media-proxy/internal/request"
)

var (
	ErrImageTooLarge  = errors.New("image exceeds max_input_pixels")
	ErrOutputTooLarge = errors.New("output exceeds max_output_pixels")
	ErrTooManyFrames  = errors.New("animated image exceeds max_animation_frames")
	ErrInvalidFormat  = errors.New("unsupported image format")
)

// SourceInput points to an original image either on disk (FilePath) or in memory (Data),
// along with optional preloaded WatermarkData bytes.
type SourceInput struct {
	FilePath      string
	Data          []byte
	WatermarkData []byte
}

type TransformResult struct {
	Data         []byte
	ContentType  string
	Format       string
	InputFormat  string
	InputWidth   int
	InputHeight  int
	OutputWidth  int
	OutputHeight int
}

type MetadataResult struct {
	Width       int      `json:"width"`
	Height      int      `json:"height"`
	Pages       int      `json:"pages"`
	Format      string   `json:"format"`
	HasAlpha    bool     `json:"hasAlpha"`
	Animated    bool     `json:"animated"`
	AspectRatio float64  `json:"aspectRatio"`
	Thumbhash   string   `json:"thumbhash,omitempty"`
	Blurhash    string   `json:"blurhash,omitempty"`
	PotatoWebp  string   `json:"potatowebp,omitempty"`
	Palette     []string `json:"palette,omitempty"`
}

type Processor interface {
	Transform(ctx context.Context, src SourceInput, ops request.TransformOps, acceptHeader string) (*TransformResult, error)
	Metadata(ctx context.Context, src SourceInput, ops request.MetaOps) (*MetadataResult, error)
}
