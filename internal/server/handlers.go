package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/auth"
	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/origin"
	"github.com/blesswinsamuel/media-proxy/internal/processor"
	"github.com/blesswinsamuel/media-proxy/internal/request"
	"github.com/blesswinsamuel/media-proxy/internal/telemetry"
)

const immutableCacheControl = "public, max-age=31536000, immutable"

type statusCapture struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusCapture) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCapture) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *statusCapture) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *statusCapture) ReadFrom(r io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := io.Copy(w.ResponseWriter, r)
	w.bytes += n
	return n, err
}

func newRequestID(r *http.Request) string {
	if id := r.Header.Get("X-Request-Id"); id != "" {
		return id
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Server) serveProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	start := time.Now()
	reqID := newRequestID(r)
	w.Header().Set("X-Request-Id", reqID)

	s.metrics.ActiveRequests.Inc()
	defer s.metrics.ActiveRequests.Dec()

	rt := s.acquireRuntime()
	defer rt.release()

	ev := &telemetry.AccessEvent{
		RequestID:   reqID,
		Tenant:      "unknown",
		Route:       "unknown",
		CacheStatus: "MISS",
	}
	var timing telemetry.ServerTiming

	sw := &statusCapture{ResponseWriter: w, status: http.StatusOK}
	defer func() {
		total := time.Since(start)
		ev.TotalMS = float64(total.Microseconds()) / 1000.0
		ev.Status = sw.status
		ev.OutputBytes = sw.bytes
		ev.Emit(s.logger)

		sc := telemetry.StatusClass(sw.status)
		s.metrics.RequestsTotal.WithLabelValues(ev.Tenant, ev.Route, sc, ev.CacheStatus).Inc()
		s.metrics.RequestDuration.WithLabelValues(ev.Route, sc, ev.CacheStatus).Observe(total.Seconds())
		if sw.bytes > 0 {
			s.metrics.EgressBytesTotal.WithLabelValues(ev.Tenant, ev.Route).Add(float64(sw.bytes))
		}
	}()

	pr, err := request.Parse(r)
	if err != nil {
		s.writeMappedError(sw, ev, err)
		return
	}
	ev.Route = string(pr.Kind)
	ev.Ops = pr.OpsRaw

	tenant, err := rt.auth.Verify(pr.TenantKey, pr.Signature, pr.SigningRest, pr.Exp, time.Now())
	if err != nil {
		if t, _, perr := auth.ParseTenantKey(pr.TenantKey); perr == nil {
			ev.Tenant = t
		}
		s.writeMappedError(sw, ev, err)
		return
	}
	ev.Tenant = tenant

	if pr.Source.Kind == request.SourceEncryptedURL {
		plainURL, decErr := rt.auth.DecryptSourceURL(pr.TenantKey, pr.Source.Encrypted)
		if decErr != nil {
			s.writeMappedError(sw, ev, decErr)
			return
		}
		u, uErr := request.ValidateHTTPURL(plainURL)
		if uErr != nil {
			s.writeMappedError(sw, ev, uErr)
			return
		}
		pr.Source = request.SourceRef{
			Kind: request.SourceDynamicURL,
			URL:  u.String(),
			Host: strings.ToLower(u.Hostname()),
		}
	}

	if pr.Source.Kind == request.SourceDynamicURL {
		ev.SourceURL = telemetry.RedactURL(pr.Source.URL)
		ev.OriginHost = pr.Source.Host
	} else {
		ev.SourceURL = pr.Source.SourceName + "/" + pr.Source.Path
	}

	ldr, originTarget, err := rt.registry.Resolve(tenant, pr.Source)
	if err != nil {
		s.writeMappedError(sw, ev, err)
		return
	}
	ev.SourceType = ldr.Type()

	sourceCacheID := pr.SourceCacheIdentity(rt.cfg.DynamicURLs.StripPresignParams)
	origKey := tenant + "/orig/" + cache.Sha256Hash(sourceCacheID)

	switch pr.Kind {
	case request.KindRaw:
		s.handleRaw(sw, r, rt, pr, ldr, originTarget, origKey, ev, &timing)
	case request.KindMeta:
		s.handleMeta(sw, r, rt, pr, ldr, originTarget, sourceCacheID, origKey, ev, &timing)
	case request.KindTransform:
		s.handleTransform(sw, r, rt, pr, ldr, originTarget, sourceCacheID, origKey, ev, &timing)
	}
}

func (s *Server) cacheControlFor(pr *request.ParsedRequest, override string) string {
	if pr.Exp > 0 {
		rem := max(int64(0), pr.Exp-time.Now().Unix())
		return fmt.Sprintf("private, max-age=%d", rem)
	}
	if override != "" {
		return override
	}
	return immutableCacheControl
}

func (s *Server) applyTimingHeader(w http.ResponseWriter, rt *runtimeState, ev *telemetry.AccessEvent, st *telemetry.ServerTiming) {
	w.Header().Set("X-Cache", ev.CacheStatus)
	if rt.cfg.Server.ServerTiming {
		if h := st.Header(); h != "" {
			w.Header().Set("Server-Timing", h)
		}
	}
}

