package limit

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type clock struct{ t time.Time }

func (c *clock) Now() time.Time          { return c.t }
func (c *clock) Advance(d time.Duration) { c.t = c.t.Add(d) }

func allow(t *testing.T, l Limiter, key string) Decision {
	t.Helper()
	d, err := l.Allow(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestMemoryBurstThenRefill(t *testing.T) {
	ck := &clock{t: time.Unix(1_800_000_000, 0)}
	l := NewMemory(Rate{PerSecond: 2, Burst: 3}, ck.Now)
	for i := 0; i < 3; i++ {
		if !allow(t, l, "a").Allowed {
			t.Fatalf("request %d of the burst refused", i)
		}
	}
	d := allow(t, l, "a")
	if d.Allowed {
		t.Fatal("4th request must be refused")
	}
	if d.RetryAfter < 400*time.Millisecond || d.RetryAfter > 600*time.Millisecond {
		t.Fatalf("retry after %v, want about 500ms", d.RetryAfter)
	}
	ck.Advance(500 * time.Millisecond) // one token back
	if !allow(t, l, "a").Allowed {
		t.Fatal("refill not applied")
	}
	if allow(t, l, "a").Allowed {
		t.Fatal("only one token should have been refilled")
	}
}

func TestMemoryKeysAreIndependent(t *testing.T) {
	ck := &clock{t: time.Unix(1_800_000_000, 0)}
	l := NewMemory(Rate{PerSecond: 1, Burst: 1}, ck.Now)
	if !allow(t, l, "a").Allowed || allow(t, l, "a").Allowed {
		t.Fatal("a: burst of one")
	}
	if !allow(t, l, "b").Allowed {
		t.Fatal("b must not share a's budget")
	}
}

func TestMemoryNeverExceedsBurst(t *testing.T) {
	ck := &clock{t: time.Unix(1_800_000_000, 0)}
	l := NewMemory(Rate{PerSecond: 10, Burst: 5}, ck.Now)
	allow(t, l, "a")
	ck.Advance(time.Hour)
	n := 0
	for allow(t, l, "a").Allowed {
		n++
		if n > 10 {
			t.Fatal("tokens accumulated past the burst")
		}
	}
	if n != 5 {
		t.Fatalf("after a long idle the burst is %d, want 5", n)
	}
}

func TestMemorySweepsIdleClients(t *testing.T) {
	ck := &clock{t: time.Unix(1_800_000_000, 0)}
	l := NewMemory(Rate{PerSecond: 1, Burst: 2}, ck.Now)
	for i := 0; i < 1000; i++ {
		allow(t, l, string(rune('a'+i%26))+time.Duration(i).String())
	}
	ck.Advance(time.Minute)
	allow(t, l, "fresh")
	if n := l.Size(); n > 2 {
		t.Fatalf("%d buckets kept after everyone went idle", n)
	}
}

func TestMemoryConcurrentNeverOverspends(t *testing.T) {
	ck := &clock{t: time.Unix(1_800_000_000, 0)} // frozen: no refill
	l := NewMemory(Rate{PerSecond: 1, Burst: 50}, ck.Now)
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 500; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if d, _ := l.Allow(context.Background(), "k"); d.Allowed {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 50 {
		t.Fatalf("%d allowed, want exactly 50", ok.Load())
	}
}

func TestRedisBurstRefillAndAtomicity(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	l := NewRedis(rdb, "t", Rate{PerSecond: 2, Burst: 3})
	base := time.Unix(1_800_000_000, 0)
	mr.SetTime(base)
	for i := 0; i < 3; i++ {
		if !allow(t, l, "ip").Allowed {
			t.Fatalf("request %d of the burst refused", i)
		}
	}
	d := allow(t, l, "ip")
	if d.Allowed || d.RetryAfter <= 0 {
		t.Fatalf("4th request: %+v", d)
	}
	mr.SetTime(base.Add(500 * time.Millisecond))
	if !allow(t, l, "ip").Allowed {
		t.Fatal("refill not applied")
	}
	if allow(t, l, "ip").Allowed {
		t.Fatal("only one token should be back")
	}
	if !allow(t, l, "other").Allowed {
		t.Fatal("keys must be independent")
	}
}

func TestRedisSharedBetweenInstances(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.SetTime(time.Unix(1_800_000_000, 0))
	a := NewRedis(redis.NewClient(&redis.Options{Addr: mr.Addr()}), "t", Rate{PerSecond: 1, Burst: 4})
	b := NewRedis(redis.NewClient(&redis.Options{Addr: mr.Addr()}), "t", Rate{PerSecond: 1, Burst: 4})
	n := 0
	for i := 0; i < 8; i++ {
		l := Limiter(a)
		if i%2 == 1 {
			l = b
		}
		if allow(t, l, "ip").Allowed {
			n++
		}
	}
	if n != 4 {
		t.Fatalf("two instances allowed %d requests in total, want the shared budget of 4", n)
	}
}

func TestRedisErrorIsReported(t *testing.T) {
	mr := miniredis.RunT(t)
	l := NewRedis(redis.NewClient(&redis.Options{Addr: mr.Addr()}), "t", Rate{PerSecond: 1, Burst: 1})
	mr.Close()
	if _, err := l.Allow(context.Background(), "x"); err == nil {
		t.Fatal("want an error when Redis is down")
	}
}
