package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thiagoCardoso13/shortlink/internal/link"
)

// These tests need a real PostgreSQL: set TEST_DATABASE_URL (the compose file exposes one). Each test uses its own
// codes, so they can share a database.
func open(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	s, err := Open(context.Background(), dsn, 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func hash(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

func TestCreateResolveGetDelete(t *testing.T) {
	s, ctx := open(t), context.Background()
	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	l := link.Link{Code: "t-crud-1", URL: "https://example.com/a", CreatedAt: time.Now().UTC(), ExpiresAt: &exp}
	if err := s.Create(ctx, l, hash("tok")); err != nil {
		t.Fatal(err)
	}
	tg, err := s.Resolve(ctx, l.Code)
	if err != nil || tg.URL != l.URL || tg.ExpiresAt == nil || !tg.ExpiresAt.Equal(exp) {
		t.Fatalf("resolve: %+v %v", tg, err)
	}
	got, err := s.Get(ctx, l.Code)
	if err != nil || got.Clicks != 0 || got.URL != l.URL {
		t.Fatalf("get: %+v %v", got, err)
	}
	if err := s.Delete(ctx, l.Code, hash("wrong")); !errors.Is(err, link.ErrForbidden) {
		t.Fatalf("wrong token: %v", err)
	}
	if _, err := s.Resolve(ctx, l.Code); err != nil {
		t.Fatalf("link must survive a wrong token: %v", err)
	}
	if err := s.Delete(ctx, l.Code, hash("tok")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(ctx, l.Code); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	if err := s.Delete(ctx, l.Code, hash("tok")); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestCreateDuplicateCode(t *testing.T) {
	s, ctx := open(t), context.Background()
	l := link.Link{Code: "t-dup-1", URL: "https://example.com", CreatedAt: time.Now().UTC()}
	_ = s.Delete(ctx, l.Code, hash("t"))
	if err := s.Create(ctx, l, hash("t")); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, l, hash("t")); !errors.Is(err, link.ErrCodeTaken) {
		t.Fatalf("want ErrCodeTaken, got %v", err)
	}
}

// Many writers racing for the same alias: the unique index must let exactly one through.
func TestConcurrentCreateSameCode(t *testing.T) {
	s, ctx := open(t), context.Background()
	_ = s.Delete(ctx, "t-race-1", hash("t"))
	var ok, taken atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.Create(ctx, link.Link{Code: "t-race-1", URL: "https://example.com", CreatedAt: time.Now()}, hash("t"))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, link.ErrCodeTaken):
				taken.Add(1)
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || taken.Load() != 19 {
		t.Fatalf("ok=%d taken=%d", ok.Load(), taken.Load())
	}
}

func TestAddClicksBatch(t *testing.T) {
	s, ctx := open(t), context.Background()
	for _, c := range []string{"t-clk-a", "t-clk-b"} {
		_ = s.Delete(ctx, c, hash("t"))
		if err := s.Create(ctx, link.Link{Code: c, URL: "https://example.com", CreatedAt: time.Now()}, hash("t")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddClicks(ctx, map[string]int64{"t-clk-a": 5, "t-clk-b": 2, "t-missing": 9}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddClicks(ctx, map[string]int64{"t-clk-a": 3}); err != nil {
		t.Fatal(err)
	}
	a, _ := s.Get(ctx, "t-clk-a")
	b, _ := s.Get(ctx, "t-clk-b")
	if a.Clicks != 8 || b.Clicks != 2 {
		t.Fatalf("clicks a=%d b=%d", a.Clicks, b.Clicks)
	}
}

func TestPurgeExpired(t *testing.T) {
	s, ctx := open(t), context.Background()
	past, future := time.Now().Add(-48*time.Hour), time.Now().Add(48*time.Hour)
	for code, exp := range map[string]*time.Time{"t-purge-old": &past, "t-purge-new": &future, "t-purge-none": nil} {
		_ = s.Delete(ctx, code, hash("t"))
		if err := s.Create(ctx, link.Link{Code: code, URL: "https://example.com", CreatedAt: time.Now(), ExpiresAt: exp}, hash("t")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.PurgeExpired(ctx, time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(ctx, "t-purge-old"); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("old should be gone: %v", err)
	}
	for _, c := range []string{"t-purge-new", "t-purge-none"} {
		if _, err := s.Resolve(ctx, c); err != nil {
			t.Fatalf("%s must stay: %v", c, err)
		}
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	s := open(t)
	if err := s.migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
}