func (s *Server) handleRaw(
	w http.ResponseWriter, r *http.Request, rt *runtimeState, pr *request.ParsedRequest,
	ldr origin.Loader, originTarget, origKey string,
	ev *telemetry.AccessEvent, st *telemetry.ServerTiming,
) {
	ctx := r.Context()
	if entry, err := s.origCache.Open(ctx, origKey); err == nil && entry != nil {
		defer entry.Body.Close()
		ev.CacheStatus = "L1_HIT"
		s.metrics.CacheOpsTotal.WithLabelValues("l1_disk", "hit").Inc()
		st.AddDesc("cache", "l1_hit")

		ct := entry.Meta.ContentType
		if ct == "" {
			ct = sniffContentType(entry.Body)
		}
		ev.OutputFormat = ct
		s.applyTimingHeader(w, rt, ev, st)
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", s.cacheControlFor(pr, ""))
		w.Header().Set("ETag", `"`+cache.Sha256Hash(origKey)+`"`)
		http.ServeContent(w, r, "", entry.Meta.ModTime, entry.Body)
		return
	}
	s.metrics.CacheOpsTotal.WithLabelValues("l1_disk", "miss").Inc()

	origStart := time.Now()
	rc, meta, err := ldr.OpenStream(ctx, originTarget)
	if err != nil {
		s.metrics.OriginDuration.WithLabelValues(ldr.Type(), "5xx").Observe(time.Since(origStart).Seconds())
		s.writeMappedError(w, ev, err)
		return
	}
	defer rc.Close()

	ct := meta.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	ev.OutputFormat = ct
	st.Add("origin", ldr.Type(), time.Since(origStart))
	s.applyTimingHeader(w, rt, ev, st)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", s.cacheControlFor(pr, ""))
	if meta.ContentLength >= 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", meta.ContentLength))
	}

	entryMeta := cache.EntryMeta{
		ContentType:  ct,
		ETag:         meta.ETag,
		LastModified: meta.LastModified,
		Version:      firstNonEmpty(meta.ETag, meta.LastModified, "v0"),
		FreshUntil:   time.Now().Add(rt.cfg.Cache.Revalidation.TTL.Duration).Unix(),
	}
	cw, _ := s.origCache.NewWriter(ctx, origKey, entryMeta)
	var written int64
	if cw != nil {
		written, err = io.Copy(io.MultiWriter(w, cw), rc)
		if err != nil {
			cw.Discard()
		} else {
			_ = cw.Close()
		}
	} else {
		written, err = io.Copy(w, rc)
	}
	dur := time.Since(origStart)
	ev.OriginMS = float64(dur.Microseconds()) / 1000.0
	s.metrics.OriginDuration.WithLabelValues(ldr.Type(), "2xx").Observe(dur.Seconds())
	if written > 0 {
		s.metrics.OriginBytesTotal.WithLabelValues(ldr.Type()).Add(float64(written))
	}
}

func (s *Server) handleMeta(
	w http.ResponseWriter, r *http.Request, rt *runtimeState, pr *request.ParsedRequest,
	ldr origin.Loader, originTarget, sourceCacheID, origKey string,
	ev *telemetry.AccessEvent, st *telemetry.ServerTiming,
) {
	ctx := r.Context()
	verKey := ev.Tenant + "|" + sourceCacheID
	originVersion, err := s.resolveVersionFast(ctx, rt, verKey, origKey, ldr, originTarget)
	if err != nil {
		s.writeMappedError(w, ev, err)
		return
	}

	makeMetaKey := func(ver string) string {
		return ev.Tenant + "/meta/" + cache.Sha256Hash(sourceCacheID+"|"+ver+"|"+pr.Meta.CanonicalKey())
	}

	if originVersion != "" {
		mk := makeMetaKey(originVersion)
		if cached, ok := s.metaLRU.Get(mk); ok {
			ev.CacheStatus = "L1_MEM"
			s.metrics.CacheOpsTotal.WithLabelValues("l1_mem", "hit").Inc()
			st.AddDesc("cache", "l1_mem")
			s.applyTimingHeader(w, rt, ev, st)
			writeJSONBytes(w, r, cached, mk, s.cacheControlFor(pr, ""))
			return
		}
		s.metrics.CacheOpsTotal.WithLabelValues("l1_mem", "miss").Inc()

		if entry, tier, l2Dur, err := s.derivedCache.Open(ctx, mk); err == nil && entry != nil {
			defer entry.Body.Close()
			ev.CacheStatus = string(tier)
			s.recordTierHit(tier, l2Dur, ev, st)
			data, _ := io.ReadAll(entry.Body)
			s.metaLRU.Put(mk, data)
			s.applyTimingHeader(w, rt, ev, st)
			writeJSONBytes(w, r, data, mk, s.cacheControlFor(pr, ""))
			return
		}
	}

	// Ensure original is available (and know its ETag/version).
	origStart := time.Now()
	origRes, fetched, err := s.ensureOriginal(ctx, rt, verKey, origKey, ldr, originTarget)
	if err != nil {
		s.writeMappedError(w, ev, err)
		return
	}
	defer origRes.Release()
	if fetched {
		origDur := time.Since(origStart)
		ev.OriginMS = float64(origDur.Microseconds()) / 1000.0
		st.Add("origin", ldr.Type(), origDur)
	}

	mk := makeMetaKey(origRes.Version)
	type metaVal struct {
		bytes []byte
		meta  *processor.MetadataResult
	}
	v, err, shared := s.metaSF.Do(mk, func() (any, error) {
		if cached, ok := s.metaLRU.Get(mk); ok {
			return &metaVal{bytes: cached}, nil
		}
		if entry, tier, l2Dur, err := s.derivedCache.Open(ctx, mk); err == nil && entry != nil {
			defer entry.Body.Close()
			data, _ := io.ReadAll(entry.Body)
			s.metaLRU.Put(mk, data)
			ev.CacheStatus = string(tier)
			s.recordTierHit(tier, l2Dur, ev, st)
			return &metaVal{bytes: data}, nil
		}

		release, tw, gw, weight, err := s.fairSem.Acquire(ctx, ev.Tenant, 1)
		if err != nil {
			return nil, err
		}
		s.metrics.QueueWaitDuration.WithLabelValues("tenant").Observe(tw.Seconds())
		s.metrics.QueueWaitDuration.WithLabelValues("global").Observe(gw.Seconds())
		s.metrics.ProcessingWeightInUse.Add(float64(weight))
		ev.QueueWaitMS += float64((tw + gw).Microseconds()) / 1000.0

		vipsStart := time.Now()
		res, mErr := rt.proc.Metadata(ctx, origRes.Input, pr.Meta)
		vipsDur := time.Since(vipsStart)
		s.metrics.ProcessingWeightInUse.Sub(float64(weight))
		release()
		if mErr != nil {
			return nil, mErr
		}
		ev.VipsMS = float64(vipsDur.Microseconds()) / 1000.0
		st.Add("vips", "meta", vipsDur)

		raw, err := json.Marshal(res)
		if err != nil {
			return nil, err
		}
		_ = s.derivedCache.Put(ctx, mk, raw, cache.EntryMeta{
			ContentType: "application/json",
			Version:     origRes.Version,
		})
		s.metaLRU.Put(mk, raw)
		return &metaVal{bytes: raw, meta: res}, nil
	})
	if err != nil {
		s.writeMappedError(w, ev, err)
		return
	}
	mv := v.(*metaVal)
	if shared && ev.CacheStatus == "MISS" {
		ev.CacheStatus = "COALESCED"
	}
	if mv.meta != nil {
		ev.InputFormat = mv.meta.Format
		ev.InputWidth = mv.meta.Width
		ev.InputHeight = mv.meta.Height
	}
	ev.OutputFormat = "json"
	s.applyTimingHeader(w, rt, ev, st)
	writeJSONBytes(w, r, mv.bytes, mk, s.cacheControlFor(pr, ""))
}

