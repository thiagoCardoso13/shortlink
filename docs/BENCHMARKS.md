# Benchmark results

Raw runs: `results.jsonl`. Reproduce with `scripts/bench.sh`. Method and caveats are in the README.

| Configuration | Requests/s | p50 | p99 | p99.9 | Cache hit ratio | DB reads | Runs |
|---|---:|---:|---:|---:|---:|---:|---:|
| no cache | 101798 (94226–106125) | 0.48 ms (0.47–0.51) | 2.59 ms (2.43–2.88) | 4.47 ms (4.06–5.76) | 0.0% | 1115321 | 5 |
| in-process LRU | 145060 (137349–162415) | 0.27 ms (0.24–0.28) | 2.52 ms (2.25–2.76) | 4.32 ms (4.01–4.83) | 100.0% | 21 | 5 |
| Redis | 101101 (100390–103694) | 0.48 ms (0.47–0.50) | 2.57 ms (2.56–2.61) | 4.36 ms (4.32–4.91) | 100.0% | 103 | 5 |
| no cache, database 5 ms away | 4854 (4778–4921) | 13.85 ms (13.48–14.04) | 26.25 ms (23.47–27.54) | 32.33 ms (30.79–36.72) | 0.0% | 46419 | 5 |
| in-process LRU, database 5 ms away | 186668 (178175–201790) | 0.20 ms (0.19–0.21) | 2.00 ms (1.80–2.13) | 3.71 ms (3.20–4.43) | 100.0% | 57 | 5 |
| Redis, database 5 ms away | 121719 (118221–124503) | 0.42 ms (0.41–0.42) | 2.08 ms (1.96–2.21) | 3.59 ms (3.49–3.77) | 100.0% | 169 | 5 |

## Go microbenchmarks

```
cpu: Apple M5
BenchmarkLRUGetParallel-10        	15694206	        66.80 ns/op	       0 B/op	       0 allocs/op
BenchmarkRecordEncodeDecode-10    	40087189	        27.32 ns/op	      64 B/op	       1 allocs/op
cpu: Apple M5
BenchmarkMemoryAllowParallel-10    	 6472808	       164.5 ns/op	       0 B/op	       0 allocs/op
BenchmarkRedisAllowMiniredis-10    	   19450	     60955 ns/op	  219686 B/op	     870 allocs/op
cpu: Apple M5
BenchmarkNewCode-10        	 5446845	       197.0 ns/op	       8 B/op	       1 allocs/op
BenchmarkValidateURL-10    	 7109697	       169.6 ns/op	     192 B/op	       2 allocs/op
```
