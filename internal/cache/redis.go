package cache

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis is the shared cache. Values are tiny text records, not JSON: this is the hottest path of the service.
//
//	"M"                        the code does not exist
//	"U" <unix ms or 0> "|" url a live target, with its expiry
type Redis struct {
	rdb    redis.UniversalClient
	prefix string
}

func NewRedis(rdb redis.UniversalClient) *Redis { return &Redis{rdb: rdb, prefix: "sl:"} }

func (r *Redis) Name() string { return "redis" }

func (r *Redis) Get(ctx context.Context, code string) (Entry, bool, error) {
	s, err := r.rdb.Get(ctx, r.prefix+code).Result()
	if errors.Is(err, redis.Nil) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, err
	}
	e, err := decode(s)
	if err != nil {
		// A corrupt value is a miss, not an outage: the database will overwrite it.
		return Entry{}, false, nil
	}
	return e, true, nil
}

func (r *Redis) Set(ctx context.Context, code string, e Entry, ttl time.Duration) error {
	return r.rdb.Set(ctx, r.prefix+code, encode(e), ttl).Err()
}

func (r *Redis) Delete(ctx context.Context, code string) error {
	return r.rdb.Del(ctx, r.prefix+code).Err()
}

func encode(e Entry) string {
	if e.Missing {
		return "M"
	}
	var ms int64
	if e.ExpiresAt != nil {
		ms = e.ExpiresAt.UnixMilli()
	}
	return "U" + strconv.FormatInt(ms, 10) + "|" + e.URL
}

func decode(s string) (Entry, error) {
	if s == "M" {
		return Entry{Missing: true}, nil
	}
	if !strings.HasPrefix(s, "U") {
		return Entry{}, fmt.Errorf("unknown record %q", s)
	}
	msStr, url, ok := strings.Cut(s[1:], "|")
	if !ok || url == "" {
		return Entry{}, fmt.Errorf("malformed record")
	}
	ms, err := strconv.ParseInt(msStr, 10, 64)
	if err != nil {
		return Entry{}, err
	}
	e := Entry{URL: url}
	if ms != 0 {
		t := time.UnixMilli(ms).UTC()
		e.ExpiresAt = &t
	}
	return e, nil
}
