// Package limit implements per-client token-bucket rate limiting with two backends: in-process, and Redis (so
// several instances share one budget).
package limit

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Rate is "Per second, with bursts up to Burst".
type Rate struct {
	PerSecond float64
	Burst     int
}

// Decision is the outcome of one Allow call.
type Decision struct {
	Allowed    bool
	Remaining  int
	RetryAfter time.Duration
}

// Limiter decides whether a client may proceed. An error means "could not decide": callers fail open.
type Limiter interface {
	Allow(ctx context.Context, key string) (Decision, error)
}

// Memory is a token bucket per key held in this process.
type Memory struct {
	rate Rate
	now  func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
	swept   time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

func NewMemory(r Rate, now func() time.Time) *Memory {
	if now == nil {
		now = time.Now
	}
	return &Memory{rate: r, now: now, buckets: map[string]*bucket{}}
}

func (m *Memory) Allow(_ context.Context, key string) (Decision, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep(now)
	b, ok := m.buckets[key]
	if !ok {
		b = &bucket{tokens: float64(m.rate.Burst), last: now}
		m.buckets[key] = b
	}
	if dt := now.Sub(b.last).Seconds(); dt > 0 {
		b.tokens = math.Min(float64(m.rate.Burst), b.tokens+dt*m.rate.PerSecond)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return Decision{Allowed: true, Remaining: int(b.tokens)}, nil
	}
	wait := time.Duration((1 - b.tokens) / m.rate.PerSecond * float64(time.Second))
	return Decision{RetryAfter: wait}, nil
}

// sweep drops buckets that have been idle long enough to be full again: they carry no information. Without
// this the map would grow with every client ever seen.
func (m *Memory) sweep(now time.Time) {
	idle := time.Duration(float64(m.rate.Burst)/m.rate.PerSecond*float64(time.Second)) + time.Second
	if now.Sub(m.swept) < idle {
		return
	}
	m.swept = now
	for k, b := range m.buckets {
		if now.Sub(b.last) > idle {
			delete(m.buckets, k)
		}
	}
}

// Size is the number of tracked clients, for tests.
func (m *Memory) Size() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.buckets)
}

// Redis keeps the bucket in Redis and updates it with one Lua script, so the read-refill-spend sequence is atomic
// even with many instances. The clock is Redis's own (TIME), so instances with skewed clocks agree.
type Redis struct {
	rdb    redis.UniversalClient
	rate   Rate
	prefix string
}

func NewRedis(rdb redis.UniversalClient, prefix string, r Rate) *Redis {
	return &Redis{rdb: rdb, rate: r, prefix: "rl:" + prefix + ":"}
}

var tokenBucket = redis.NewScript(`
local rate  = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local t = redis.call('TIME')
local now = t[1] * 1000 + math.floor(t[2] / 1000)
local data = redis.call('HMGET', KEYS[1], 'tokens', 'ts')
local tokens = tonumber(data[1])
local ts = tonumber(data[2])
if tokens == nil then
  tokens = burst
  ts = now
end
local delta = math.max(0, now - ts)
tokens = math.min(burst, tokens + delta * rate / 1000)
local allowed = 0
local retry = 0
if tokens >= 1 then
  tokens = tokens - 1
  allowed = 1
else
  retry = math.ceil((1 - tokens) * 1000 / rate)
end
redis.call('HSET', KEYS[1], 'tokens', tostring(tokens), 'ts', now)
redis.call('PEXPIRE', KEYS[1], math.ceil(burst * 1000 / rate) + 1000)
return {allowed, math.floor(tokens), retry}
`)

func (r *Redis) Allow(ctx context.Context, key string) (Decision, error) {
	res, err := tokenBucket.Run(ctx, r.rdb, []string{r.prefix + key}, r.rate.PerSecond, r.rate.Burst).Int64Slice()
	if err != nil {
		return Decision{}, err
	}
	return Decision{
		Allowed:    res[0] == 1,
		Remaining:  int(res[1]),
		RetryAfter: time.Duration(res[2]) * time.Millisecond,
	}, nil
}

// Unlimited allows everything. The benchmarks use it so the limiter is not part of what they measure.
type Unlimited struct{}

func (Unlimited) Allow(context.Context, string) (Decision, error) {
	return Decision{Allowed: true, Remaining: math.MaxInt32}, nil
}
