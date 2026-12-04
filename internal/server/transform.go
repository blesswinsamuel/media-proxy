package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/mediaprocessor"
	"github.com/rs/zerolog/log"
)

// negotiateFormat parses the HTTP Accept header (respecting ;q= weights) and
// picks the highest-priority supported image format, also reporting whether
// the client accepts image/webp.
func negotiateFormat(acceptHeader string) (format string, acceptsWebp bool) {
	if acceptHeader == "" {
		return "", false
	}
	bestQ := -1.0
	for _, raw := range strings.Split(acceptHeader, ",") {
		parts := strings.Split(raw, ";")
		mediaType := strings.ToLower(strings.TrimSpace(parts[0]))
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
		var candidate string
		switch mediaType {
		case "image/avif":
			candidate = "avif"
		case "image/webp":
			candidate = "webp"
			acceptsWebp = true
		case "image/jpeg":
			candidate = "jpeg"
		case "image/png":
			candidate = "png"
		case "image/apng":
			candidate = "apng"
		}
		if candidate != "" && q > bestQ {
			bestQ = q
			format = candidate
		}
	}
	return format, acceptsWebp
}

func (s *server) enqueueAvif(mediaPath string, params mediaprocessor.TransformOptions, resultKeyHashed string) {
	if s.avifQueue == nil {
		return
	}
	s.avifMu.Lock()
	if _, exists := s.avifPending[resultKeyHashed]; exists {
		s.avifMu.Unlock()
		return
	}
	s.avifPending[resultKeyHashed] = struct{}{}
	s.avifMu.Unlock()

	params.OutputFormat = "avif"
	job := avifJob{
		mediaPath:       mediaPath,
		params:          params,
		resultKeyHashed: resultKeyHashed,
	}
	select {
	case s.avifQueue <- job:
	default:
		s.avifMu.Lock()
		delete(s.avifPending, resultKeyHashed)
		s.avifMu.Unlock()
	}
}

func (s *server) avifWorker() {
	defer s.bgWg.Done()
	for {
		select {
		case <-s.bgCtx.Done():
			return
		case job := <-s.avifQueue:
			func() {
				defer func() {
					s.avifMu.Lock()
					delete(s.avifPending, job.resultKeyHashed)
					s.avifMu.Unlock()
				}()
				if exists, err := s.resultCache.Exists(job.resultKeyHashed); err == nil && exists {
					return
				}
				ctx, cancel := context.WithTimeout(s.bgCtx, 30*time.Second)
				defer cancel()
				p := job.params
				if _, err := s.transformAndCache(ctx, job.mediaPath, &p, job.resultKeyHashed); err != nil {
					log.Debug().Err(err).Str("mediaPath", job.mediaPath).Msg("Background AVIF encode failed")
				}
			}()
		}
	}
}