func (s *Server) handleTransform(
	w http.ResponseWriter, r *http.Request, rt *runtimeState, pr *request.ParsedRequest,
	ldr origin.Loader, originTarget, sourceCacheID, origKey string,
	ev *telemetry.AccessEvent, st *telemetry.ServerTiming,
) {
	ctx := r.Context()
	// Enforce watermark ACL / SSRF policy BEFORE serving any L1 or L2 cached entry.
	wmSpec, err := s.authorizeWatermark(rt, ev.Tenant, pr.Transform)
	if err != nil {
		s.writeMappedError(w, ev, err)
		return
	}

	chApplied := false
	if rt.cfg.Processing.ClientHints {
		w.Header().Set("Accept-CH", "DPR, Width, Viewport-Width")
		chApplied = applyClientHints(&pr.Transform, r, rt.cfg.Processing.ClientHintsWidthStep)
	}

	acceptHeader := r.Header.Get("Accept")
	acceptCaps := processor.InspectAccept(acceptHeader)

	formatKey := pr.Transform.Format
	negotiated := !pr.Transform.FormatExplicit
	if negotiated {
		formatKey = acceptCaps.Class
	}

	makeDerivedKey := func(fk, ver string) string {
		return ev.Tenant + "/derived/" + cache.Sha256Hash(sourceCacheID+"|"+ver+"|"+pr.Transform.CanonicalKey(fk))
	}

	verKey := ev.Tenant + "|" + sourceCacheID
	originVersion, err := s.resolveVersionFast(ctx, rt, verKey, origKey, ldr, originTarget)
	if err != nil {
		s.writeMappedError(w, ev, err)
		return
	}

	ccOverride := ""
	if originVersion != "" {
		dk := makeDerivedKey(formatKey, originVersion)
		if entry, tier, l2Dur, err := s.derivedCache.Open(ctx, dk); err == nil && entry != nil {
			defer entry.Body.Close()
			ev.CacheStatus = string(tier)
			s.recordTierHit(tier, l2Dur, ev, st)
			ct := entry.Meta.ContentType
			if ct == "" {
				ct = sniffContentType(entry.Body)
			}
			ev.OutputFormat = ct
			s.serveDerivedEntry(w, r, rt, pr, entry, ct, dk, ccOverride, negotiated, chApplied, ev, st)
			return
		}

		// Fast-WebP with async AVIF upgrade on cold negotiated AVIF miss.
		if negotiated && acceptCaps.PrefersAvif && acceptCaps.AcceptsWebp && rt.cfg.Processing.AsyncAvif && s.avifQueue != nil {
			s.enqueueAvif(avifJob{
				tenant:        ev.Tenant,
				sourceCacheID: sourceCacheID,
				origKey:       origKey,
				originTarget:  originTarget,
				loader:        ldr,
				ops:           pr.Transform,
				derivedKey:    dk,
				originVersion: originVersion,
				rt:            rt,
			})
			formatKey = "auto:webp"
			acceptHeader = "image/webp"
			ccOverride = "public, max-age=60"
			webpKey := makeDerivedKey(formatKey, originVersion)
			if entry, tier, l2Dur, err := s.derivedCache.Open(ctx, webpKey); err == nil && entry != nil {
				defer entry.Body.Close()
				ev.CacheStatus = string(tier)
				s.recordTierHit(tier, l2Dur, ev, st)
				ct := entry.Meta.ContentType
				if ct == "" {
					ct = "image/webp"
				}
				ev.OutputFormat = ct
				s.serveDerivedEntry(w, r, rt, pr, entry, ct, webpKey, ccOverride, negotiated, chApplied, ev, st)
				return
			}
		}
	}

	// Ensure original is fetched/available on disk (or buffer).
	origStart := time.Now()
	origRes, fetched, err := s.ensureOriginal(ctx, rt, verKey, origKey, ldr, originTarget)
	if err != nil {
		if s.tryServeFallback(w, r, rt, pr, wmSpec, acceptHeader, negotiated, chApplied, err, ev, st) {
			return
		}
		s.writeMappedError(w, ev, err)
		return
	}
	defer origRes.Release()
	if fetched {
		origDur := time.Since(origStart)
		ev.OriginMS = float64(origDur.Microseconds()) / 1000.0
		st.Add("origin", ldr.Type(), origDur)
	}

	dk := makeDerivedKey(formatKey, origRes.Version)
	if originVersion == "" {
		// Re-check derived cache now that we know origRes.Version (e.g. L1 original was cold but L2 has derived).
		if entry, tier, l2Dur, err := s.derivedCache.Open(ctx, dk); err == nil && entry != nil {
			defer entry.Body.Close()
			ev.CacheStatus = string(tier)
			s.recordTierHit(tier, l2Dur, ev, st)
			ct := entry.Meta.ContentType
			if ct == "" {
				ct = sniffContentType(entry.Body)
			}
			ev.OutputFormat = ct
			s.serveDerivedEntry(w, r, rt, pr, entry, ct, dk, ccOverride, negotiated, chApplied, ev, st)
			return
		}
		if negotiated && acceptCaps.PrefersAvif && acceptCaps.AcceptsWebp && rt.cfg.Processing.AsyncAvif && s.avifQueue != nil {
			s.enqueueAvif(avifJob{
				tenant:        ev.Tenant,
				sourceCacheID: sourceCacheID,
				origKey:       origKey,
				originTarget:  originTarget,
				loader:        ldr,
				ops:           pr.Transform,
				derivedKey:    dk,
				originVersion: origRes.Version,
				rt:            rt,
			})
			formatKey = "auto:webp"
			acceptHeader = "image/webp"
			ccOverride = "public, max-age=60"
			dk = makeDerivedKey(formatKey, origRes.Version)
			if entry, tier, l2Dur, err := s.derivedCache.Open(ctx, dk); err == nil && entry != nil {
				defer entry.Body.Close()
				ev.CacheStatus = string(tier)
				s.recordTierHit(tier, l2Dur, ev, st)
				ct := entry.Meta.ContentType
				if ct == "" {
					ct = "image/webp"
				}
				ev.OutputFormat = ct
				s.serveDerivedEntry(w, r, rt, pr, entry, ct, dk, ccOverride, negotiated, chApplied, ev, st)
				return
			}
		}
	}

	type transformVal struct {
		res *processor.TransformResult
	}
	v, err, shared := s.derivedSF.Do(dk, func() (any, error) {
		if entry, tier, l2Dur, err := s.derivedCache.Open(ctx, dk); err == nil && entry != nil {
			defer entry.Body.Close()
			data, _ := io.ReadAll(entry.Body)
			ev.CacheStatus = string(tier)
			s.recordTierHit(tier, l2Dur, ev, st)
			ct := entry.Meta.ContentType
			if ct == "" {
				ct = http.DetectContentType(data[:min(512, len(data))])
			}
			return &transformVal{res: &processor.TransformResult{Data: data, ContentType: ct}}, nil
		}

		wmBytes, wmErr := s.loadWatermarkBytes(ctx, wmSpec)
		if wmErr != nil {
			return nil, wmErr
		}
		srcInput := origRes.Input
		srcInput.WatermarkData = wmBytes

		weight := transformWeight(pr.Transform)
		release, tw, gw, usedW, err := s.fairSem.Acquire(ctx, ev.Tenant, weight)
		if err != nil {
			return nil, err
		}
		s.metrics.QueueWaitDuration.WithLabelValues("tenant").Observe(tw.Seconds())
		s.metrics.QueueWaitDuration.WithLabelValues("global").Observe(gw.Seconds())
		s.metrics.ProcessingWeightInUse.Add(float64(usedW))
		ev.QueueWaitMS += float64((tw + gw).Microseconds()) / 1000.0

		vipsStart := time.Now()
		res, pErr := rt.proc.Transform(ctx, srcInput, pr.Transform, acceptHeader)
		vipsDur := time.Since(vipsStart)
		s.metrics.ProcessingWeightInUse.Sub(float64(usedW))
		release()
		if pErr != nil {
			return nil, pErr
		}
		ev.VipsMS = float64(vipsDur.Microseconds()) / 1000.0
		st.Add("vips", res.Format, vipsDur)
		s.metrics.ProcessingDuration.WithLabelValues(res.Format).Observe(vipsDur.Seconds())

		_ = s.derivedCache.Put(ctx, dk, res.Data, cache.EntryMeta{
			ContentType: res.ContentType,
			Version:     origRes.Version,
		})
		return &transformVal{res: res}, nil
	})
	if err != nil {
		s.writeMappedError(w, ev, err)
		return
	}
	tv := v.(*transformVal)
	if shared && ev.CacheStatus == "MISS" {
		ev.CacheStatus = "COALESCED"
	}
	res := tv.res
	ev.InputFormat = res.InputFormat
	ev.InputWidth = res.InputWidth
	ev.InputHeight = res.InputHeight
	ev.OutputFormat = res.Format
	ev.OutputWidth = res.OutputWidth
	ev.OutputHeight = res.OutputHeight

	s.applyTimingHeader(w, rt, ev, st)
	w.Header().Set("Content-Type", res.ContentType)
	w.Header().Set("Cache-Control", s.cacheControlFor(pr, ccOverride))
	w.Header().Set("ETag", `"`+cache.Sha256Hash(dk)+`"`)
	applyVaryHeaders(w, negotiated, chApplied)
	applyContentDisposition(w, pr.Transform.Download, pr.Transform.Filename)
	http.ServeContent(w, r, "", time.Now(), bytes.NewReader(res.Data))
}

