// Package httpapi serves the Turborepo 2.11 remote cache HTTP API.
//
// Routes, all under /v8 except the unauthenticated health check:
//
//	GET  /healthz
//	GET  /v8/artifacts/status
//	HEAD /v8/artifacts/{hash}
//	GET  /v8/artifacts/{hash}
//	PUT  /v8/artifacts/{hash}
//	POST /v8/artifacts
//	POST /v8/artifacts/events
//
// teamId and slug query parameters are accepted and ignored. This server is
// single-tenant; the bearer token selects the main or shared area.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/CoderPush/turborepo-cache/internal/auth"
	"github.com/CoderPush/turborepo-cache/internal/storage"
)

const (
	headerDuration = "x-artifact-duration"
	headerTag      = "x-artifact-tag"
	headerSHA      = "x-artifact-sha"
	headerDirty    = "x-artifact-dirty-hash"

	maxJSONBytes = 2 << 20
	maxHashes    = 8192
	maxQueryVal  = 256
)

// Options are the HTTP-facing limits.
type Options struct {
	MaxArtifactBytes int64
	// MaxBytes is the total storage cap. Negative disables eviction.
	MaxBytes   int64
	RequireTag bool
}

// Server is the remote cache HTTP API.
type Server struct {
	store storage.Store
	authn *auth.Authenticator
	opts  Options
	log   *slog.Logger
}

// New returns a server. log may be nil.
func New(store storage.Store, authn *auth.Authenticator, opts Options, log *slog.Logger) *Server {
	if log == nil {
		log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	if opts.MaxArtifactBytes <= 0 {
		opts.MaxArtifactBytes = 512 << 20
	}
	return &Server{store: store, authn: authn, opts: opts, log: log}
}

// Handler is the HTTP handler, including /healthz.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /v8/artifacts/status", s.auth(s.status))
	mux.HandleFunc("POST /v8/artifacts/events", s.auth(s.events))
	mux.HandleFunc("POST /v8/artifacts", s.auth(s.query))
	// GET also serves HEAD. A separate HEAD pattern conflicts with the more
	// specific GET /v8/artifacts/status route in Go 1.22's ServeMux.
	mux.HandleFunc("GET /v8/artifacts/{hash}", s.auth(s.download))
	mux.HandleFunc("PUT /v8/artifacts/{hash}", s.auth(s.upload))
	return mux
}

// RunEviction evicts once per tick until ctx is done or ticks is closed.
// A tick value is ignored; the cap comes from the server options.
func (s *Server) RunEviction(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				return
			}
			if err := s.evict(); err != nil && ctx.Err() == nil {
				s.log.Error("evict", "err", err)
			}
		}
	}
}

