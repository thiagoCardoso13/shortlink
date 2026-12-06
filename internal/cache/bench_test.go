package cache

import (
	"context"
	"strconv"
	"testing"
	"time"
)

// The in-process cache under parallel readers: this is the cost the redirect path pays on a hit.
func BenchmarkLRUGetParallel(b *testing.B) {
	ctx := context.Background()
	l := NewLRU(100_000, nil)
	keys := make([]string, 10_000)
	for i := range keys {
		keys[i] = "code" + strconv.Itoa(i)
		_ = l.Set(ctx, keys[i], Entry{URL: "https://example.com/" + keys[i]}, time.Hour)
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			_, _, _ = l.Get(ctx, keys[i%len(keys)])
			i++
		}
	})
}

func BenchmarkRecordEncodeDecode(b *testing.B) {
	e := Entry{URL: "https://example.com/some/long/path?with=query&and=more"}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := decode(encode(e)); err != nil {
			b.Fatal(err)
		}
	}
}