func (s *Server) serveDerivedEntry(
	w http.ResponseWriter, r *http.Request, rt *runtimeState, pr *request.ParsedRequest,
	entry *cache.Entry, contentType, dk, ccOverride string, negotiated, chApplied bool,
	ev *telemetry.AccessEvent, st *telemetry.ServerTiming,
) {
	s.applyTimingHeader(w, rt, ev, st)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", s.cacheControlFor(pr, ccOverride))
	w.Header().Set("ETag", `"`+cache.Sha256Hash(dk)+`"`)
	applyVaryHeaders(w, negotiated, chApplied)
	applyContentDisposition(w, pr.Transform.Download, pr.Transform.Filename)
	http.ServeContent(w, r, "", entry.Meta.ModTime, entry.Body)
}

func (s *Server) recordTierHit(tier cache.TierStatus, l2Dur time.Duration, ev *telemetry.AccessEvent, st *telemetry.ServerTiming) {
	switch tier {
	case cache.TierL1Hit:
		s.metrics.CacheOpsTotal.WithLabelValues("l1_disk", "hit").Inc()
		st.AddDesc("cache", "l1_hit")
	case cache.TierL2Hit:
		s.metrics.CacheOpsTotal.WithLabelValues("l2_s3", "hit").Inc()
		ev.L2MS = float64(l2Dur.Microseconds()) / 1000.0
		st.Add("l2", "hit", l2Dur)
	}
}

