package limit

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func BenchmarkMemoryAllowParallel(b *testing.B) {
	l := NewMemory(Rate{PerSecond: 1e9, Burst: 1 << 30}, nil)
	ctx := context.Background()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = l.Allow(ctx, "203.0.113.7")
		}
	})
}

// Against miniredis this measures the Go side and the script call, not a real Redis: use it to compare changes, not
// as a latency figure.
func BenchmarkRedisAllowMiniredis(b *testing.B) {
	mr := miniredis.RunT(b)
	l := NewRedis(redis.NewClient(&redis.Options{Addr: mr.Addr()}), "b", Rate{PerSecond: 1e9, Burst: 1 << 30})
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := l.Allow(ctx, "203.0.113.7"); err != nil {
			b.Fatal(err)
		}
	}
}
