// Command bench is the load generator behind the published numbers.
//
//	bench run -url http://app:8080 -label lru        one measurement, appended to -out as a JSON line
//	bench summarize results.jsonl                    Markdown table: median of the runs, with the spread
//
// It is a closed-loop generator: each worker sends the next request when the previous one is answered, so the
// latency it reports is the latency a user of that many concurrent connections would see. Link popularity follows
// a Zipf law, because real shortlinks do: a few links take most of the traffic.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Result struct {
	Label       string  `json:"label"`
	Run         int     `json:"run"`
	Links       int     `json:"links"`
	Concurrency int     `json:"concurrency"`
	Zipf        float64 `json:"zipf_s"`
	Seconds     float64 `json:"seconds"`
	Requests    int64   `json:"requests"`
	Errors      int64   `json:"errors"`
	RPS         float64 `json:"rps"`
	P50us       int64   `json:"p50_us"`
	P90us       int64   `json:"p90_us"`
	P99us       int64   `json:"p99_us"`
	P999us      int64   `json:"p999_us"`
	MaxUs       int64   `json:"max_us"`
	HitRatio    float64 `json:"cache_hit_ratio"`
	DBReads     int64   `json:"db_reads"`
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "run":
		run(os.Args[2:])
	case "summarize":
		if len(os.Args) != 3 {
			usage()
		}
		summarize(os.Args[2])
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: bench run [flags] | bench summarize results.jsonl")
	os.Exit(2)
}

func run(args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	base := fs.String("url", "http://localhost:8080", "service base URL")
	n := fs.Int("links", 10000, "links to create and read")
	conc := fs.Int("c", 64, "concurrent connections")
	dur := fs.Duration("d", 15*time.Second, "measured duration")
	warm := fs.Duration("warmup", 5*time.Second, "warm-up before measuring (not reported)")
	s := fs.Float64("s", 1.1, "Zipf exponent: higher means a few links dominate")
	seed := fs.Uint64("seed", 1, "random seed")
	label := fs.String("label", "run", "name of this configuration")
	runN := fs.Int("run", 1, "repetition number, recorded in the output")
	out := fs.String("out", "", "append the JSON result to this file")
	_ = fs.Parse(args)

	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			MaxIdleConns: *conc * 2, MaxIdleConnsPerHost: *conc * 2, MaxConnsPerHost: *conc * 2, IdleConnTimeout: 90 * time.Second,
		},
	}
	codes, err := seedLinks(client, *base, *n, *conc)
	if err != nil {
		fatal(err)
	}
	fmt.Fprintf(os.Stderr, "created %d links\n", len(codes))

	// Warm-up: same traffic shape, results discarded. The service starts every configuration cold.
	hammer(client, *base, codes, *conc, *warm, *s, *seed)
	before := health(client, *base)
	lat, errs, elapsed := hammer(client, *base, codes, *conc, *dur, *s, *seed+1)
	after := health(client, *base)

	res := Result{Label: *label, Run: *runN, Links: *n, Concurrency: *conc, Zipf: *s, Seconds: elapsed.Seconds(),
		Requests: int64(len(lat)), Errors: errs}
	res.RPS = float64(len(lat)) / elapsed.Seconds()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	pct := func(p float64) int64 {
		if len(lat) == 0 {
			return 0
		}
		return int64(lat[min(len(lat)-1, int(float64(len(lat))*p))])
	}
	res.P50us, res.P90us, res.P99us, res.P999us = pct(.50), pct(.90), pct(.99), pct(.999)
	if len(lat) > 0 {
		res.MaxUs = int64(lat[len(lat)-1])
	}
	hits, misses := after.Stats.Hits-before.Stats.Hits, after.Stats.Misses-before.Stats.Misses
	if hits+misses > 0 {
		res.HitRatio = float64(hits) / float64(hits+misses)
	}
	res.DBReads = after.Stats.DBLoads - before.Stats.DBLoads

	b, _ := json.Marshal(res)
	fmt.Println(string(b))
	if *out != "" {
		f, err := os.OpenFile(*out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			fatal(err)
		}
		defer f.Close()
		_, _ = f.Write(append(b, '\n'))
	}
	if errs > 0 {
		fmt.Fprintf(os.Stderr, "WARNING: %d requests did not answer 302\n", errs)
	}
}

type healthDoc struct {
	Cache string `json:"cache"`
	Stats struct {
		Hits    int64 `json:"hits"`
		Misses  int64 `json:"misses"`
		DBLoads int64 `json:"db_loads"`
	} `json:"stats"`
}