func (s *Server) resolveVersionFast(ctx context.Context, rt *runtimeState, verKey, origKey string, ldr origin.Loader, originTarget string) (string, error) {
	now := time.Now().Unix()
	revalTTL := rt.cfg.Cache.Revalidation.TTL.Duration

	if ve, ok := s.versions.get(verKey); ok {
		if revalTTL <= 0 || ve.freshUntil > now {
			return ve.version, nil
		}
		if rt.cfg.Cache.Revalidation.StaleWhileRevalidate {
			if meta, err := s.origCache.GetMeta(ctx, origKey); err == nil {
				s.revalidateAsync(verKey, origKey, ldr, originTarget, meta, rt)
			}
			return ve.version, nil
		}
	}

	meta, err := s.origCache.GetMeta(ctx, origKey)
	if err != nil {
		return "", nil
	}
	ver := firstNonEmpty(meta.Version, meta.ETag, meta.LastModified, "v0")
	hasValidators := meta.ETag != "" || meta.LastModified != ""
	if revalTTL <= 0 || !hasValidators || meta.FreshUntil > now {
		s.versions.set(verKey, versionEntry{version: ver, freshUntil: meta.FreshUntil})
		return ver, nil
	}
	if rt.cfg.Cache.Revalidation.StaleWhileRevalidate {
		s.revalidateAsync(verKey, origKey, ldr, originTarget, meta, rt)
		s.versions.set(verKey, versionEntry{version: ver, freshUntil: now + int64(revalTTL.Seconds())})
		return ver, nil
	}
	// Synchronous revalidation when SWR is disabled
	newMeta, err := s.revalidateSync(ctx, rt, verKey, origKey, ldr, originTarget, meta)
	if err != nil {
		return ver, nil
	}
	return newMeta.Version, nil
}

type originalResult struct {
	Input   processor.SourceInput
	Version string
	entry   *cache.Entry
}

func (o originalResult) Release() {
	if o.entry != nil && o.entry.Body != nil {
		_ = o.entry.Body.Close()
	}
}

