// Package config reads the service configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr          string
	DatabaseURL   string
	RedisURL      string
	Cache         string // none | lru | redis
	BaseURL       string
	TrustedHops   int
	RateLimit     bool
	CreatePerMin  float64
	CreateBurst   int
	ReadPerSec    float64
	ReadBurst     int
	LRUSize       int
	CacheTTL      time.Duration
	NegativeTTL   time.Duration
	ClickFlush    time.Duration
	PurgeAfter    time.Duration
	DBMaxConns    int32
	ShutdownGrace time.Duration
}

// Load reads and validates the environment. Every setting has a default that works for local development except
// DATABASE_URL.
func Load(env func(string) string) (Config, error) {
	var errs []string
	str := func(k, def string) string {
		if v := env(k); v != "" {
			return v
		}
		return def
	}
	num := func(k string, def float64) float64 {
		v := env(k)
		if v == "" {
			return def
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f < 0 {
			errs = append(errs, fmt.Sprintf("%s must be a non-negative number, got %q", k, v))
			return def
		}
		return f
	}
	dur := func(k string, def time.Duration) time.Duration {
		v := env(k)
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Sprintf("%s must be a positive duration like 30s, got %q", k, v))
			return def
		}
		return d
	}

	c := Config{
		Addr:          str("ADDR", ":8080"),
		DatabaseURL:   env("DATABASE_URL"),
		RedisURL:      env("REDIS_URL"),
		BaseURL:       str("BASE_URL", "http://localhost:8080"),
		TrustedHops:   int(num("TRUSTED_PROXY_HOPS", 0)),
		RateLimit:     !strings.EqualFold(env("RATE_LIMIT"), "off"),
		CreatePerMin:  num("RATE_CREATE_PER_MIN", 10),
		CreateBurst:   int(num("RATE_CREATE_BURST", 10)),
		ReadPerSec:    num("RATE_READ_PER_SEC", 30),
		ReadBurst:     int(num("RATE_READ_BURST", 90)),
		LRUSize:       int(num("LRU_SIZE", 100_000)),
		CacheTTL:      dur("CACHE_TTL", time.Hour),
		NegativeTTL:   dur("NEGATIVE_TTL", 30*time.Second),
		ClickFlush:    dur("CLICK_FLUSH", time.Second),
		PurgeAfter:    dur("PURGE_AFTER", 7*24*time.Hour),
		DBMaxConns:    int32(num("DB_MAX_CONNS", 20)),
		ShutdownGrace: dur("SHUTDOWN_GRACE", 10*time.Second),
	}
	// CACHE defaults to the best backend that is configured.
	switch strings.ToLower(env("CACHE")) {
	case "":
		c.Cache = "lru"
		if c.RedisURL != "" {
			c.Cache = "redis"
		}
	case "none", "lru", "redis":
		c.Cache = strings.ToLower(env("CACHE"))
	default:
		errs = append(errs, fmt.Sprintf("CACHE must be none, lru or redis, got %q", env("CACHE")))
	}
	if c.DatabaseURL == "" {
		errs = append(errs, "DATABASE_URL is required")
	}
	if c.Cache == "redis" && c.RedisURL == "" {
		errs = append(errs, "CACHE=redis needs REDIS_URL")
	}
	if c.RateLimit && (c.CreatePerMin == 0 || c.ReadPerSec == 0 || c.CreateBurst < 1 || c.ReadBurst < 1) {
		errs = append(errs, "rate limits and bursts must be above zero (or set RATE_LIMIT=off)")
	}
	if len(errs) > 0 {
		return c, fmt.Errorf("invalid configuration:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return c, nil
}

// FromOS is Load over the real environment.
func FromOS() (Config, error) { return Load(os.Getenv) }
