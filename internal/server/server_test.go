package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thiagoCardoso13/shortlink/internal/cache"
	"github.com/thiagoCardoso13/shortlink/internal/limit"
	"github.com/thiagoCardoso13/shortlink/internal/link"
)

// memStore is an in-memory Store with the same contract as the PostgreSQL one.
type memStore struct {
	mu     sync.Mutex
	links  map[string]link.Link
	tokens map[string][]byte
	loads  int
	down   bool
}

func newMem() *memStore { return &memStore{links: map[string]link.Link{}, tokens: map[string][]byte{}} }

func (m *memStore) Create(_ context.Context, l link.Link, h []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.links[l.Code]; ok {
		return link.ErrCodeTaken
	}
	m.links[l.Code], m.tokens[l.Code] = l, h
	return nil
}
func (m *memStore) Get(_ context.Context, c string) (link.Link, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.links[c]; ok {
		return l, nil
	}
	return link.Link{}, link.ErrNotFound
}
func (m *memStore) Resolve(_ context.Context, c string) (link.Target, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loads++
	if l, ok := m.links[c]; ok {
		return link.Target{URL: l.URL, ExpiresAt: l.ExpiresAt}, nil
	}
	return link.Target{}, link.ErrNotFound
}
func (m *memStore) Delete(_ context.Context, c string, h []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[c]
	if !ok {
		return link.ErrNotFound
	}
	if !bytes.Equal(t, h) {
		return link.ErrForbidden
	}
	delete(m.links, c)
	delete(m.tokens, c)
	return nil
}
func (m *memStore) Ping(context.Context) error {
	if m.down {
		return context.DeadlineExceeded
	}
	return nil
}

type clickSpy struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *clickSpy) Add(code string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[code]++
}

type env struct {
	srv    *httptest.Server
	store  *memStore
	clicks *clickSpy
	now    *time.Time
}

func setup(t *testing.T, mut func(*Config)) *env {
	t.Helper()
	st, ck := newMem(), &clickSpy{}
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	e := &env{store: st, clicks: ck, now: &now}
	clock := func() time.Time { return *e.now }
	cfg := Config{BaseURL: "http://sho.test", Now: clock}
	if mut != nil {
		mut(&cfg)
	}
	rs := cache.NewResolver(cache.NewLRU(1000, clock), st, cache.Options{Now: clock})
	e.srv = httptest.NewServer(New(cfg, st, rs, ck).Handler())
	t.Cleanup(e.srv.Close)
	return e
}

func (e *env) do(t *testing.T, method, path, body string, hdr ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp, buf.String()
}

func (e *env) create(t *testing.T, body string) (createResponse, int) {
	t.Helper()
	resp, out := e.do(t, "POST", "/api/links", body)
	var c createResponse
	_ = json.Unmarshal([]byte(out), &c)
	return c, resp.StatusCode
}

func errCode(t *testing.T, body string) string {
	t.Helper()
	var b errBody
	if err := json.Unmarshal([]byte(body), &b); err != nil {
		t.Fatalf("not an error body: %q", body)
	}
	return b.Error.Code
}

func TestCreateAndRedirect(t *testing.T) {
	e := setup(t, nil)
	c, status := e.create(t, `{"url":"https://example.com/long/path?q=1"}`)
	if status != 201 || len(c.Code) != link.CodeLength || c.DeleteToken == "" || c.ShortURL != "http://sho.test/"+c.Code {
		t.Fatalf("create: %d %+v", status, c)
	}
	resp, _ := e.do(t, "GET", "/"+c.Code, "")
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "https://example.com/long/path?q=1" {
		t.Fatalf("redirect: %d %v", resp.StatusCode, resp.Header)
	}
	if e.clicks.n[c.Code] != 1 {
		t.Fatalf("clicks %v", e.clicks.n)
	}
}

func TestUnknownCodeIs404AndNotCounted(t *testing.T) {
	e := setup(t, nil)
	resp, body := e.do(t, "GET", "/nope123", "")
	if resp.StatusCode != 404 || errCode(t, body) != "not_found" || len(e.clicks.n) != 0 {
		t.Fatalf("%d %s %v", resp.StatusCode, body, e.clicks.n)
	}
}

