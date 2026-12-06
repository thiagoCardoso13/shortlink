package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/thiagoCardoso13/shortlink/internal/link"
)

type fakeSource struct {
	mu     sync.Mutex
	data   map[string]link.Target
	calls  atomic.Int64
	delay  time.Duration
	failed error
}

func (f *fakeSource) Resolve(_ context.Context, code string) (link.Target, error) {
	f.calls.Add(1)
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failed != nil {
		return link.Target{}, f.failed
	}
	t, ok := f.data[code]
	if !ok {
		return link.Target{}, link.ErrNotFound
	}
	return t, nil
}

type clock struct{ t atomic.Int64 }

func newClock() *clock {
	c := &clock{}
	c.t.Store(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC).UnixNano())
	return c
}
func (c *clock) Now() time.Time          { return time.Unix(0, c.t.Load()).UTC() }
func (c *clock) Advance(d time.Duration) { c.t.Add(int64(d)) }

func backends(t *testing.T, ck *clock) map[string]Cache {
	mr := miniredis.RunT(t)
	return map[string]Cache{
		"lru":   NewLRU(1000, ck.Now),
		"redis": NewRedis(redis.NewClient(&redis.Options{Addr: mr.Addr()})),
	}
}

func TestBackendsRoundTrip(t *testing.T) {
	ctx := context.Background()
	exp := time.Date(2027, 2, 3, 4, 5, 6, 0, time.UTC)
	for name, c := range backends(t, newClock()) {
		t.Run(name, func(t *testing.T) {
			if _, ok, err := c.Get(ctx, "a"); ok || err != nil {
				t.Fatalf("empty cache: %v %v", ok, err)
			}
			want := Entry{URL: "https://example.com/x?a=1|2", ExpiresAt: &exp}
			if err := c.Set(ctx, "a", want, time.Minute); err != nil {
				t.Fatal(err)
			}
			got, ok, err := c.Get(ctx, "a")
			if err != nil || !ok || got.URL != want.URL || got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) || got.Missing {
				t.Fatalf("got %+v %v %v", got, ok, err)
			}
			_ = c.Set(ctx, "m", Entry{Missing: true}, time.Minute)
			if got, ok, _ := c.Get(ctx, "m"); !ok || !got.Missing {
				t.Fatalf("negative entry lost: %+v", got)
			}
			_ = c.Delete(ctx, "a")
			if _, ok, _ := c.Get(ctx, "a"); ok {
				t.Fatal("deleted entry still there")
			}
		})
	}
}

func TestLRUEvictsLeastRecentlyUsed(t *testing.T) {
	ctx := context.Background()
	l := NewLRU(shards*2, nil) // two entries per shard
	// Find three keys that land in the same shard.
	var keys []string
	target := l.pick("k0")
	for i := 0; len(keys) < 3; i++ {
		k := "k" + string(rune('0'+i%10)) + string(rune('a'+i/10))
		if l.pick(k) == target {
			keys = append(keys, k)
		}
	}
	_ = l.Set(ctx, keys[0], Entry{URL: "0"}, time.Hour)
	_ = l.Set(ctx, keys[1], Entry{URL: "1"}, time.Hour)
	_, _, _ = l.Get(ctx, keys[0]) // touch 0, so 1 is now the oldest
	_ = l.Set(ctx, keys[2], Entry{URL: "2"}, time.Hour)
	if _, ok, _ := l.Get(ctx, keys[1]); ok {
		t.Fatal("the least recently used key should be gone")
	}
	for _, k := range []string{keys[0], keys[2]} {
		if _, ok, _ := l.Get(ctx, k); !ok {
			t.Fatalf("%s should have survived", k)
		}
	}
}

func TestLRUBoundedSize(t *testing.T) {
	l := NewLRU(160, nil)
	for i := 0; i < 5000; i++ {
		_ = l.Set(context.Background(), "key"+time.Duration(i).String(), Entry{URL: "x"}, time.Hour)
	}
	if n := l.Len(); n > 160 {
		t.Fatalf("holds %d entries, capacity 160", n)
	}
}

