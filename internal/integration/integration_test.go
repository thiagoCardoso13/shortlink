// Package integration wires the real PostgreSQL store, a Redis-protocol cache and the HTTP layer together.
package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/thiagoCardoso13/shortlink/internal/cache"
	"github.com/thiagoCardoso13/shortlink/internal/clicks"
	"github.com/thiagoCardoso13/shortlink/internal/limit"
	"github.com/thiagoCardoso13/shortlink/internal/server"
	"github.com/thiagoCardoso13/shortlink/internal/store"
)

type app struct {
	url      string
	st       *store.Store
	counter  *clicks.Counter
	resolver *cache.Resolver
	mr       *miniredis.Miniredis
}

func start(t *testing.T, cacheKind string) *app {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	st, err := store.Open(context.Background(), dsn, 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	var c cache.Cache = cache.None{}
	switch cacheKind {
	case "redis":
		c = cache.NewRedis(rdb)
	case "lru":
		c = cache.NewLRU(1000, nil)
	}
	rs := cache.NewResolver(c, st, cache.Options{})
	ck := clicks.New(st, time.Hour)
	ts := httptest.NewServer(server.New(server.Config{
		BaseURL:     "http://sho.test",
		CreateLimit: limit.NewRedis(rdb, "c", limit.Rate{PerSecond: 100, Burst: 1000}),
	}, st, rs, ck).Handler())
	t.Cleanup(func() { ts.Close(); ck.Close(context.Background()) })
	return &app{url: ts.URL, st: st, counter: ck, resolver: rs, mr: mr}
}

var noFollow = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (a *app) create(t *testing.T, body string) (code, token string) {
	t.Helper()
	resp, err := http.Post(a.url+"/api/links", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Code, DeleteToken string }
	var raw map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&raw)
	if resp.StatusCode != 201 {
		t.Fatalf("create: %d %v", resp.StatusCode, raw)
	}
	out.Code, out.DeleteToken = raw["code"].(string), raw["delete_token"].(string)
	return out.Code, out.DeleteToken
}

func (a *app) status(t *testing.T, path string) (int, string) {
	t.Helper()
	resp, err := noFollow.Get(a.url + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("Location")
}

func TestFullFlowWithEveryCacheBackend(t *testing.T) {
	for _, kind := range []string{"none", "lru", "redis"} {
		t.Run(kind, func(t *testing.T) {
			a := start(t, kind)
			code, token := a.create(t, `{"url":"https://example.com/page"}`)
			for i := 0; i < 5; i++ {
				if s, loc := a.status(t, "/"+code); s != 302 || loc != "https://example.com/page" {
					t.Fatalf("redirect: %d %q", s, loc)
				}
			}
			a.counter.Flush(context.Background())
			l, err := a.st.Get(context.Background(), code)
			if err != nil || l.Clicks != 5 {
				t.Fatalf("clicks %d, %v", l.Clicks, err)
			}
			req, _ := http.NewRequest("DELETE", a.url+"/api/links/"+code, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 204 {
				t.Fatalf("delete: %v %v", resp, err)
			}
			if s, _ := a.status(t, "/"+code); s != 404 {
				t.Fatalf("after delete: %d", s)
			}
		})
	}
}

// With the cache on, a burst of redirects for one link reads PostgreSQL once.
func TestCacheAbsorbsRepeatedReads(t *testing.T) {
	a := start(t, "redis")
	code, _ := a.create(t, `{"url":"https://example.com/hot"}`)
	var wg sync.WaitGroup
	for i := 0; i < 300; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); a.status(t, "/"+code) }()
	}
	wg.Wait()
	if s := a.resolver.Stats(); s.DBLoads != 1 {
		t.Fatalf("300 redirects caused %d database reads: %+v", s.DBLoads, s)
	}
}

func TestRedisOutageDoesNotBreakRedirects(t *testing.T) {
	a := start(t, "redis")
	code, _ := a.create(t, `{"url":"https://example.com/x"}`)
	a.mr.Close()
	if s, _ := a.status(t, "/"+code); s != 302 {
		t.Fatalf("with Redis down the database must answer: %d", s)
	}
}

func TestConcurrentSameAliasOnlyOneWins(t *testing.T) {
	a := start(t, "lru")
	alias := "it-" + time.Now().Format("150405.000000")
	alias = strings.ReplaceAll(alias, ".", "-")
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(a.url+"/api/links", "application/json", strings.NewReader(`{"url":"https://example.com","alias":"`+alias+`"}`))
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			mu.Lock()
			codes[resp.StatusCode]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[201] != 1 || codes[409] != 19 {
		t.Fatalf("statuses: %v", codes)
	}
}
