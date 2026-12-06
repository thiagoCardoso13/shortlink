// Package cache holds the redirect cache: three interchangeable backends (none, in-process LRU, Redis) and a
// Resolver that adds the behaviour that matters under load: negative caching and request coalescing.
package cache

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/thiagoCardoso13/shortlink/internal/link"
)

// Entry is what is cached for a code: a target, or the fact that the code does not exist.
type Entry struct {
	URL       string
	ExpiresAt *time.Time
	Missing   bool
}

// Cache is a key-value store with per-entry TTL. Errors mean "unavailable", never "absent".
type Cache interface {
	Get(ctx context.Context, code string) (Entry, bool, error)
	Set(ctx context.Context, code string, e Entry, ttl time.Duration) error
	Delete(ctx context.Context, code string) error
	Name() string
}

// Source is the system of record the cache sits in front of.
type Source interface {
	Resolve(ctx context.Context, code string) (link.Target, error)
}

// None is the cache that never hits. It is the baseline of the benchmarks.
type None struct{}

func (None) Get(context.Context, string) (Entry, bool, error)        { return Entry{}, false, nil }
func (None) Set(context.Context, string, Entry, time.Duration) error { return nil }
func (None) Delete(context.Context, string) error                    { return nil }
func (None) Name() string                                            { return "none" }

// Options tune the Resolver.
type Options struct {
	TTL         time.Duration // how long a found link stays cached (capped by its expiry)
	NegativeTTL time.Duration // how long "not found" stays cached
	LoadTimeout time.Duration // budget for the database read behind a miss
	Now         func() time.Time
}

// Resolver is cache-aside with two protections:
//   - singleflight: when a hot key is cold, N concurrent requests cause one database read, not N;
//   - negative caching: a scanner hammering random codes costs the database once per code per NegativeTTL.
//
// A cache that is down never fails a request: errors are logged and the database answers.
type Resolver struct {
	cache Cache
	src   Source
	group singleflight.Group
	opt   Options
	stats Stats
}

func NewResolver(c Cache, src Source, opt Options) *Resolver {
	if opt.TTL <= 0 {
		opt.TTL = time.Hour
	}
	if opt.NegativeTTL <= 0 {
		opt.NegativeTTL = 30 * time.Second
	}
	if opt.LoadTimeout <= 0 {
		opt.LoadTimeout = 3 * time.Second
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	return &Resolver{cache: c, src: src, opt: opt}
}

// Resolve returns the target for a code, link.ErrNotFound or link.ErrExpired.
func (r *Resolver) Resolve(ctx context.Context, code string) (link.Target, error) {
	if e, ok, err := r.cache.Get(ctx, code); err != nil {
		r.stats.cacheErrors.Add(1)
		slog.Warn("cache get failed, falling back to the database", "cache", r.cache.Name(), "err", err)
	} else if ok {
		r.stats.hits.Add(1)
		return r.fromEntry(e)
	}
	r.stats.misses.Add(1)

	v, err, shared := r.group.Do(code, func() (any, error) {
		// A detached context: the first caller going away must not fail everyone waiting on the same flight.
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.opt.LoadTimeout)
		defer cancel()
		// Re-check inside the flight. A caller that missed just before the previous flight finished would
		// otherwise start a second one for a value that is now cached (found by the integration test: 300
		// concurrent redirects of one cold link caused 2 database reads, not 1).
		if e, ok, err := r.cache.Get(lctx, code); err == nil && ok {
			if e.Missing {
				return link.Target{}, link.ErrNotFound
			}
			return link.Target{URL: e.URL, ExpiresAt: e.ExpiresAt}, nil
		}
		r.stats.loads.Add(1)
		t, err := r.src.Resolve(lctx, code)
		switch {
		case errors.Is(err, link.ErrNotFound):
			r.store(lctx, code, Entry{Missing: true}, r.opt.NegativeTTL)
		case err != nil:
			return nil, err
		default:
			r.store(lctx, code, Entry{URL: t.URL, ExpiresAt: t.ExpiresAt}, r.ttlFor(t))
		}
		return t, err
	})
	if shared {
		r.stats.coalesced.Add(1)
	}
	t, _ := v.(link.Target)
	if err != nil {
		return link.Target{}, err
	}
	if t.Expired(r.opt.Now()) {
		return link.Target{}, link.ErrExpired
	}
	return t, nil
}

// Invalidate drops a code, used after create and delete so a stale answer cannot outlive the change.
func (r *Resolver) Invalidate(ctx context.Context, code string) {
	if err := r.cache.Delete(ctx, code); err != nil {
		r.stats.cacheErrors.Add(1)
		slog.Warn("cache delete failed", "cache", r.cache.Name(), "err", err)
	}
}

func (r *Resolver) fromEntry(e Entry) (link.Target, error) {
	if e.Missing {
		return link.Target{}, link.ErrNotFound
	}
	t := link.Target{URL: e.URL, ExpiresAt: e.ExpiresAt}
	if t.Expired(r.opt.Now()) {
		return link.Target{}, link.ErrExpired
	}
	return t, nil
}

// ttlFor never keeps an entry past the moment the link expires, but keeps an expired link briefly so repeated
// requests for it do not reach the database.
func (r *Resolver) ttlFor(t link.Target) time.Duration {
	if t.ExpiresAt == nil {
		return r.opt.TTL
	}
	left := t.ExpiresAt.Sub(r.opt.Now())
	if left <= 0 {
		return r.opt.NegativeTTL
	}
	return min(left, r.opt.TTL)
}

func (r *Resolver) store(ctx context.Context, code string, e Entry, ttl time.Duration) {
	if err := r.cache.Set(ctx, code, e, ttl); err != nil {
		r.stats.cacheErrors.Add(1)
		slog.Warn("cache set failed", "cache", r.cache.Name(), "err", err)
	}
}

// Stats returns a snapshot of the counters.
func (r *Resolver) Stats() StatsSnapshot { return r.stats.snapshot() }

// CacheName reports which backend is active.
func (r *Resolver) CacheName() string { return r.cache.Name() }