func TestCreateRejectsBadInput(t *testing.T) {
	e := setup(t, nil)
	cases := []struct {
		name, body, code string
		status           int
	}{
		{"not json", `nope`, "bad_json", 400},
		{"unknown field", `{"url":"https://a.com","x":1}`, "bad_json", 400},
		{"empty", `{}`, "invalid_url", 422},
		{"javascript", `{"url":"javascript:alert(1)"}`, "invalid_url", 422},
		{"relative", `{"url":"example.com"}`, "invalid_url", 422},
		{"self", `{"url":"http://sho.test/abc"}`, "invalid_url", 422},
		{"alias reserved", `{"url":"https://a.com","alias":"api"}`, "invalid_alias", 422},
		{"alias chars", `{"url":"https://a.com","alias":"a b c"}`, "invalid_alias", 422},
		{"expiry negative", `{"url":"https://a.com","expires_in_hours":-1}`, "invalid_expiry", 422},
		{"expiry huge", `{"url":"https://a.com","expires_in_hours":999999}`, "invalid_expiry", 422},
		{"too large", `{"url":"https://a.com/` + strings.Repeat("a", 9000) + `"}`, "too_large", 413},
	}
	for _, c := range cases {
		resp, body := e.do(t, "POST", "/api/links", c.body)
		if resp.StatusCode != c.status || errCode(t, body) != c.code {
			t.Errorf("%s: %d %s", c.name, resp.StatusCode, body)
		}
	}
}

