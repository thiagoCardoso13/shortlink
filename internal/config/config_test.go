package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDefaults(t *testing.T) {
	c, err := Load(env(map[string]string{"DATABASE_URL": "postgres://x"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.Cache != "lru" || !c.RateLimit || c.CacheTTL != time.Hour || c.CreatePerMin != 10 {
		t.Fatalf("%+v", c)
	}
}

func TestRedisURLSelectsRedis(t *testing.T) {
	c, _ := Load(env(map[string]string{"DATABASE_URL": "x", "REDIS_URL": "redis://r"}))
	if c.Cache != "redis" {
		t.Fatal(c.Cache)
	}
	c, _ = Load(env(map[string]string{"DATABASE_URL": "x", "REDIS_URL": "redis://r", "CACHE": "none"}))
	if c.Cache != "none" {
		t.Fatal("explicit CACHE must win")
	}
}

func TestRateLimitOff(t *testing.T) {
	c, err := Load(env(map[string]string{"DATABASE_URL": "x", "RATE_LIMIT": "off"}))
	if err != nil || c.RateLimit {
		t.Fatalf("%v %+v", err, c)
	}
}

func TestErrorsAreAllReported(t *testing.T) {
	_, err := Load(env(map[string]string{"CACHE": "memcached", "CACHE_TTL": "soon", "RATE_READ_PER_SEC": "-1"}))
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"DATABASE_URL is required", "CACHE must be", "CACHE_TTL", "RATE_READ_PER_SEC"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
	if _, err := Load(env(map[string]string{"DATABASE_URL": "x", "CACHE": "redis"})); err == nil || !strings.Contains(err.Error(), "REDIS_URL") {
		t.Fatalf("CACHE=redis without a URL: %v", err)
	}
}