func (s *server) transformAndCache(ctx context.Context, mediaPath string, params *mediaprocessor.TransformOptions, resultKeyHashed string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wctx, cancel := s.workContext(ctx, 30*time.Second)
	defer cancel()

	// Copy params so singleflight never mutates caller's struct concurrently.
	paramsCopy := *params
	v, err, _ := s.resultSF.Do(resultKeyHashed, func() (any, error) {
		if existing, err := s.resultCache.Get(resultKeyHashed); err == nil && existing != nil {
			// Copy out of pooled buffer so callers don't share a pooled slice.
			cp := append([]byte(nil), existing...)
			cache.PutBuf(existing)
			return cp, nil
		}

		src, err := s.getOriginalSource(wctx, mediaPath)
		if err != nil {
			return nil, err
		}
		defer src.Release()

		release, err := s.acquireProcessSlot(wctx, s.transformWeight(mediaPath, &paramsCopy))
		if err != nil {
			return nil, err
		}
		defer release()

		var out []byte
		if src.FilePath != "" {
			out, _, err = s.mediaProcessor.ProcessTransformFromFile(src.FilePath, &paramsCopy)
		} else {
			out, _, err = s.mediaProcessor.ProcessTransformRequest(src.Data, &paramsCopy)
		}
		if err != nil {
			return nil, err
		}

		if err := s.resultCache.Put(resultKeyHashed, out); err != nil {
			return nil, err
		}
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

func (s *server) handleTransformRequest(w http.ResponseWriter, r *http.Request) {
	info, err := getRequestInfo(s, r, "media", parseTransformQuery)
	if err != nil {
		log.Error().Err(err).Msg("Failed to get request info")
		writeRequestError(w, err)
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

	negotiated := params.OutputFormat == ""
	acceptsWebp := false
	if negotiated {
		params.OutputFormat, acceptsWebp = negotiateFormat(r.Header.Get("Accept"))
		if params.OutputFormat == "" {
			params.OutputFormat = "png"
		}
	}

	cacheControl := immutableCacheControl
	resultKeyHashed := cache.Sha256Hash("v2:" + info.MediaPath + "?" + params.String())

	// Fast path: stream a cached result straight from disk without buffering or
	// acquiring the libvips processing semaphore.
	if reader, err := s.resultCache.GetStream(resultKeyHashed); err != nil {
		log.Warn().Err(err).Msg("Failed to open cached result")
	} else if reader != nil {
		cacheHitsTotal.WithLabelValues("result").Inc()
		if serveCachedFile(w, r, reader, contentTypeForFormat(params.OutputFormat), resultKeyHashed, cacheControl, negotiated) {
			return
		}
	}

	// Fast-first WebP with async AVIF upgrade: when the client negotiated AVIF
	// and accepts WebP, serve WebP quickly on the cold miss while warming the
	// AVIF variant in the background.
	if negotiated && params.OutputFormat == "avif" && acceptsWebp && s.avifQueue != nil {
		s.enqueueAvif(info.MediaPath, *params, resultKeyHashed)
		params.OutputFormat = "webp"
		resultKeyHashed = cache.Sha256Hash("v2:" + info.MediaPath + "?" + params.String())
		cacheControl = "public, max-age=60"

		if reader, err := s.resultCache.GetStream(resultKeyHashed); err == nil && reader != nil {
			cacheHitsTotal.WithLabelValues("result").Inc()
			if serveCachedFile(w, r, reader, contentTypeForFormat(params.OutputFormat), resultKeyHashed, cacheControl, negotiated) {
				return
			}
		}
	}

	cacheMissesTotal.WithLabelValues("result").Inc()
	out, err := s.transformAndCache(ctx, info.MediaPath, params, resultKeyHashed)
	if err != nil {
		log.Error().Err(err).Msg("Failed to process transform request")
		writeRequestError(w, err)
		return
	}

	w.Header().Set("Content-Type", contentTypeForFormat(params.OutputFormat))
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("ETag", `"`+resultKeyHashed+`"`)
	if negotiated {
		w.Header().Add("Vary", "Accept")
	}
	// ServeContent provides Range request and ETag/304 support
	http.ServeContent(w, r, "", time.Now(), bytes.NewReader(out))
}

// serveRaw serves the original media bytes without transformation, with
// Range request and zero-copy sendfile support. On loader-cache misses it
// streams the upstream response straight through to the client while teeing
// it into the cache.
func (s *server) serveRaw(w http.ResponseWriter, r *http.Request, ctx context.Context, mediaPath string) {
	key := cache.Sha256Hash(mediaPath)
	if reader, err := s.loaderCache.GetStream(key); err == nil && reader != nil {
		defer reader.Close()
		cacheHitsTotal.WithLabelValues("original").Inc()
		// sniff the content type from the first bytes
		head := make([]byte, 512)
		n, _ := io.ReadFull(reader, head)
		contentType := http.DetectContentType(head[:n])
		if _, err := reader.Seek(0, io.SeekStart); err != nil {
			http.Error(w, "Failed to read cached original", http.StatusInternalServerError)
			return
		}
		var modTime time.Time
		if st, ok := reader.(interface{ Stat() (os.FileInfo, error) }); ok {
			if info, err := st.Stat(); err == nil {
				modTime = info.ModTime()
			}
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", immutableCacheControl)
		w.Header().Set("ETag", `"`+key+`"`)
		http.ServeContent(w, r, "", modTime, reader)
		return
	}

	cacheMissesTotal.WithLabelValues("original").Inc()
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
