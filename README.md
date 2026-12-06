# Shortlink

[![CI](https://github.com/thiagoCardoso13/shortlink/actions/workflows/ci.yml/badge.svg)](https://github.com/thiagoCardoso13/shortlink/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/Go-1.27-00ADD8)
![License](https://img.shields.io/badge/license-MIT-blue)

A URL shortener in Go with a Redis cache, rate limiting and **benchmarks you can rerun**. The redirect path is the
product: it is read-heavy, the traffic is skewed toward a few links, and it should never wait on a database it does
not have to.

![Create, redirect, delete, and the benchmark](docs/demo.gif)

> There is no public instance: this is a service plus a benchmark, and the numbers below are the point. Run it with
> one command (below). `render.yaml` is a Render blueprint (service + free Redis-compatible store) if you want to host it.

## What the benchmarks say

Redirects, 64 concurrent connections, 10,000 links with Zipf-distributed popularity (a few links get most of the
traffic, as in real shorteners), 15 s per run after a 5 s warm-up, 5 runs each, **median with the min-max range**.
Everything runs in Docker on one laptop (Apple M5, 10 cores), load generator included.

| Configuration | Requests/s | p50 | p99 | Database reads |
|---|---:|---:|---:|---:|
| No cache | 101,798 (94k-106k) | 0.48 ms | 2.59 ms | 1,115,321 |
| In-process LRU | 145,060 (137k-162k) | 0.27 ms | 2.52 ms | 21 |
| Redis | 101,101 (100k-104k) | 0.48 ms | 2.57 ms | 103 |
| **Database 5 ms away** | | | | |
| No cache | **4,854** (4.8k-4.9k) | **13.85 ms** | 26.25 ms | 46,419 |
| In-process LRU | **186,668** (178k-202k) | **0.20 ms** | 2.00 ms | 57 |
| Redis | **121,719** (118k-125k) | **0.42 ms** | 2.08 ms | 169 |

Full table with p99.9 and hit ratios: [docs/BENCHMARKS.md](docs/BENCHMARKS.md).

How to read it, without flattering the cache:

- **With the database next to the app, Redis buys nothing.** A primary-key lookup in PostgreSQL on the same machine
  costs about what a Redis `GET` costs, so the two rows are equal. The in-process cache wins there only because it
  skips the network altogether (+43%).
- **With the database 5 ms away, the cache is the difference between 4,854 and 120,000+ requests per second**
  (25x for Redis, 38x for the in-process LRU), and median latency goes from 13.85 ms to under half a millisecond.
  A 5 ms round trip is what a database in another availability zone, or a hosted free tier, looks like. The 5 ms is
  injected by a small TCP proxy (`cmd/delayproxy`), not by guessing.
- **The no-cache row is not as bad as it could be** because concurrent requests for the same hot link share one
  database read (singleflight): 1.1 million reads for about 1.5 million requests. Without that, the uncached rows
  would be worse.
- **The noise floor is visible**: the in-process LRU serves from memory in both blocks, so those two rows should be
  identical, yet they differ by 28% (the ranges do not overlap). That is the Docker Desktop VM and a load generator
  sharing the CPUs with the service. Trust the order of magnitude and the ratios, not the third digit.
- Absolute numbers are a lower bound for the server: the client and the server compete for the same cores.

Reproduce it (about 25 minutes, needs Docker):

```bash
scripts/bench.sh                         # all six configurations, 5 runs each
RUNS=3 DURATION=10s scripts/bench.sh     # quicker, noisier
```

Go microbenchmarks (`go test -bench . ./internal/...`, same machine): in-process cache read 67 ns with zero
allocations under parallel load, in-process rate-limit decision 165 ns, random code generation 197 ns, URL validation
170 ns. The service is not CPU-bound on any of these; the network and the database are what the cache removes.

## Features

- `POST /api/links` creates a link: random 7-character base62 code (62^7 = 3.5 trillion), or a custom alias, with
  an optional expiry. The response carries a delete token, shown once.
- `GET /{code}` redirects (302). 404 for unknown codes, 410 for expired ones.
- `GET /api/links/{code}` returns metadata and the click count. `DELETE /api/links/{code}` needs the token.
- Per-client rate limits, separate for creating and reading, in-process or shared through Redis.
- A small web page at `/` to try it. `/healthz` reports database health and cache counters.

```bash
curl -s -X POST localhost:8088/api/links -d '{"url":"https://example.com/some/long/path","alias":"docs"}'
curl -sI localhost:8088/docs
curl -s -X DELETE -H "Authorization: Bearer <delete_token>" localhost:8088/api/links/docs
```

## Run it

```bash
docker compose up -d --build --wait app   # service on http://localhost:8088 (in-process cache)
CACHE=redis REDIS_URL=redis://redis:6379 docker compose up -d --force-recreate --wait app
```

Tests need PostgreSQL (`docker compose up -d --wait db redis`):

```bash
TEST_DATABASE_URL=postgres://shortlink:shortlink@localhost:5433/shortlink go test -race ./...
```

Configuration is environment variables (all optional except `DATABASE_URL`): `CACHE` (`none`, `lru`, `redis`;
defaults to Redis when `REDIS_URL` is set), `CACHE_TTL`, `NEGATIVE_TTL`, `LRU_SIZE`, `RATE_LIMIT=off`,
`RATE_CREATE_PER_MIN`, `RATE_READ_PER_SEC`, `TRUSTED_PROXY_HOPS`, `BASE_URL`, `CLICK_FLUSH`. Bad values are all
reported at once at startup.

## Design decisions

**1. The cache is a port with three adapters** (none, sharded in-process LRU, Redis), so the benchmark compares the
same code with only the backend changed. The cache never fails a request: if Redis is down the database answers
(there is a test that kills Redis mid-flight).

**2. One database read per cold hot key.** Cache-aside normally has a stampede: when a popular entry expires, every
concurrent request goes to the database. The resolver coalesces them with `singleflight` and re-checks the cache
inside the flight. The second part came from a real failure: an integration test sent 300 concurrent redirects for
one cold link and saw **2** database reads, not 1, because a caller that missed just before the first flight
finished started its own. Removing the re-check makes the unit test fail.

**3. Negative caching.** Unknown codes are cached as "not found" for 30 s, so a scanner trying random codes costs
the database once per code, not once per request. Creating or deleting a code clears its entry, so a code probed
before it existed does not 404 after it is created (tested).

**4. Counting clicks never waits on the database.** The redirect path increments a map under a mutex; a background
loop writes all totals in one `UPDATE ... FROM unnest(...)` per second. A failed write puts the counts back, and
shutdown flushes after the server has drained. The cost: the click count lags by about a second.

**5. 302, not 301.** A 301 is cached by browsers forever, which would hide clicks and make deleting a link
ineffective. The price is one extra request per visit.

**6. Rate limiting that survives its own outage.** A token bucket per client IP. The Redis version runs as one Lua
script (read, refill, spend), so several instances share a budget without races, and it uses Redis's clock so
instances with skewed clocks agree. If the limiter cannot decide, the request is allowed: refusing everyone because
Redis is down would turn a cache problem into an outage. Behind a proxy, the client IP is the entry `TRUSTED_PROXY_HOPS`
from the right of `X-Forwarded-For`; anything to the left was written by the client (tested against spoofing).

**7. Small security surface.** Only http(s) URLs, no credentials in them, no links to the service itself (redirect
loops), reserved words cannot be aliases. Delete tokens are 192 random bits and only their SHA-256 is stored. Codes
use rejection sampling, so every character is equally likely (tested). Request bodies are capped at 8 KB.

**8. Standard library first.** `net/http` with Go 1.22 method patterns, `slog`, `embed` for the web page and the
SQL migrations. The only dependencies are the PostgreSQL driver, the Redis client and `singleflight`.

## Quality

- Unit tests per package; integration tests run the real PostgreSQL store, the HTTP layer and a Redis-protocol
  cache together, for every cache backend.
- Race tests: 20 writers racing for one alias (exactly one wins), 200-300 concurrent readers of one cold link.
- CI: `gofmt`, `go vet`, tests with `-race` against a PostgreSQL service, `govulncheck`, and a job that builds the
  real image and smoke-tests it.
- I broke the code on purpose to check the tests can fail: removing the in-flight re-check makes a test fail.

## Limits (said plainly)

- A shortener on a public demo is an open redirector. Creation is rate limited and links can be deleted, but this is
  a demo, not a service to put in front of real users: there is no abuse reporting, no malware check and no accounts.
- The in-process cache is per instance: with several instances, a delete clears the entry only on the instance that
  handled it, and the others serve it until the TTL (1 h by default) ends. Redis does not have this problem.
- The click count lags by about a second and an abrupt crash loses what was not yet flushed.
- The benchmarks run client and server on one machine inside Docker Desktop. Ratios are meaningful; absolute
  numbers are not what a dedicated server would do.

## Layout

```
cmd/shortlink/      the service
cmd/bench/          load generator (Zipf traffic) and results summary
cmd/delayproxy/     TCP proxy that puts the database "far away" for the benchmarks
internal/link/      codes, URL and alias validation
internal/store/     PostgreSQL adapter and embedded migrations
internal/cache/     none / LRU / Redis and the resolver (singleflight, negative cache)
internal/limit/     token bucket: memory and Redis (Lua)
internal/clicks/    batched click counter
internal/server/    HTTP handlers and the web page
scripts/            bench.sh, make_demo_gif.py
docs/               plan, benchmark results
```