func TestLRUHonoursTTL(t *testing.T) {
	ck := newClock()
	l := NewLRU(100, ck.Now)
	_ = l.Set(context.Background(), "a", Entry{URL: "x"}, time.Minute)
	ck.Advance(59 * time.Second)
	if _, ok, _ := l.Get(context.Background(), "a"); !ok {
		t.Fatal("expired too early")
	}
	ck.Advance(2 * time.Second)
	if _, ok, _ := l.Get(context.Background(), "a"); ok {
		t.Fatal("still there after ttl")
	}
}

func TestRedisCorruptValueIsAMiss(t *testing.T) {
	mr := miniredis.RunT(t)
	c := NewRedis(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	for _, bad := range []string{"", "zzz", "U", "Uabc|http://x", "U0|"} {
		_ = mr.Set("sl:c", bad)
		if _, ok, err := c.Get(context.Background(), "c"); ok || err != nil {
			t.Errorf("%q: ok=%v err=%v", bad, ok, err)
		}
	}
}

func TestResolverHitMissAndNegativeCaching(t *testing.T) {
	ck := newClock()
	for name, c := range backends(t, ck) {
		t.Run(name, func(t *testing.T) {
			src := &fakeSource{data: map[string]link.Target{"ok": {URL: "https://example.com"}}}
			r := NewResolver(c, src, Options{Now: ck.Now, NegativeTTL: 30 * time.Second})
			ctx := context.Background()
			for i := 0; i < 5; i++ {
				if tg, err := r.Resolve(ctx, "ok"); err != nil || tg.URL != "https://example.com" {
					t.Fatalf("ok: %v %v", tg, err)
				}
			}
			if src.calls.Load() != 1 {
				t.Fatalf("5 reads of a cached link hit the source %d times", src.calls.Load())
			}
			for i := 0; i < 5; i++ {
				if _, err := r.Resolve(ctx, "nope"); !errors.Is(err, link.ErrNotFound) {
					t.Fatalf("nope: %v", err)
				}
			}
			if src.calls.Load() != 2 {
				t.Fatalf("negative caching missing: %d source calls", src.calls.Load())
			}
		})
	}
}

// Real-time expiry is covered separately; here the fake clock moves past the link's expiry while it is cached.
func TestResolverExpiryBeatsCachedEntry(t *testing.T) {
	ck := newClock()
	exp := ck.Now().Add(10 * time.Minute)
	src := &fakeSource{data: map[string]link.Target{"e": {URL: "https://example.com", ExpiresAt: &exp}}}
	r := NewResolver(NewLRU(100, ck.Now), src, Options{Now: ck.Now, TTL: time.Hour})
	ctx := context.Background()
	if _, err := r.Resolve(ctx, "e"); err != nil {
		t.Fatal(err)
	}
	ck.Advance(9 * time.Minute)
	if _, err := r.Resolve(ctx, "e"); err != nil {
		t.Fatalf("still valid: %v", err)
	}
	ck.Advance(2 * time.Minute)
	if _, err := r.Resolve(ctx, "e"); !errors.Is(err, link.ErrExpired) {
		t.Fatalf("want ErrExpired, got %v", err)
	}
}

func TestResolverExpiredLinkIsCachedBriefly(t *testing.T) {
	ck := newClock()
	past := ck.Now().Add(-time.Hour)
	src := &fakeSource{data: map[string]link.Target{"old": {URL: "https://example.com", ExpiresAt: &past}}}
	r := NewResolver(NewLRU(100, ck.Now), src, Options{Now: ck.Now})
	for i := 0; i < 4; i++ {
		if _, err := r.Resolve(context.Background(), "old"); !errors.Is(err, link.ErrExpired) {
			t.Fatalf("%v", err)
		}
	}
	if src.calls.Load() != 1 {
		t.Fatalf("expired link reached the source %d times", src.calls.Load())
	}
}

// The reason singleflight exists: 200 requests for a cold key must cause ONE database read.
func TestResolverCoalescesConcurrentMisses(t *testing.T) {
	src := &fakeSource{data: map[string]link.Target{"hot": {URL: "https://example.com"}}, delay: 100 * time.Millisecond}
	r := NewResolver(NewLRU(100, nil), src, Options{})
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.Resolve(context.Background(), "hot"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("200 concurrent misses caused %d database reads", n)
	}
	if r.Stats().Coalesced < 100 {
		t.Fatalf("expected most requests to be coalesced, stats %+v", r.Stats())
	}
}

// One caller giving up must not fail the callers that share its flight.
func TestResolverCancelledCallerDoesNotFailOthers(t *testing.T) {
	src := &fakeSource{data: map[string]link.Target{"x": {URL: "https://example.com"}}, delay: 150 * time.Millisecond}
	r := NewResolver(NewLRU(100, nil), src, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() { close(started); _, _ = r.Resolve(ctx, "x") }()
	<-started
	time.Sleep(20 * time.Millisecond)
	cancel()
	if _, err := r.Resolve(context.Background(), "x"); err != nil {
		t.Fatalf("second caller failed: %v", err)
	}
}

type brokenCache struct{ None }

func (brokenCache) Get(context.Context, string) (Entry, bool, error) {
	return Entry{}, false, errors.New("down")
}
func (brokenCache) Set(context.Context, string, Entry, time.Duration) error {
	return errors.New("down")
}

func TestResolverSurvivesCacheOutage(t *testing.T) {
	src := &fakeSource{data: map[string]link.Target{"a": {URL: "https://example.com"}}}
	r := NewResolver(brokenCache{}, src, Options{})
	for i := 0; i < 3; i++ {
		if tg, err := r.Resolve(context.Background(), "a"); err != nil || tg.URL == "" {
			t.Fatalf("outage must not fail requests: %v", err)
		}
	}
	if r.Stats().CacheErrors == 0 {
		t.Fatal("errors should be counted")
	}
}

func TestResolverSourceErrorIsNotCached(t *testing.T) {
	src := &fakeSource{data: map[string]link.Target{"a": {URL: "https://example.com"}}, failed: errors.New("db down")}
	r := NewResolver(NewLRU(100, nil), src, Options{})
	if _, err := r.Resolve(context.Background(), "a"); err == nil {
		t.Fatal("want error")
	}
	src.mu.Lock()
	src.failed = nil
	src.mu.Unlock()
	if _, err := r.Resolve(context.Background(), "a"); err != nil {
		t.Fatalf("a transient failure was cached: %v", err)
	}
}

func TestInvalidateRemovesStaleNegativeEntry(t *testing.T) {
	src := &fakeSource{data: map[string]link.Target{}}
	r := NewResolver(NewLRU(100, nil), src, Options{})
	ctx := context.Background()
	if _, err := r.Resolve(ctx, "new"); !errors.Is(err, link.ErrNotFound) {
		t.Fatal(err)
	}
	src.mu.Lock()
	src.data["new"] = link.Target{URL: "https://example.com"}
	src.mu.Unlock()
	if _, err := r.Resolve(ctx, "new"); !errors.Is(err, link.ErrNotFound) {
		t.Fatal("setup: the negative entry should still be cached")
	}
	r.Invalidate(ctx, "new")
	if _, err := r.Resolve(ctx, "new"); err != nil {
		t.Fatalf("after invalidate: %v", err)
	}
}

// firstGetMisses reports a miss on its first lookup of each key even though the value is present, which is what a
// late caller sees when it looked just before the previous flight stored the value.
type firstGetMisses struct {
	Cache
	mu   sync.Mutex
	seen map[string]bool
}

func (f *firstGetMisses) Get(ctx context.Context, k string) (Entry, bool, error) {
	f.mu.Lock()
	first := !f.seen[k]
	f.seen[k] = true
	f.mu.Unlock()
	if first {
		return Entry{}, false, nil
	}
	return f.Cache.Get(ctx, k)
}

// A caller that already missed must not cause a database read when the value was cached meanwhile.
func TestResolverRechecksCacheInsideTheFlight(t *testing.T) {
	src := &fakeSource{data: map[string]link.Target{"k": {URL: "https://example.com"}}}
	inner := NewLRU(100, nil)
	_ = inner.Set(context.Background(), "k", Entry{URL: "https://example.com"}, time.Minute)
	r := NewResolver(&firstGetMisses{Cache: inner, seen: map[string]bool{}}, src, Options{})
	if _, err := r.Resolve(context.Background(), "k"); err != nil || src.calls.Load() != 0 {
		t.Fatalf("calls=%d err=%v", src.calls.Load(), err)
	}
}
