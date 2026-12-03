package control

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	httpx "github.com/asnowfix/home-drive/homedrive/internal/http"
)

// Error codes of the {"error","code"} body.
const (
	CodeNotFound         = "not_found"
	CodeMethodNotAllowed = "method_not_allowed"
	CodeStarting         = "starting"
	CodeBodyTooLarge     = "body_too_large"
	CodeInternal         = "internal"
	CodeBadRequest       = "bad_request"
)

// DecodeJSON decodes the request body into v. On failure it has already
// answered and returns false: 413 body_too_large when the 1 MiB limit was
// hit, 400 bad_request for anything else (empty body, bad JSON, trailing
// data). Endpoints with their own batch limits answer batch_too_large
// themselves.
func DecodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	err := dec.Decode(v)
	if err == nil && dec.More() {
		err = errors.New("unexpected data after the JSON value")
	}
	if err == nil {
		return true
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		WriteError(w, http.StatusRequestEntityTooLarge, CodeBodyTooLarge, "request body is too large")
		return false
	}
	WriteError(w, http.StatusBadRequest, CodeBadRequest, "invalid JSON body: "+err.Error())
	return false
}

// WriteJSON writes v as the JSON response body.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError writes the error body {"error": msg, "code": code}.
func WriteError(w http.ResponseWriter, status int, code, msg string) {
	WriteJSON(w, status, map[string]string{"error": msg, "code": code})
}

// dispatch routes by exact path then method, with JSON 404 and 405 and the
// 1 MiB body limit applied to every request.
func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	byMethod, found := s.routes[r.URL.Path]
	h := byMethod[r.Method]
	var allow []string
	if h == nil {
		for m := range byMethod {
			allow = append(allow, m)
		}
	}
	s.mu.RUnlock()

	switch {
	case !found:
		WriteError(w, http.StatusNotFound, CodeNotFound, "no such endpoint")
	case h == nil:
		sort.Strings(allow)
		w.Header().Set("Allow", strings.Join(allow, ", "))
		WriteError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "method not allowed")
	default:
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		h.ServeHTTP(w, r)
	}
}

// handleMount serves GET /v1/mount.
func (s *Server) handleMount(w http.ResponseWriter, _ *http.Request) {
	s.metrics.IncCounter("homedrive_desktop_http_requests_total_mount")
	doc, ok := s.mountDoc()
	if !ok {
		WriteError(w, http.StatusServiceUnavailable, CodeStarting, "the mount is not ready")
		return
	}
	WriteJSON(w, http.StatusOK, doc)
}

// mountDoc builds the document; ok is false while the VFS is not ready.
func (s *Server) mountDoc() (MountDoc, bool) {
	st, ok := s.cacheStats()
	state := s.state.Load().(State)
	if !ok || state == StateStarting {
		return MountDoc{}, false
	}
	s.mu.RLock()
	contribs := append([]MountContributor(nil), s.contribs...)
	seqSrc := s.seq
	s.mu.RUnlock()

	doc := MountDoc{
		Schema: SchemaVersion, API: APIVersion, Epoch: s.epoch,
		TS:      s.opt.Now().UTC().Format(time.RFC3339),
		Version: s.opt.Version, State: state, MountPoint: s.opt.MountPoint,
		Features: mergeFeatures(contribs),
		Cache: CacheDoc{
			UsedBytes: st.UsedBytes, CapBytes: s.opt.CacheCapBytes,
			Files: st.Files, OutOfSpace: st.OutOfSpace,
		},
		Uploads: UploadsDoc{Queued: st.UploadsQueued, InProgress: st.UploadsInProgress},
	}
	// seq is read before the contributors run: the lost-update rule of 6.6.3.
	if seqSrc != nil {
		doc.Seq = seqSrc.Seq()
	}
	for _, c := range contribs {
		c.ContributeMount(&doc)
	}
	return doc, true
}

// cacheStats returns the VFS statistics, cached for StatsTTL.
func (s *Server) cacheStats() (CacheStats, bool) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	s.mu.RLock()
	src, cached := s.stats, s.cached
	s.mu.RUnlock()
	if src == nil {
		return CacheStats{}, false
	}
	now := s.opt.Now()
	if s.opt.StatsTTL > 0 && cached.ok && now.Sub(cached.at) < s.opt.StatsTTL {
		return cached.stats, true
	}
	st, ok := src.CacheStats()
	if ok {
		s.mu.Lock()
		s.cached = cachedStats{at: now, stats: st, ok: true}
		s.mu.Unlock()
	}
	return st, ok
}

// handleHealthz serves GET /healthz: 200 once mounted, 503 otherwise, in
// the shape NAS mode uses.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	s.metrics.IncCounter("homedrive_desktop_http_requests_total_healthz")
	state := s.state.Load().(State)
	_, ready := s.cacheStats()
	healthy := state == StateMounted && ready
	status := http.StatusOK
	if !healthy {
		status = http.StatusServiceUnavailable
	}
	WriteJSON(w, status, httpx.HealthResult{
		Healthy:    healthy,
		Components: []httpx.ComponentHealth{{Name: "mount", Healthy: healthy, Message: string(state)}},
	})
}

// handleMetrics serves GET /metrics in Prometheus text format, refreshing
// the cache gauges from the VFS first.
func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	if st, ok := s.cacheStats(); ok {
		s.metrics.SetGauge("homedrive_desktop_cache_used_bytes", st.UsedBytes)
		s.metrics.SetGauge("homedrive_desktop_cache_cap_bytes", s.opt.CacheCapBytes)
		s.metrics.SetGauge("homedrive_desktop_cache_files", int64(st.Files))
		s.metrics.SetGauge("homedrive_desktop_uploads_queued", int64(st.UploadsQueued))
		s.metrics.SetGauge("homedrive_desktop_uploads_in_progress", int64(st.UploadsInProgress))
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if _, err := s.metrics.WriteTo(w); err != nil {
		s.log.Error("failed to write metrics", "op", "control", "error", err)
	}
}
