package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/mediaprocessor"
	"github.com/rs/zerolog/log"
)

func (s *server) handleTransformRequest(w http.ResponseWriter, r *http.Request) {
	info, err := getRequestInfo(s, r, "media", parseTransformQuery)
	if err != nil {
		log.Error().Err(err).Msg("Failed to get request info")
		if httpErr, ok := err.(*HTTPError); ok {
			http.Error(w, httpErr.Message, httpErr.Code)
		} else {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	logger := log.With().Str("method", r.Method).Stringer("url", r.URL).Logger()
	ctx := logger.WithContext(r.Context())
	logger.Debug().Interface("opts", info.RequestParams).Msg("Incoming Request")

	params := info.RequestParams

	// raw requests bypass transformation: serve the original bytes directly
	if params.Raw {
		s.serveRaw(w, r, ctx, info.MediaPath)
		return
	}

	if params.OutputFormat == "" {
		selectedContentType := ""
		acceptedContentTypes := strings.Split(r.Header.Get("Accept"), ",")
		if len(acceptedContentTypes) > 0 {
			for _, acceptedContentType := range acceptedContentTypes {
				if strings.HasPrefix(acceptedContentType, "image/") {
					selectedContentType = strings.TrimSpace(acceptedContentType)
					break
				}
			}
		}
		switch selectedContentType {
		case "image/webp":
			params.OutputFormat = "webp"
		case "image/jpeg":
			params.OutputFormat = "jpeg"
		case "image/png":
			params.OutputFormat = "png"
		case "image/avif":
			params.OutputFormat = "avif"
		case "image/apng":
			params.OutputFormat = "apng"
		}
	}

	// Fast path: stream a cached result straight from disk without buffering
	resultKeyHashed := cache.Sha256Hash(info.MediaPath + "?" + params.String())
	if reader, err := s.resultCache.GetStream(resultKeyHashed); err != nil {
		log.Warn().Err(err).Msg("Failed to open cached result")
	} else if reader != nil {
		if serveCachedResult(w, r, reader) {
			return
		}
	}

	out, err := cache.GetCachedOrFetch(s.resultCache, info.MediaPath+"?"+params.String(), func() ([]byte, error) {
		imageBytes, err := s.getOriginalImage(ctx, info.MediaPath)
		if err != nil {
			return nil, err
		}
		// imageBytes is copied into the output by the processor, so it can be
		// released to the buffer pool when the closure returns
		defer cache.PutBuf(imageBytes)
		if params.OutputFormat == "" {
			params.OutputFormat = "png"
		}

		out, contentType, err := s.mediaProcessor.ProcessTransformRequest(imageBytes, params)
		if err != nil {
			return nil, err
		}
		return concatenateContentTypeAndData(contentType, out), nil
	})
	if err != nil {
		log.Error().Err(err).Msg("Failed to process transform request")
		if httpErr, ok := err.(*HTTPError); ok {
			http.Error(w, httpErr.Message, httpErr.Code)
		} else {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	contentType, out := getContentTypeAndData(out)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	// ServeContent provides Range request support
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(out))
	cache.PutBuf(out)
}

// serveRaw serves the original media bytes without transformation, with
// Range request support. On loader-cache misses it streams the upstream
// response straight through to the client while teeing it into the cache.
func (s *server) serveRaw(w http.ResponseWriter, r *http.Request, ctx context.Context, mediaPath string) {
	key := cache.Sha256Hash(mediaPath)
	if reader, err := s.loaderCache.GetStream(key); err == nil && reader != nil {
		defer reader.Close()
		// sniff the content type from the first bytes
		head := make([]byte, 512)
		n, _ := io.ReadFull(reader, head)
		contentType := http.DetectContentType(head[:n])
		if _, err := reader.Seek(0, io.SeekStart); err != nil {
			http.Error(w, "Failed to read cached original", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.ServeContent(w, r, "", time.Time{}, reader)
		return
	}

	var cacheWriter io.WriteCloser
	if sc, ok := s.loaderCache.(cache.StreamCache); ok {
		var werr error
		cacheWriter, werr = sc.NewWriter(key)
		if werr != nil {
			log.Warn().Err(werr).Msg("Failed to create cache writer")
		}
	}
	if err := s.loader.GetMediaStream(ctx, mediaPath, w, cacheWriter); err != nil {
		// only returned before any headers are written
		log.Error().Err(err).Msg("Failed to stream media")
		http.Error(w, "Failed to fetch media", http.StatusBadGateway)
	}
}

func parseTransformQuery(query url.Values) (*mediaprocessor.TransformOptions, error) {
	transformOpts := &mediaprocessor.TransformOptions{}
	if err := queryDecoder.Decode(transformOpts, query); err != nil {
		return nil, err
	}
	return transformOpts, nil
}