func (s *Server) ensureOriginal(ctx context.Context, rt *runtimeState, verKey, origKey string, ldr origin.Loader, originTarget string) (originalResult, bool, error) {
	if entry, err := s.origCache.Open(ctx, origKey); err == nil && entry != nil {
		ver := firstNonEmpty(entry.Meta.Version, entry.Meta.ETag, entry.Meta.LastModified, "v0")
		if entry.FilePath != "" {
			_ = entry.Body.Close()
			return originalResult{Input: processor.SourceInput{FilePath: entry.FilePath}, Version: ver}, false, nil
		}
		data, err := io.ReadAll(entry.Body)
		_ = entry.Body.Close()
		if err == nil {
			return originalResult{Input: processor.SourceInput{Data: data}, Version: ver}, false, nil
		}
	}

	var fetched bool
	v, err, _ := s.origSF.Do(origKey, func() (any, error) {
		if entry, err := s.origCache.Open(ctx, origKey); err == nil && entry != nil {
			ver := firstNonEmpty(entry.Meta.Version, entry.Meta.ETag, entry.Meta.LastModified, "v0")
			if entry.FilePath != "" {
				_ = entry.Body.Close()
				return originalResult{Input: processor.SourceInput{FilePath: entry.FilePath}, Version: ver}, nil
			}
			data, _ := io.ReadAll(entry.Body)
			_ = entry.Body.Close()
			return originalResult{Input: processor.SourceInput{Data: data}, Version: ver}, nil
		}

		fetched = true
		var memBuf bytes.Buffer
		var usedMem bool
		var committedMeta *origin.OriginMeta

		revalTTL := rt.cfg.Cache.Revalidation.TTL.Duration
		start := time.Now()
		meta, err := ldr.FetchToWriter(ctx, originTarget, origin.OriginMeta{}, func() (io.WriteCloser, error) {
			w, werr := s.origCache.NewWriter(ctx, origKey, cache.EntryMeta{})
			if werr == nil {
				if _, isNoop := s.origCache.(*cache.NoopCache); !isNoop {
					return w, nil
				}
				_ = w.Close()
			}
			usedMem = true
			return nopWriteCloser{&memBuf}, nil
		})
		dur := time.Since(start)
		if err != nil {
			s.metrics.OriginDuration.WithLabelValues(ldr.Type(), "error").Observe(dur.Seconds())
			return nil, err
		}
		committedMeta = meta
		s.metrics.OriginDuration.WithLabelValues(ldr.Type(), "2xx").Observe(dur.Seconds())
		if committedMeta != nil && committedMeta.ContentLength > 0 {
			s.metrics.OriginBytesTotal.WithLabelValues(ldr.Type()).Add(float64(committedMeta.ContentLength))
		}

		ver := "v0"
		var em cache.EntryMeta
		if committedMeta != nil {
			ver = firstNonEmpty(committedMeta.ETag, committedMeta.LastModified, "v0")
			em = cache.EntryMeta{
				ContentType:  committedMeta.ContentType,
				ETag:         committedMeta.ETag,
				LastModified: committedMeta.LastModified,
				Version:      ver,
				FreshUntil:   time.Now().Add(revalTTL).Unix(),
			}
		}
		if !usedMem {
			_ = s.origCache.SetMeta(ctx, origKey, em)
		}
		s.versions.set(verKey, versionEntry{version: ver, freshUntil: em.FreshUntil})

		if usedMem {
			return originalResult{Input: processor.SourceInput{Data: memBuf.Bytes()}, Version: ver}, nil
		}
		entry, err := s.origCache.Open(ctx, origKey)
		if err != nil {
			return nil, err
		}
		if entry.FilePath != "" {
			_ = entry.Body.Close()
			return originalResult{Input: processor.SourceInput{FilePath: entry.FilePath}, Version: ver}, nil
		}
		data, err := io.ReadAll(entry.Body)
		_ = entry.Body.Close()
		if err != nil {
			return nil, err
		}
		return originalResult{Input: processor.SourceInput{Data: data}, Version: ver}, nil
	})
	if err != nil {
		return originalResult{}, fetched, err
	}
	return v.(originalResult), fetched, nil
}

func (s *Server) revalidateSync(ctx context.Context, rt *runtimeState, verKey, origKey string, ldr origin.Loader, originTarget string, oldMeta cache.EntryMeta) (cache.EntryMeta, error) {
	revalTTL := rt.cfg.Cache.Revalidation.TTL.Duration
	newMeta, err := ldr.FetchToWriter(ctx, originTarget, origin.OriginMeta{
		ETag:         oldMeta.ETag,
		LastModified: oldMeta.LastModified,
	}, func() (io.WriteCloser, error) {
		return s.origCache.NewWriter(ctx, origKey, cache.EntryMeta{})
	})
	if errors.Is(err, origin.ErrNotModified) {
		oldMeta.FreshUntil = time.Now().Add(revalTTL).Unix()
		oldMeta.Version = firstNonEmpty(oldMeta.Version, oldMeta.ETag, oldMeta.LastModified, "v0")
		_ = s.origCache.SetMeta(ctx, origKey, oldMeta)
		s.versions.set(verKey, versionEntry{version: oldMeta.Version, freshUntil: oldMeta.FreshUntil})
		return oldMeta, nil
	}
	if err != nil {
		return oldMeta, err
	}
	ver := firstNonEmpty(newMeta.ETag, newMeta.LastModified, "v0")
	updated := cache.EntryMeta{
		ContentType:  newMeta.ContentType,
		ETag:         newMeta.ETag,
		LastModified: newMeta.LastModified,
		Version:      ver,
		FreshUntil:   time.Now().Add(revalTTL).Unix(),
	}
	_ = s.origCache.SetMeta(ctx, origKey, updated)
	s.versions.set(verKey, versionEntry{version: ver, freshUntil: updated.FreshUntil})
	return updated, nil
}

func (s *Server) revalidateAsync(verKey, origKey string, ldr origin.Loader, originTarget string, oldMeta cache.EntryMeta, rt *runtimeState) {
	if s.bgCtx.Err() != nil {
		return
	}
	rt.acquire()
	s.bgWg.Add(1)
	go func() {
		defer s.bgWg.Done()
		defer rt.release()
		_, _, _ = s.revalSF.Do(origKey, func() (any, error) {
			ctx, cancel := context.WithTimeout(s.bgCtx, 20*time.Second)
			defer cancel()
			_, err := s.revalidateSync(ctx, rt, verKey, origKey, ldr, originTarget, oldMeta)
			return nil, err
		})
	}()
}

