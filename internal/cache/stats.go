package cache

import "sync/atomic"

// Stats are cheap atomic counters, exposed on /healthz so a benchmark can prove what the cache did.
type Stats struct {
	hits, misses, loads, coalesced, cacheErrors atomic.Int64
}

type StatsSnapshot struct {
	Hits        int64 `json:"hits"`
	Misses      int64 `json:"misses"`
	DBLoads     int64 `json:"db_loads"`
	Coalesced   int64 `json:"coalesced"`
	CacheErrors int64 `json:"cache_errors"`
}

func (s *Stats) snapshot() StatsSnapshot {
	return StatsSnapshot{s.hits.Load(), s.misses.Load(), s.loads.Load(), s.coalesced.Load(), s.cacheErrors.Load()}
}
