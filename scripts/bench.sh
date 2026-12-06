#!/usr/bin/env bash
# Reproduces the published benchmarks: every cache mode, with the database next to the app and 5 ms away.
# Needs Docker. Takes about 25 minutes with the defaults. Results are appended to docs/bench/results.jsonl.
#   RUNS=3 DURATION=10s scripts/bench.sh        a quicker, noisier pass
set -euo pipefail
cd "$(dirname "$0")/.."

RUNS=${RUNS:-5}
DURATION=${DURATION:-15s}
CONC=${CONC:-64}
OUT=${OUT:-docs/bench/results.jsonl}
mkdir -p "$(dirname "$OUT")"
: > "$OUT"

# label | CACHE | REDIS_URL | DB_HOST
SCENARIOS=(
  "no cache|none||db"
  "in-process LRU|lru||db"
  "Redis|redis|redis://redis:6379|db"
  "no cache, database 5 ms away|none||dbslow"
  "in-process LRU, database 5 ms away|lru||dbslow"
  "Redis, database 5 ms away|redis|redis://redis:6379|dbslow"
)

docker compose build app >/dev/null 2>&1
docker compose up -d --wait db redis dbslow >/dev/null 2>&1

for sc in "${SCENARIOS[@]}"; do
  IFS='|' read -r label cache redis_url db_host <<<"$sc"
  echo "== $label"
  CACHE=$cache REDIS_URL=$redis_url DB_HOST=$db_host RATE_LIMIT=off \
    docker compose up -d --force-recreate --wait app >/dev/null 2>&1
  until curl -fsS localhost:8088/healthz >/dev/null 2>&1; do sleep 0.5; done
  for run in $(seq 1 "$RUNS"); do
    # Clean slate: no links, no cached entries, so every run starts cold and measures the same thing.
    docker compose exec -T db psql -q -U shortlink -c 'TRUNCATE links' >/dev/null
    docker compose exec -T redis redis-cli FLUSHALL >/dev/null
    CACHE=$cache REDIS_URL=$redis_url DB_HOST=$db_host RATE_LIMIT=off \
      docker compose --profile bench run --rm -T bench run -url http://app:8080 -label "$label" -run "$run" \
        -c "$CONC" -d "$DURATION" >>"$OUT.raw" 2>/dev/null || { echo "run failed"; exit 1; }
  done
done
grep '^{' "$OUT.raw" > "$OUT"; rm -f "$OUT.raw"
docker compose down >/dev/null 2>&1
echo
docker run --rm -v "$PWD/$(dirname "$OUT")":/data --entrypoint /bench shortlink:dev summarize "/data/$(basename "$OUT")"