func (s *Server) enqueueAvif(job avifJob) {
	if s.avifQueue == nil || s.bgCtx.Err() != nil {
		return
	}
	s.avifMu.Lock()
	if _, exists := s.avifPending[job.derivedKey]; exists {
		s.avifMu.Unlock()
		return
	}
	s.avifPending[job.derivedKey] = struct{}{}
	s.avifMu.Unlock()

	job.rt.acquire()
	select {
	case s.avifQueue <- job:
	default:
		job.rt.release()
		s.avifMu.Lock()
		delete(s.avifPending, job.derivedKey)
		s.avifMu.Unlock()
	}
}

func (s *Server) avifWorker() {
	defer s.bgWg.Done()
	for {
		select {
		case <-s.bgCtx.Done():
			return
		case job := <-s.avifQueue:
			func() {
				defer job.rt.release()
				defer func() {
					s.avifMu.Lock()
					delete(s.avifPending, job.derivedKey)
					s.avifMu.Unlock()
				}()

				ctx, cancel := context.WithTimeout(s.bgCtx, 30*time.Second)
				defer cancel()

				if entry, _, _, err := s.derivedCache.Open(ctx, job.derivedKey); err == nil && entry != nil {
					_ = entry.Body.Close()
					return
				}

				verKey := job.tenant + "|" + job.sourceCacheID
				origRes, _, err := s.ensureOriginal(ctx, job.rt, verKey, job.origKey, job.loader, job.originTarget)
				if err != nil {
					return
				}
				defer origRes.Release()

				release, _, _, usedW, err := s.fairSem.Acquire(ctx, job.tenant, 4)
				if err != nil {
					return
				}
				s.metrics.ProcessingWeightInUse.Add(float64(usedW))
				res, err := job.rt.proc.Transform(ctx, origRes.Input, job.ops, "image/avif")
				s.metrics.ProcessingWeightInUse.Sub(float64(usedW))
				release()
				if err != nil {
					return
				}
				_ = s.derivedCache.Put(ctx, job.derivedKey, res.Data, cache.EntryMeta{
					ContentType: res.ContentType,
					Version:     origRes.Version,
				})
			}()
		}
	}
}

func transformWeight(ops request.TransformOps) int64 {
	if ops.Format == "avif" || ops.DPI > 0 || ops.Page > 0 {
		return 4
	}
	if ops.Format == "png" || ops.Width == 0 || ops.Width > 1200 || ops.Height > 1200 {
		return 2
	}
	return 1
}

func (s *Server) writeMappedError(w http.ResponseWriter, ev *telemetry.AccessEvent, err error) {
	status := http.StatusInternalServerError
	code := "internal_error"

	switch {
	case errors.Is(err, request.ErrBadRequest):
		status, code = http.StatusBadRequest, "bad_request"
	case errors.Is(err, auth.ErrInvalidTenant), errors.Is(err, auth.ErrInvalidSignature):
		status, code = http.StatusForbidden, "invalid_signature"
	case errors.Is(err, auth.ErrInvalidEncryptedURL):
		status, code = http.StatusForbidden, "invalid_encrypted_url"
	case errors.Is(err, auth.ErrRevoked):
		status, code = http.StatusForbidden, "revoked"
	case errors.Is(err, auth.ErrExpired):
		status, code = http.StatusForbidden, "expired"
	case errors.Is(err, origin.ErrForbidden):
		status, code = http.StatusForbidden, "source_forbidden"
	case errors.Is(err, origin.ErrSSRFBlocked):
		status, code = http.StatusForbidden, "ssrf_blocked"
	case errors.Is(err, origin.ErrNotFound):
		status, code = http.StatusNotFound, "not_found"
	case errors.Is(err, origin.ErrUpstreamForbidden):
		status, code = http.StatusBadGateway, "upstream_forbidden"
	case errors.Is(err, origin.ErrTooLarge):
		status, code = http.StatusRequestEntityTooLarge, "source_too_large"
	case errors.Is(err, processor.ErrImageTooLarge), errors.Is(err, processor.ErrOutputTooLarge), errors.Is(err, processor.ErrTooManyFrames):
		status, code = http.StatusUnprocessableEntity, "image_limit_exceeded"
	case errors.Is(err, processor.ErrInvalidFormat):
		status, code = http.StatusBadRequest, "invalid_format"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		status, code = http.StatusGatewayTimeout, "timeout"
	}

	ev.ErrCode = code
	ev.ErrMsg = err.Error()
	http.Error(w, code+": "+err.Error(), status)
}

