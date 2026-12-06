// Package server is the HTTP layer: routing, validation, rate limiting and error mapping.
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/thiagoCardoso13/shortlink/internal/cache"
	"github.com/thiagoCardoso13/shortlink/internal/limit"
	"github.com/thiagoCardoso13/shortlink/internal/link"
)

//go:embed web/index.html
var indexHTML []byte

// Store is the part of the database the handlers use directly. Redirects go through Resolver instead.
type Store interface {
	Create(ctx context.Context, l link.Link, tokenHash []byte) error
	Get(ctx context.Context, code string) (link.Link, error)
	Delete(ctx context.Context, code string, tokenHash []byte) error
	Ping(ctx context.Context) error
}

// Resolver is the cached redirect lookup.
type Resolver interface {
	Resolve(ctx context.Context, code string) (link.Target, error)
	Invalidate(ctx context.Context, code string)
	Stats() cache.StatsSnapshot
	CacheName() string
}

// Clicks counts successful redirects.
type Clicks interface{ Add(code string) }

// Config is everything the server needs from outside.
type Config struct {
	BaseURL     string // public origin, e.g. https://sho.example
	TrustedHops int    // reverse proxies in front of us whose X-Forwarded-For entry is trusted
	CreateLimit limit.Limiter
	ReadLimit   limit.Limiter
	MaxHours    int
	Now         func() time.Time
}

type Server struct {
	cfg      Config
	store    Store
	resolver Resolver
	clicks   Clicks
	selfHost string
}

func New(cfg Config, st Store, rs Resolver, ck Clicks) *Server {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxHours <= 0 {
		cfg.MaxHours = 24 * 365
	}
	if cfg.CreateLimit == nil {
		cfg.CreateLimit = limit.Unlimited{}
	}
	if cfg.ReadLimit == nil {
		cfg.ReadLimit = limit.Unlimited{}
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	s := &Server{cfg: cfg, store: st, resolver: rs, clicks: ck}
	if u, err := url.Parse(cfg.BaseURL); err == nil {
		s.selfHost = u.Hostname()
	}
	return s
}

// Handler returns the routed, wrapped handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("POST /api/links", s.limited(s.cfg.CreateLimit, s.create))
	mux.HandleFunc("GET /api/links/{code}", s.limited(s.cfg.ReadLimit, s.stats))
	mux.HandleFunc("DELETE /api/links/{code}", s.limited(s.cfg.CreateLimit, s.remove))
	mux.HandleFunc("GET /{code}", s.limited(s.cfg.ReadLimit, s.redirect))
	return recoverer(secure(mux))
}

type createRequest struct {
	URL            string `json:"url"`
	Alias          string `json:"alias"`
	ExpiresInHours int    `json:"expires_in_hours"`
}

type createResponse struct {
	Code        string     `json:"code"`
	ShortURL    string     `json:"short_url"`
	URL         string     `json:"url"`
	ExpiresAt   *time.Time `json:"expires_at"`
	DeleteToken string     `json:"delete_token"`
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req createRequest
	if err := dec.Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "bad_json", "send a JSON object with a url field")
		return
	}
	target, err := link.ValidateURL(req.URL, s.selfHost)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_url", cleanMsg(err))
		return
	}
	if req.Alias != "" {
		if err := link.ValidateAlias(req.Alias); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_alias", cleanMsg(err))
			return
		}
	}
	if req.ExpiresInHours < 0 || req.ExpiresInHours > s.cfg.MaxHours {
		writeError(w, http.StatusUnprocessableEntity, "invalid_expiry", "expires_in_hours must be between 1 and 8760")
		return
	}

	now := s.cfg.Now().UTC()
	l := link.Link{URL: target, CreatedAt: now}
	if req.ExpiresInHours > 0 {
		exp := now.Add(time.Duration(req.ExpiresInHours) * time.Hour)
		l.ExpiresAt = &exp
	}
	token, hash, err := newToken()
	if err != nil {
		serverError(w, r, err)
		return
	}

	if req.Alias != "" {
		l.Code = req.Alias
		if err := s.store.Create(r.Context(), l, hash); err != nil {
			if errors.Is(err, link.ErrCodeTaken) {
				writeError(w, http.StatusConflict, "alias_taken", "that alias is already taken")
				return
			}
			serverError(w, r, err)
			return
		}
	} else if err := s.createRandom(r.Context(), &l, hash); err != nil {
		serverError(w, r, err)
		return
	}
	// Someone may have probed this code before it existed: drop any cached "not found".
	s.resolver.Invalidate(r.Context(), l.Code)

	writeJSON(w, http.StatusCreated, createResponse{
		Code: l.Code, ShortURL: s.cfg.BaseURL + "/" + l.Code, URL: l.URL, ExpiresAt: l.ExpiresAt, DeleteToken: token,
	})
}

