# Shortlink: plan

A URL shortener in Go with a Redis cache, rate limiting and **published benchmarks**. First Go project in the
portfolio; the point is a small service whose performance claims can be reproduced.

## Problem worth solving

A shortener is trivial to write and easy to get wrong: collisions, hot keys, cache stampedes, writes on the redirect
path, abuse of the create endpoint. The interesting part is the redirect path (read-heavy, skewed popularity) and
being able to say how much the cache actually buys, with numbers anyone can rerun.

## Scope

- `POST /api/links` create (random 7-char base62 code or a custom alias, optional expiry), returns a delete token.
- `GET /{code}` redirect (302), 404 for unknown, 410 for expired.
- `GET /api/links/{code}` metadata and click count; `DELETE /api/links/{code}` with the delete token.
- Rate limiting per client IP, separate budgets for create and redirect. Redis-backed (atomic Lua token bucket)
  when Redis is configured, in-process otherwise.
- Click counting off the hot path: buffered, batched flush to PostgreSQL.
- Tiny web page to try it.
- Benchmarks: a load generator (`cmd/bench`) with a Zipf key distribution, three cache modes (none, in-process LRU,
  Redis), published results and a one-command rerun.

Out of scope: user accounts, custom domains, analytics dashboards, QR codes.

## Design

- Standard library `net/http` (Go 1.22+ method patterns), `pgx` for PostgreSQL, `go-redis`, `singleflight`.
- Ports and adapters kept small: `Store` (Postgres), `Cache` (none / LRU / Redis), `Limiter` (memory / Redis).
- Cache-aside with negative caching (404s), TTL capped by the link expiry, and `singleflight` so a cold hot key
  hits PostgreSQL once, not once per concurrent request.
- Codes: `crypto/rand`, 7 chars of base62 (3.5e12 values), unique index, retry on collision. Reserved words
  (`api`, `healthz`, ...) are not valid aliases.
- URL validation: http/https only, host required, max length, no credentials in the URL, refuses links that point
  at the service itself (redirect loops).
- Delete token: random, only its SHA-256 is stored.
- Graceful shutdown flushes pending clicks.

## Datasets and measurement

- 10,000 links, Zipf popularity (s = 1.1) so a few links take most traffic, like real shorteners.
- Redirect throughput and latency percentiles at fixed concurrency, 3 cache modes, warm-up excluded, several runs,
  median reported with the spread.
- Everything on one laptop under Docker, so absolute numbers are a lower bound and the **ratio** between modes is
  what matters. Stated in the README.

## Milestones

1. Module, domain (codes, URL validation), tests.
2. PostgreSQL store + migration, integration tests.
3. HTTP API, handlers, tests with a fake store.
4. Cache layer (LRU, Redis, singleflight, negative cache), tests (miniredis).
5. Rate limiter (memory, Redis Lua), tests.
6. Click batching, graceful shutdown.
7. Dockerfile, compose (app, postgres, redis), CI (vet, tests with Postgres service, race detector).
8. Bench tool + results + README with GIF.
9. Deploy (Render + Neon), portfolio card, LinkedIn entry, post, agenda, Obsidian, memory.

## Risks

- Docker Desktop on macOS adds network noise: repeat runs, report spread, say so.
- Free hosting sleeps: the demo link says it may take a minute to wake.
- Open redirector abuse on a public demo: create is rate limited and links can be deleted; the README says it is
  a demo.
