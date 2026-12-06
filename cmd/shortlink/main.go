// Command shortlink runs the URL shortener.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/thiagoCardoso13/shortlink/internal/cache"
	"github.com/thiagoCardoso13/shortlink/internal/clicks"
	"github.com/thiagoCardoso13/shortlink/internal/config"
	"github.com/thiagoCardoso13/shortlink/internal/limit"
	"github.com/thiagoCardoso13/shortlink/internal/server"
	"github.com/thiagoCardoso13/shortlink/internal/store"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.FromOS()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		return err
	}
	defer st.Close()

	var rdb redis.UniversalClient
	if cfg.RedisURL != "" {
		opt, err := redis.ParseURL(cfg.RedisURL)
		if err != nil {
			return errors.New("REDIS_URL is not a valid redis URL")
		}
		// The cache must fail fast: a slow Redis is worse than no Redis on a path that has a database to fall back on.
		opt.DialTimeout, opt.ReadTimeout, opt.WriteTimeout = 500*time.Millisecond, 300*time.Millisecond, 300*time.Millisecond
		opt.MaxRetries = 1
		rdb = redis.NewClient(opt)
		defer rdb.Close()
	}

	var c cache.Cache
	switch cfg.Cache {
	case "redis":
		c = cache.NewRedis(rdb)
	case "lru":
		c = cache.NewLRU(cfg.LRUSize, nil)
	default:
		c = cache.None{}
	}
	resolver := cache.NewResolver(c, st, cache.Options{TTL: cfg.CacheTTL, NegativeTTL: cfg.NegativeTTL})
	counter := clicks.New(st, cfg.ClickFlush)

	scfg := server.Config{BaseURL: cfg.BaseURL, TrustedHops: cfg.TrustedHops}
	if cfg.RateLimit {
		create := limit.Rate{PerSecond: cfg.CreatePerMin / 60, Burst: cfg.CreateBurst}
		read := limit.Rate{PerSecond: cfg.ReadPerSec, Burst: cfg.ReadBurst}
		if rdb != nil {
			scfg.CreateLimit = limit.NewRedis(rdb, "create", create)
			scfg.ReadLimit = limit.NewRedis(rdb, "read", read)
		} else {
			scfg.CreateLimit = limit.NewMemory(create, nil)
			scfg.ReadLimit = limit.NewMemory(read, nil)
		}
	}

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.New(scfg, st, resolver, counter).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	go purgeLoop(ctx, st, cfg.PurgeAfter)

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("listening", "addr", cfg.Addr, "cache", resolver.CacheName(), "rate_limit", cfg.RateLimit, "redis", rdb != nil)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownGrace)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		slog.Warn("shutdown", "err", err)
	}
	counter.Close(sctx) // after the server drains: the last redirects are counted too
	return nil
}

// purgeLoop deletes links that expired more than `after` ago. Expired links answer 410 for that long, then 404.
func purgeLoop(ctx context.Context, st *store.Store, after time.Duration) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := st.PurgeExpired(ctx, time.Now().Add(-after))
			if err != nil {
				slog.Warn("purge failed", "err", err)
			} else if n > 0 {
				slog.Info("purged expired links", "count", n)
			}
		}
	}
}