func writeJSONBytes(w http.ResponseWriter, r *http.Request, data []byte, key, cacheControl string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("ETag", `"`+cache.Sha256Hash(key)+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

func sniffContentType(rs io.ReadSeeker) string {
	var head [512]byte
	n, _ := io.ReadFull(rs, head[:])
	_, _ = rs.Seek(0, io.SeekStart)
	ct := http.DetectContentType(head[:n])
	if ct == "text/xml; charset=utf-8" || ct == "text/plain; charset=utf-8" {
		if strings.Contains(strings.ToLower(string(head[:n])), "<svg") {
			return "image/svg+xml"
		}
	}
	return ct
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

type watermarkSpec struct {
	filePath string
	loader   origin.Loader
	itemPath string
}

func (s *Server) authorizeWatermark(rt *runtimeState, tenant string, ops request.TransformOps) (*watermarkSpec, error) {
	if ops.Watermark != "" {
		fp, ldr, ip, err := rt.registry.ResolveWatermark(tenant, ops.Watermark, rt.cfg.Watermarks)
		if err != nil {
			return nil, err
		}
		return &watermarkSpec{filePath: fp, loader: ldr, itemPath: ip}, nil
	}
	if ops.WatermarkURL != "" {
		ldr, u, err := rt.registry.ResolveDynamicURL(ops.WatermarkURL)
		if err != nil {
			return nil, err
		}
		return &watermarkSpec{loader: ldr, itemPath: u}, nil
	}
	return nil, nil
}

func (s *Server) loadWatermarkBytes(ctx context.Context, spec *watermarkSpec) ([]byte, error) {
	if spec == nil {
		return nil, nil
	}
	if spec.filePath != "" {
		return os.ReadFile(spec.filePath)
	}
	cacheKey := "wm/" + cache.Sha256Hash(spec.loader.Type()+":"+spec.itemPath)
	if e, err := s.origCache.Open(ctx, cacheKey); err == nil && e != nil {
		defer e.Body.Close()
		return io.ReadAll(e.Body)
	}
	var buf bytes.Buffer
	if _, err := spec.loader.FetchToWriter(ctx, spec.itemPath, origin.OriginMeta{}, func() (io.WriteCloser, error) {
		return nopWriteCloser{&buf}, nil
	}); err != nil {
		return nil, err
	}
	data := buf.Bytes()
	_ = s.origCache.Put(ctx, cacheKey, data, cache.EntryMeta{})
	return data, nil
}

func applyClientHints(ops *request.TransformOps, r *http.Request, step int) bool {
	if step <= 0 {
		step = 100
	}
	applied := false
	if ops.Width == 0 {
		rawW := firstNonEmpty(r.Header.Get("Sec-CH-Width"), r.Header.Get("Width"))
		if rawW != "" {
			if w, err := strconv.Atoi(strings.TrimSpace(rawW)); err == nil && w > 0 {
				bucketed := ((w + step - 1) / step) * step
				if bucketed > 4096 {
					bucketed = 4096
				}
				ops.Width = bucketed
				applied = true
			}
		}
	}
	if !ops.DPRExplicit {
		rawDPR := firstNonEmpty(r.Header.Get("Sec-CH-DPR"), r.Header.Get("DPR"))
		if rawDPR != "" {
			if d, err := strconv.ParseFloat(strings.TrimSpace(rawDPR), 64); err == nil && d >= 1 && d <= 3 {
				ops.DPR = math.Round(d*2) / 2
				applied = true
			}
		}
	}
	return applied
}

func applyVaryHeaders(w http.ResponseWriter, negotiated, chApplied bool) {
	if negotiated {
		w.Header().Add("Vary", "Accept")
	}
	if chApplied {
		w.Header().Add("Vary", "DPR")
		w.Header().Add("Vary", "Width")
	}
}

func applyContentDisposition(w http.ResponseWriter, download bool, filename string) {
	if !download && filename == "" {
		return
	}
	disp := "inline"
	if download {
		disp = "attachment"
	}
	if filename == "" {
		w.Header().Set("Content-Disposition", disp)
		return
	}
	clean := strings.Map(func(r rune) rune {
		if r < 32 || r == '/' || r == '\\' || r == '"' || r == ';' {
			return -1
		}
		return r
	}, filename)
	if clean == "" {
		clean = "media"
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, disp, clean, url.PathEscape(clean)))
}

func (s *Server) tryServeFallback(
	w http.ResponseWriter, r *http.Request, rt *runtimeState, pr *request.ParsedRequest,
	wmSpec *watermarkSpec, acceptHeader string, negotiated, chApplied bool, origErr error,
	ev *telemetry.AccessEvent, st *telemetry.ServerTiming,
) bool {
	if errors.Is(origErr, origin.ErrForbidden) || errors.Is(origErr, origin.ErrSSRFBlocked) {
		return false
	}
	isNotFound := errors.Is(origErr, origin.ErrNotFound)
	if !isNotFound && !rt.cfg.Processing.FallbackOnError {
		return false
	}

	fbPath := rt.cfg.Processing.FallbackImage
	if pr.Source.Kind == request.SourceNamed {
		if sc, ok := rt.cfg.Sources[pr.Source.SourceName]; ok && sc.FallbackImage != "" {
			fbPath = sc.FallbackImage
		}
	}
	if fbPath == "" {
		return false
	}

	ctx := r.Context()
	wmBytes, _ := s.loadWatermarkBytes(ctx, wmSpec)
	res, err := rt.proc.Transform(ctx, processor.SourceInput{FilePath: fbPath, WatermarkData: wmBytes}, pr.Transform, acceptHeader)
	if err != nil {
		return false
	}

	ev.CacheStatus = "FALLBACK"
	ev.OutputFormat = res.Format
	ev.OutputWidth = res.OutputWidth
	ev.OutputHeight = res.OutputHeight
	w.Header().Set("X-Fallback", "true")
	s.applyTimingHeader(w, rt, ev, st)
	w.Header().Set("Content-Type", res.ContentType)
	w.Header().Set("Cache-Control", "public, max-age=60")
	applyVaryHeaders(w, negotiated, chApplied)
	applyContentDisposition(w, pr.Transform.Download, pr.Transform.Filename)
	http.ServeContent(w, r, "", time.Now(), bytes.NewReader(res.Data))
	return true
}

var _ = os.ErrNotExist
