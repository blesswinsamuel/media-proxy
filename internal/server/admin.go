package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/blesswinsamuel/media-proxy/internal/auth"
	"github.com/blesswinsamuel/media-proxy/internal/cache"
	"github.com/blesswinsamuel/media-proxy/internal/request"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func (s *Server) metricsHandler() http.Handler {
	return promhttp.HandlerFor(s.gatherer, promhttp.HandlerOpts{})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if fs, ok := s.derivedCache.L1().(*cache.FsCache); ok {
		if err := fs.Ping(); err != nil {
			http.Error(w, "l1 cache unavailable: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
	}
	if l2 := s.derivedCache.L2(); l2 != nil {
		if err := l2.Ping(r.Context()); err != nil {
			http.Error(w, "l2 cache unavailable: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ready\n"))
}

func (s *Server) withAdminAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := s.cfgStore.Get().Server.AdminToken
		if token == "" {
			http.Error(w, "admin API is disabled (server.admin_token not set)", http.StatusForbidden)
			return
		}
		authz := r.Header.Get("Authorization")
		supplied, ok := strings.CutPrefix(authz, "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(supplied), []byte(token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleAdminReload(w http.ResponseWriter, r *http.Request) {
	if err := s.Reload(r.Context()); err != nil {
		http.Error(w, "reload failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"reloaded"}`))
}

type purgeRequest struct {
	Prefix string `json:"prefix"`
	Tenant string `json:"tenant"`
}

func (s *Server) handleAdminPurge(w http.ResponseWriter, r *http.Request) {
	var req purgeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	prefix := strings.TrimSpace(req.Prefix)
	if prefix == "" && req.Tenant != "" {
		prefix = strings.TrimSpace(req.Tenant) + "/"
	}
	if prefix == "" {
		http.Error(w, "prefix or tenant is required", http.StatusBadRequest)
		return
	}

	deleted := s.metaLRU.DeletePrefix(prefix)
	s.versions.deletePrefix(strings.TrimSuffix(prefix, "/") + "|")
	if n, err := s.origCache.DeletePrefix(r.Context(), prefix); err == nil {
		deleted += n
	}
	if n, err := s.derivedCache.DeletePrefix(r.Context(), prefix); err == nil {
		deleted += n
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":  "purged",
		"prefix":  prefix,
		"deleted": deleted,
	})
}

type warmRequest struct {
	TenantKey string   `json:"tenant_key"`
	Source    string   `json:"source"` // e.g. "s/uploads/cat.jpg" or "u/<b64>"
	Ops       []string `json:"ops"`
}

func (s *Server) handleAdminWarm(w http.ResponseWriter, r *http.Request) {
	var req warmRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	tenant, _, err := auth.ParseTenantKey(req.TenantKey)
	if err != nil {
		http.Error(w, "invalid tenant_key", http.StatusBadRequest)
		return
	}
	if req.Source == "" || len(req.Ops) == 0 {
		http.Error(w, "source and ops are required", http.StatusBadRequest)
		return
	}

	rt := s.acquireRuntime()
	// Validate all ops + source resolution synchronously before accepting.
	parsedOps := make([]request.TransformOps, 0, len(req.Ops))
	var parsedSource request.SourceRef
	for i, opStr := range req.Ops {
		fakeReq, err := http.NewRequest(http.MethodGet, "/"+req.TenantKey+"/warm/"+opStr+"/"+strings.TrimPrefix(req.Source, "/"), nil)
		if err != nil {
			rt.release()
			http.Error(w, "invalid warm request", http.StatusBadRequest)
			return
		}
		pr, err := request.Parse(fakeReq)
		if err != nil || pr.Kind != request.KindTransform {
			rt.release()
			http.Error(w, "invalid ops/source at index", http.StatusBadRequest)
			return
		}
		if i == 0 {
			parsedSource = pr.Source
		}
		parsedOps = append(parsedOps, pr.Transform)
	}
	ldr, originTarget, err := rt.registry.Resolve(tenant, parsedSource)
	if err != nil {
		rt.release()
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	sourceCacheID := parsedSource.CacheIdentity(rt.cfg.DynamicURLs.StripPresignParams)
	origKey := tenant + "/orig/" + cache.Sha256Hash(sourceCacheID)
	verKey := tenant + "|" + sourceCacheID

	s.bgWg.Add(1)
	go func() {
		defer s.bgWg.Done()
		defer rt.release()
		ctx, cancel := context.WithTimeout(s.bgCtx, 60*time.Second)
		defer cancel()

		origRes, _, err := s.ensureOriginal(ctx, rt, verKey, origKey, ldr, originTarget)
		if err != nil {
			return
		}
		defer origRes.Release()

		for _, ops := range parsedOps {
			fk := ops.Format
			if !ops.FormatExplicit {
				fk = "auto:webp"
			}
			dk := tenant + "/derived/" + cache.Sha256Hash(sourceCacheID+"|"+origRes.Version+"|"+ops.CanonicalKey(fk))
			if e, _, _, err := s.derivedCache.Open(ctx, dk); err == nil && e != nil {
				_ = e.Body.Close()
				continue
			}
			release, _, _, usedW, err := s.fairSem.Acquire(ctx, tenant, transformWeight(ops))
			if err != nil {
				return
			}
			s.metrics.ProcessingWeightInUse.Add(float64(usedW))
			accept := ""
			if !ops.FormatExplicit {
				accept = "image/webp"
			}
			res, err := rt.proc.Transform(ctx, origRes.Input, ops, accept)
			s.metrics.ProcessingWeightInUse.Sub(float64(usedW))
			release()
			if err == nil {
				_ = s.derivedCache.Put(ctx, dk, res.Data, cache.EntryMeta{
					ContentType: res.ContentType,
					Version:     origRes.Version,
				})
			}
		}
	}()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "accepted",
		"jobs":   len(parsedOps),
	})
}
