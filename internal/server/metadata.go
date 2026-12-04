package server

import (
	"bytes"
	"net/http"
	"net/url"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/mediaprocessor"
	"github.com/rs/zerolog/log"
)

func parseMetadataQuery(query url.Values) (*mediaprocessor.MetadataOptions, error) {
	metadataOpts := &mediaprocessor.MetadataOptions{}
	if err := queryDecoder.Decode(metadataOpts, query); err != nil {
		return nil, err
	}
	return metadataOpts, nil
}

func writeMetadataResponse(w http.ResponseWriter, r *http.Request, data []byte, etag string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", immutableCacheControl)
	w.Header().Set("ETag", `"`+etag+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

func (s *server) handleMetadataRequest(w http.ResponseWriter, r *http.Request) {
	info, err := getRequestInfo(s, r, "metadata", parseMetadataQuery)
	if err != nil {
		log.Error().Err(err).Msg("Failed to get request info")
		writeRequestError(w, err)
		return
	}
	logger := log.With().Str("method", r.Method).Stringer("url", r.URL).Logger()
	ctx := logger.WithContext(r.Context())
	logger.Debug().Interface("opts", info.RequestParams).Msg("Incoming Request")

	params := info.RequestParams
	metaKeyHashed := cache.Sha256Hash(info.MediaPath + "?" + params.String())

	// L1 in-memory LRU fast path (zero syscalls, zero semaphore)
	if cached, ok := s.metadataLRU.Get(metaKeyHashed); ok {
		cacheHitsTotal.WithLabelValues("metadata_mem").Inc()
		writeMetadataResponse(w, r, cached, metaKeyHashed)
		return
	}

	// L2 disk cache check
	if cached, err := s.metadataCache.Get(metaKeyHashed); err != nil {
		log.Warn().Err(err).Msg("Failed to read metadata cache")
	} else if cached != nil {
		cacheHitsTotal.WithLabelValues("metadata_disk").Inc()
		s.metadataLRU.Put(metaKeyHashed, cached)
		writeMetadataResponse(w, r, cached, metaKeyHashed)
		cache.PutBuf(cached)
		return
	}

	cacheMissesTotal.WithLabelValues("metadata").Inc()
	if err := ctx.Err(); err != nil {
		return
	}
	wctx, cancel := s.workContext(ctx, 25*time.Second)
	defer cancel()

	paramsCopy := *params
	v, err, _ := s.metadataSF.Do(metaKeyHashed, func() (any, error) {
		if existing, err := s.metadataCache.Get(metaKeyHashed); err == nil && existing != nil {
			cp := append([]byte(nil), existing...)
			cache.PutBuf(existing)
			s.metadataLRU.Put(metaKeyHashed, cp)
			return cp, nil
		}

		src, err := s.getOriginalSource(wctx, info.MediaPath)
		if err != nil {
			return nil, err
		}
		defer src.Release()

		release, err := s.acquireProcessSlot(wctx, s.metadataWeight(&paramsCopy))
		if err != nil {
			return nil, err
		}
		defer release()

		var out []byte
		if src.FilePath != "" {
			out, err = s.mediaProcessor.ProcessMetadataFromFile(src.FilePath, &paramsCopy)
		} else {
			out, err = s.mediaProcessor.ProcessMetadataRequest(src.Data, &paramsCopy)
		}
		if err != nil {
			return nil, err
		}

		if err := s.metadataCache.Put(metaKeyHashed, out); err != nil {
			return nil, err
		}
		s.metadataLRU.Put(metaKeyHashed, out)
		return out, nil
	})
	if err != nil {
		log.Error().Err(err).Msg("Failed to process metadata request")
		writeRequestError(w, err)
		return
	}

	writeMetadataResponse(w, r, v.([]byte), metaKeyHashed)
}