func TestAlias(t *testing.T) {
	e := setup(t, nil)
	c, status := e.create(t, `{"url":"https://example.com","alias":"my-link"}`)
	if status != 201 || c.Code != "my-link" {
		t.Fatalf("%d %+v", status, c)
	}
	resp, body := e.do(t, "POST", "/api/links", `{"url":"https://other.com","alias":"my-link"}`)
	if resp.StatusCode != 409 || errCode(t, body) != "alias_taken" {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if r, _ := e.do(t, "GET", "/my-link", ""); r.Header.Get("Location") != "https://example.com" {
		t.Fatal("the first owner of an alias must keep it")
	}
}

func TestExpiry(t *testing.T) {
	e := setup(t, nil)
	c, _ := e.create(t, `{"url":"https://example.com","expires_in_hours":2}`)
	if r, _ := e.do(t, "GET", "/"+c.Code, ""); r.StatusCode != 302 {
		t.Fatal("should redirect before expiry")
	}
	*e.now = e.now.Add(3 * time.Hour)
	resp, body := e.do(t, "GET", "/"+c.Code, "")
	if resp.StatusCode != 410 || errCode(t, body) != "expired" {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}

func TestDeleteNeedsTheRightToken(t *testing.T) {
	e := setup(t, nil)
	c, _ := e.create(t, `{"url":"https://example.com"}`)
	e.do(t, "GET", "/"+c.Code, "") // warm the cache: delete must invalidate it
	if r, _ := e.do(t, "DELETE", "/api/links/"+c.Code, ""); r.StatusCode != 401 {
		t.Fatalf("no token: %d", r.StatusCode)
	}
	if r, _ := e.do(t, "DELETE", "/api/links/"+c.Code, "", "Authorization", "Bearer wrong"); r.StatusCode != 403 {
		t.Fatalf("wrong token: %d", r.StatusCode)
	}
	if r, _ := e.do(t, "GET", "/"+c.Code, ""); r.StatusCode != 302 {
		t.Fatal("a wrong token must not delete")
	}
	if r, _ := e.do(t, "DELETE", "/api/links/"+c.Code, "", "Authorization", "Bearer "+c.DeleteToken); r.StatusCode != 204 {
		t.Fatalf("right token: %d", r.StatusCode)
	}
	if r, _ := e.do(t, "GET", "/"+c.Code, ""); r.StatusCode != 404 {
		t.Fatalf("after delete: %d (stale cache?)", r.StatusCode)
	}
	if r, _ := e.do(t, "DELETE", "/api/links/nothing", "", "Authorization", "Bearer x"); r.StatusCode != 404 {
		t.Fatalf("missing link: %d", r.StatusCode)
	}
}

func TestOnlyTheHashOfTheTokenIsStored(t *testing.T) {
	e := setup(t, nil)
	c, _ := e.create(t, `{"url":"https://example.com"}`)
	want := sha256.Sum256([]byte(c.DeleteToken))
	got := e.store.tokens[c.Code]
	if !bytes.Equal(got, want[:]) || bytes.Contains(got, []byte(c.DeleteToken)) {
		t.Fatal("token must be stored hashed")
	}
}

// A code probed before it exists is cached as "not found"; creating it must clear that.
func TestCreateClearsNegativeCache(t *testing.T) {
	e := setup(t, nil)
	if r, _ := e.do(t, "GET", "/wanted", ""); r.StatusCode != 404 {
		t.Fatal("setup")
	}
	if _, status := e.create(t, `{"url":"https://example.com","alias":"wanted"}`); status != 201 {
		t.Fatal(status)
	}
	if r, _ := e.do(t, "GET", "/wanted", ""); r.StatusCode != 302 {
		t.Fatalf("stale negative cache: %d", r.StatusCode)
	}
}

func TestStats(t *testing.T) {
	e := setup(t, nil)
	c, _ := e.create(t, `{"url":"https://example.com"}`)
	resp, body := e.do(t, "GET", "/api/links/"+c.Code, "")
	var s statsResponse
	_ = json.Unmarshal([]byte(body), &s)
	if resp.StatusCode != 200 || s.URL != "https://example.com" || s.Code != c.Code {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if r, _ := e.do(t, "GET", "/api/links/missing", ""); r.StatusCode != 404 {
		t.Fatal("missing")
	}
}

func TestRateLimitOnCreate(t *testing.T) {
	e := setup(t, func(c *Config) {
		c.CreateLimit = limit.NewMemory(limit.Rate{PerSecond: 0.001, Burst: 2}, nil)
	})
	for i := 0; i < 2; i++ {
		if _, status := e.create(t, `{"url":"https://example.com"}`); status != 201 {
			t.Fatalf("request %d: %d", i, status)
		}
	}
	resp, body := e.do(t, "POST", "/api/links", `{"url":"https://example.com"}`)
	if resp.StatusCode != 429 || errCode(t, body) != "rate_limited" || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("%d %s %v", resp.StatusCode, body, resp.Header)
	}
}

type failingLimiter struct{}

func (failingLimiter) Allow(context.Context, string) (limit.Decision, error) {
	return limit.Decision{}, context.DeadlineExceeded
}

func TestLimiterOutageFailsOpen(t *testing.T) {
	e := setup(t, func(c *Config) { c.CreateLimit, c.ReadLimit = failingLimiter{}, failingLimiter{} })
	if _, status := e.create(t, `{"url":"https://example.com"}`); status != 201 {
		t.Fatalf("status %d", status)
	}
}

func TestClientIPBehindTrustedProxy(t *testing.T) {
	mk := func(remote, xff string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	cases := []struct {
		name string
		r    *http.Request
		hops int
		want string
	}{
		{"direct", mk("203.0.113.9:1234", ""), 0, "203.0.113.9"},
		{"header ignored when not trusted", mk("203.0.113.9:1234", "1.2.3.4"), 0, "203.0.113.9"},
		{"one proxy", mk("10.0.0.1:80", "198.51.100.7"), 1, "198.51.100.7"},
		{"client cannot spoof by prepending", mk("10.0.0.1:80", "6.6.6.6, 198.51.100.7"), 1, "198.51.100.7"},
		{"two proxies", mk("10.0.0.1:80", "198.51.100.7, 10.1.1.1"), 2, "198.51.100.7"},
		{"garbage falls back", mk("203.0.113.9:1234", "not-an-ip"), 1, "203.0.113.9"},
		{"too few entries falls back", mk("203.0.113.9:1234", "198.51.100.7"), 2, "203.0.113.9"},
	}
	for _, c := range cases {
		if got := clientIP(c.r, c.hops); got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

func TestHealth(t *testing.T) {
	e := setup(t, nil)
	if r, body := e.do(t, "GET", "/healthz", ""); r.StatusCode != 200 || !strings.Contains(body, `"cache":"lru"`) {
		t.Fatalf("%d %s", r.StatusCode, body)
	}
	e.store.down = true
	if r, _ := e.do(t, "GET", "/healthz", ""); r.StatusCode != 503 {
		t.Fatalf("db down: %d", r.StatusCode)
	}
}

func TestIndexAndSecurityHeaders(t *testing.T) {
	e := setup(t, nil)
	resp, body := e.do(t, "GET", "/", "")
	if resp.StatusCode != 200 || !strings.Contains(body, "Shortlink") || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
}

func TestMethodsAreRestricted(t *testing.T) {
	e := setup(t, nil)
	if r, _ := e.do(t, "POST", "/abc", ""); r.StatusCode != 405 {
		t.Fatalf("POST on a short code: %d", r.StatusCode)
	}
}