func health(c *http.Client, base string) healthDoc {
	var h healthDoc
	resp, err := c.Get(base + "/healthz")
	if err != nil {
		return h
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(resp.Body).Decode(&h)
	return h
}

func seedLinks(c *http.Client, base string, n, conc int) ([]string, error) {
	codes := make([]string, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	var firstErr atomic.Value
	for w := 0; w < min(conc, 32); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				body := fmt.Sprintf(`{"url":"https://example.com/benchmark/%d"}`, i)
				resp, err := c.Post(base+"/api/links", "application/json", strings.NewReader(body))
				if err != nil {
					firstErr.CompareAndSwap(nil, err)
					return
				}
				var out struct{ Code string }
				data, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 201 || json.Unmarshal(bytes.TrimSpace(data), &out) != nil || out.Code == "" {
					firstErr.CompareAndSwap(nil, fmt.Errorf("seeding failed: %d %s (is RATE_LIMIT=off?)", resp.StatusCode, data))
					return
				}
				codes[i] = out.Code
			}
		}()
	}
	wg.Wait()
	if e := firstErr.Load(); e != nil {
		return nil, e.(error)
	}
	return codes, nil
}

// hammer runs conc closed-loop workers for d and returns every latency in microseconds.
func hammer(c *http.Client, base string, codes []string, conc int, d time.Duration, s float64, seed uint64) ([]int32, int64, time.Duration) {
	var errs atomic.Int64
	per := make([][]int32, conc)
	var wg sync.WaitGroup
	start := time.Now()
	deadline := start.Add(d)
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed, uint64(w)+1))
			z := rand.NewZipf(r, s, 1, uint64(len(codes)-1))
			lat := make([]int32, 0, 1<<16)
			for time.Now().Before(deadline) {
				u := base + "/" + codes[z.Uint64()]
				t0 := time.Now()
				resp, err := c.Get(u)
				if err != nil {
					errs.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				lat = append(lat, int32(time.Since(t0).Microseconds()))
				if resp.StatusCode != http.StatusFound {
					errs.Add(1)
				}
			}
			per[w] = lat
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	var all []int32
	for _, l := range per {
		all = append(all, l...)
	}
	return all, errs.Load(), elapsed
}

func summarize(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		fatal(err)
	}
	byLabel := map[string][]Result{}
	var order []string
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r Result
		if err := json.Unmarshal(line, &r); err != nil {
			fatal(err)
		}
		if _, ok := byLabel[r.Label]; !ok {
			order = append(order, r.Label)
		}
		byLabel[r.Label] = append(byLabel[r.Label], r)
	}
	fmt.Println("| Configuration | Requests/s | p50 | p99 | p99.9 | Cache hit ratio | DB reads | Runs |")
	fmt.Println("|---|---:|---:|---:|---:|---:|---:|---:|")
	for _, l := range order {
		rs := byLabel[l]
		rps := pick(rs, func(r Result) float64 { return r.RPS })
		p50 := pick(rs, func(r Result) float64 { return float64(r.P50us) })
		p99 := pick(rs, func(r Result) float64 { return float64(r.P99us) })
		p999 := pick(rs, func(r Result) float64 { return float64(r.P999us) })
		hit := pick(rs, func(r Result) float64 { return r.HitRatio })
		dbr := pick(rs, func(r Result) float64 { return float64(r.DBReads) })
		fmt.Printf("| %s | %s | %s | %s | %s | %s | %s | %d |\n", l,
			spread(rps, "%.0f"), spreadMs(p50), spreadMs(p99), spreadMs(p999),
			fmt.Sprintf("%.1f%%", hit.med*100), fmt.Sprintf("%.0f", dbr.med), len(rs))
	}
}

type stat struct{ min, med, max float64 }

func pick(rs []Result, f func(Result) float64) stat {
	v := make([]float64, len(rs))
	for i, r := range rs {
		v[i] = f(r)
	}
	sort.Float64s(v)
	return stat{v[0], v[len(v)/2], v[len(v)-1]}
}

func spread(s stat, format string) string {
	return fmt.Sprintf(format+" ("+format+"–"+format+")", s.med, s.min, s.max)
}

func spreadMs(s stat) string {
	return fmt.Sprintf("%.2f ms (%.2f–%.2f)", s.med/1000, s.min/1000, s.max/1000)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "bench:", err)
	os.Exit(1)
}