// createRandom retries on the (rare) collision of a random code. With 62^7 codes and a unique index this loop
// almost always runs once.
func (s *Server) createRandom(ctx context.Context, l *link.Link, hash []byte) error {
	for range 5 {
		code, err := link.NewCode(link.CodeLength)
		if err != nil {
			return err
		}
		l.Code = code
		err = s.store.Create(ctx, *l, hash)
		if !errors.Is(err, link.ErrCodeTaken) {
			return err
		}
	}
	return errors.New("could not find a free code after 5 attempts")
}

func (s *Server) redirect(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	t, err := s.resolver.Resolve(r.Context(), code)
	switch {
	case err == nil:
		s.clicks.Add(code)
		w.Header().Set("Location", t.URL)
		w.Header().Set("Cache-Control", "private, max-age=0, no-cache")
		w.WriteHeader(http.StatusFound)
	case errors.Is(err, link.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "no such link")
	case errors.Is(err, link.ErrExpired):
		writeError(w, http.StatusGone, "expired", "this link has expired")
	default:
		serverError(w, r, err)
	}
}

type statsResponse struct {
	Code      string     `json:"code"`
	URL       string     `json:"url"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at"`
	Clicks    int64      `json:"clicks"`
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	l, err := s.store.Get(r.Context(), r.PathValue("code"))
	if errors.Is(err, link.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such link")
		return
	}
	if err != nil {
		serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, statsResponse{l.Code, l.URL, l.CreatedAt, l.ExpiresAt, l.Clicks})
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	tok := bearer(r)
	if tok == "" {
		writeError(w, http.StatusUnauthorized, "missing_token", "send the delete token as Authorization: Bearer <token>")
		return
	}
	err := s.store.Delete(r.Context(), code, hashToken(tok))
	switch {
	case err == nil:
		s.resolver.Invalidate(r.Context(), code)
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, link.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "no such link")
	case errors.Is(err, link.ErrForbidden):
		writeError(w, http.StatusForbidden, "wrong_token", "that is not the delete token of this link")
	default:
		serverError(w, r, err)
	}
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	status, code := "ok", http.StatusOK
	if err := s.store.Ping(ctx); err != nil {
		status, code = "database unavailable", http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{"status": status, "cache": s.resolver.CacheName(), "stats": s.resolver.Stats()})
}

func (s *Server) index(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexHTML)
}

// limited applies a rate limit per client IP. If the limiter itself fails (Redis down) the request is allowed:
// refusing everyone because the limiter is broken would turn a cache outage into a full outage.
func (s *Server) limited(l limit.Limiter, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d, err := l.Allow(r.Context(), clientIP(r, s.cfg.TrustedHops))
		if err != nil {
			slog.Warn("rate limiter unavailable, allowing request", "err", err)
		} else if !d.Allowed {
			secs := int(d.RetryAfter.Seconds()) + 1
			w.Header().Set("Retry-After", itoa(secs))
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many requests, slow down")
			return
		}
		next(w, r)
	}
}

// clientIP returns the address to rate limit. Behind `hops` trusted proxies, the client is the entry `hops` from
// the right of X-Forwarded-For: everything left of that was written by the client and cannot be trusted.
func clientIP(r *http.Request, hops int) string {
	if hops > 0 {
		parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		if len(parts) >= hops {
			if ip := strings.TrimSpace(parts[len(parts)-hops]); net.ParseIP(ip) != nil {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func newToken() (token string, hash []byte, err error) {
	b := make([]byte, 24)
	if _, err = rand.Read(b); err != nil {
		return "", nil, err
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, hashToken(token), nil
}

func hashToken(t string) []byte { h := sha256.Sum256([]byte(t)); return h[:] }

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				slog.Error("panic in handler", "panic", v, "path", r.URL.Path)
				writeError(w, http.StatusInternalServerError, "internal", "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type errBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	var b errBody
	b.Error.Code, b.Error.Message = code, msg
	writeJSON(w, status, b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func serverError(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("request failed", "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "internal", "internal error")
}

// cleanMsg turns "invalid url: only http and https" into "only http and https".
func cleanMsg(err error) string {
	msg := err.Error()
	if _, after, ok := strings.Cut(msg, ": "); ok {
		return after
	}
	return msg
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