func (s *Server) evict() error {
	if s.opts.MaxBytes < 0 {
		return nil
	}
	stats, err := s.store.Evict(s.opts.MaxBytes)
	if err != nil {
		return err
	}
	if stats.Removed > 0 {
		s.log.Info("evict", "removed", stats.Removed, "freed", stats.Freed, "remaining", stats.Remaining)
	}
	return nil
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ready(); err != nil {
		s.log.Error("healthz", "err", err)
		s.writeError(w, http.StatusServiceUnavailable, "unavailable", "storage not ready")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	if err := checkTeamQuery(r); err != nil {
		s.writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	// Both roles can write, each to its own area, so the cache is enabled
	// and not read-only. "readOnly" is omitted; Turbo 2.11 treats absence as false.
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "enabled"})
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	if err := checkTeamQuery(r); err != nil {
		s.writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	// Accepted and ignored. The body is discarded so a client retry sees 200.
	n, err := io.Copy(io.Discard, io.LimitReader(r.Body, maxJSONBytes+1))
	if err != nil {
		s.log.Error("events", "err", err)
		s.writeError(w, http.StatusBadRequest, "bad_request", "could not read body")
		return
	}
	if n > maxJSONBytes {
		s.writeError(w, http.StatusRequestEntityTooLarge, "too_large", "event body is too large")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) query(w http.ResponseWriter, r *http.Request) {
	if err := checkTeamQuery(r); err != nil {
		s.writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	role := roleFrom(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBytes)
	var req struct {
		Hashes []string `json:"hashes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.writeError(w, http.StatusRequestEntityTooLarge, "too_large", "query body is too large")
			return
		}
		s.writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	if req.Hashes == nil {
		s.writeError(w, http.StatusBadRequest, "bad_request", "hashes is required")
		return
	}
	if len(req.Hashes) > maxHashes {
		s.writeError(w, http.StatusBadRequest, "bad_request", "too many hashes")
		return
	}
	out := make(map[string]*artifactInfo, len(req.Hashes))
	for _, hash := range req.Hashes {
		if !storage.ValidHash(hash) {
			s.writeError(w, http.StatusBadRequest, "bad_request", "invalid artifact hash")
			return
		}
		_, meta, ok, err := s.lookup(role, hash, "query")
		if err != nil {
			s.log.Error("query", "err", err, "hash", hash)
			s.writeError(w, http.StatusInternalServerError, "internal", "storage error")
			return
		}
		if !ok {
			out[hash] = nil
			continue
		}
		info := &artifactInfo{Size: meta.Size, TaskDurationMs: meta.DurationMs}
		if meta.Tag != "" {
			info.Tag = meta.Tag
		}
		if meta.SHA != "" {
			info.SHA = meta.SHA
		}
		if meta.DirtyHash != "" {
			info.DirtyHash = meta.DirtyHash
		}
		out[hash] = info
	}
	s.writeJSON(w, http.StatusOK, out)
}

type artifactInfo struct {
	Size           int64  `json:"size"`
	TaskDurationMs int64  `json:"taskDurationMs"`
	Tag            string `json:"tag,omitempty"`
	SHA            string `json:"sha,omitempty"`
	DirtyHash      string `json:"dirtyHash,omitempty"`
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	if err := checkTeamQuery(r); err != nil {
		s.writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	hash := r.PathValue("hash")
	if !storage.ValidHash(hash) {
		s.writeError(w, http.StatusBadRequest, "bad_request", "invalid artifact hash")
		return
	}
	role := roleFrom(r.Context())
	op := "get"
	if r.Method == http.MethodHead {
		op = "head"
	}
	area, meta, ok, err := s.lookup(role, hash, op)
	if err != nil {
		s.log.Error(op, "err", err, "hash", hash)
		s.writeError(w, http.StatusInternalServerError, "internal", "storage error")
		return
	}
	if !ok {
		s.writeError(w, http.StatusNotFound, "not_found", "artifact not found")
		return
	}
	if r.Method == http.MethodHead {
		writeArtifactHeaders(w, meta)
		w.WriteHeader(http.StatusOK)
		return
	}
	got, body, err := s.store.Get(area, hash)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "not_found", "artifact not found")
			return
		}
		s.log.Error("get", "err", err, "hash", hash, "area", area)
		s.writeError(w, http.StatusInternalServerError, "internal", "storage error")
		return
	}
	defer func() {
		if cerr := body.Close(); cerr != nil {
			s.log.Error("get", "err", cerr, "hash", hash, "op", "close")
		}
	}()
	writeArtifactHeaders(w, got)
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, body); err != nil {
		s.log.Error("get", "err", err, "hash", hash, "op", "copy")
	}
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	if err := checkTeamQuery(r); err != nil {
		s.writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	hash := r.PathValue("hash")
	if !storage.ValidHash(hash) {
		s.writeError(w, http.StatusBadRequest, "bad_request", "invalid artifact hash")
		return
	}
	role := roleFrom(r.Context())
	area, ok := storage.WriteArea(string(role))
	if !ok {
		s.writeError(w, http.StatusUnauthorized, "unauthorized", "invalid token")
		return
	}
	meta, err := metaFromHeaders(r, s.opts.RequireTag)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	prefix, err := storage.PrefixSize(meta)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	limit := s.opts.MaxArtifactBytes
	if s.opts.MaxBytes >= 0 {
		room := s.opts.MaxBytes - int64(prefix)
		if room < limit {
			limit = room
		}
	}
	if limit < 0 {
		limit = 0
	}
	if r.ContentLength > limit {
		s.writeError(w, http.StatusRequestEntityTooLarge, "too_large", "artifact exceeds size limit")
		return
	}
	body := &limitedReader{r: r.Body, limit: limit}
	n, err := s.store.Put(area, hash, body, meta)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			s.writeError(w, http.StatusRequestEntityTooLarge, "too_large", "artifact exceeds size limit")
			return
		}
		s.log.Error("put", "err", err, "hash", hash, "area", area, "role", string(role))
		s.writeError(w, http.StatusInternalServerError, "internal", "storage error")
		return
	}
	if err := s.evict(); err != nil {
		s.log.Error("evict", "err", err, "hash", hash)
	}
	s.log.Info("artifact",
		"op", "put",
		"result", "write",
		"role", string(role),
		"area", area,
		"hash", hash,
		"bytes", n,
	)
	s.writeJSON(w, http.StatusOK, map[string][]string{"urls": {}})
}

// lookup records a hit or a miss for each area it inspects.
// The main role never consults the shared area. The shared role reads its
// own area and then falls back to main.
func (s *Server) lookup(role auth.Role, hash, op string) (string, storage.Meta, bool, error) {
	for _, area := range storage.ReadAreas(string(role)) {
		meta, err := s.store.Stat(area, hash)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				s.log.Info("artifact",
					"op", op,
					"result", "miss",
					"role", string(role),
					"area", area,
					"hash", hash,
				)
				continue
			}
			return "", storage.Meta{}, false, err
		}
		s.log.Info("artifact",
			"op", op,
			"result", "hit",
			"role", string(role),
			"area", area,
			"hash", hash,
			"bytes", meta.Size,
		)
		return area, meta, true, nil
	}
	return "", storage.Meta{}, false, nil
}

func metaFromHeaders(r *http.Request, requireTag bool) (storage.Meta, error) {
	var meta storage.Meta
	if v := r.Header.Get(headerDuration); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return storage.Meta{}, errors.New("invalid x-artifact-duration")
		}
		meta.DurationMs = n
	}
	meta.Tag = r.Header.Get(headerTag)
	if requireTag && meta.Tag == "" {
		return storage.Meta{}, errors.New("x-artifact-tag is required")
	}
	if !storage.ValidTokenValue(meta.Tag, 600) {
		return storage.Meta{}, errors.New("invalid x-artifact-tag")
	}
	meta.SHA = r.Header.Get(headerSHA)
	if meta.SHA != "" && (!storage.ValidHash(meta.SHA) || len(meta.SHA) > 64) {
		return storage.Meta{}, errors.New("invalid x-artifact-sha")
	}
	meta.DirtyHash = r.Header.Get(headerDirty)
	if !storage.ValidTokenValue(meta.DirtyHash, 128) {
		return storage.Meta{}, errors.New("invalid x-artifact-dirty-hash")
	}
	return meta, nil
}

func writeArtifactHeaders(w http.ResponseWriter, meta storage.Meta) {
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	h.Set("Cache-Control", "no-store")
	h.Set(headerDuration, strconv.FormatInt(meta.DurationMs, 10))
	if meta.Tag != "" {
		h.Set(headerTag, meta.Tag)
	}
	if meta.SHA != "" {
		h.Set(headerSHA, meta.SHA)
	}
	if meta.DirtyHash != "" {
		h.Set(headerDirty, meta.DirtyHash)
	}
}

func checkTeamQuery(r *http.Request) error {
	for _, key := range []string{"teamId", "slug"} {
		v := r.URL.Query().Get(key)
		if !storage.ValidTokenValue(v, maxQueryVal) {
			return errors.New(key + " is invalid")
		}
	}
	return nil
}

type roleKey struct{}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			s.log.Info("auth", "result", "reject", "reason", "missing")
			s.writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid token")
			return
		}
		role, ok := s.authn.Role(token)
		if !ok {
			s.log.Info("auth", "result", "reject", "reason", "invalid")
			s.writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid token")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), roleKey{}, role)))
	}
}

func roleFrom(ctx context.Context) auth.Role {
	role, _ := ctx.Value(roleKey{}).(auth.Role)
	return role
}

func bearerToken(header string) (string, bool) {
	const prefix = "Bearer "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	token := header[len(prefix):]
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", false
	}
	return token, true
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (s *Server) writeError(w http.ResponseWriter, status int, code, message string) {
	s.writeJSON(w, status, apiError{Code: code, Message: message})
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		s.log.Error("write json", "err", err)
	}
}

var errTooLarge = errors.New("artifact body exceeds size limit")

// limitedReader reads at most limit bytes. One extra byte makes Read return
// errTooLarge without delivering that byte, so a caller can discard a partial
// object instead of storing it.
type limitedReader struct {
	r     io.Reader
	n     int64
	limit int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n > l.limit {
		return 0, errTooLarge
	}
	if l.n == l.limit {
		var extra [1]byte
		n, err := l.r.Read(extra[:])
		if n > 0 {
			l.n++
			return 0, errTooLarge
		}
		if err == nil {
			return 0, io.EOF
		}
		return 0, err
	}
	remain := l.limit - l.n
	if int64(len(p)) > remain {
		p = p[:remain]
	}
	n, err := l.r.Read(p)
	l.n += int64(n)
	return n, err
}
