// Package clicks counts redirects without slowing them down: the redirect path only increments an in-memory map,
// and a background loop writes the totals to the database in one batched statement.
package clicks

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Sink receives batches of click counts.
type Sink interface {
	AddClicks(ctx context.Context, counts map[string]int64) error
}

// Counter accumulates clicks per code.
type Counter struct {
	sink     Sink
	interval time.Duration

	mu      sync.Mutex
	pending map[string]int64

	stop chan struct{}
	done chan struct{}
}

// New starts the flush loop. Call Close to flush what is left.
func New(sink Sink, interval time.Duration) *Counter {
	if interval <= 0 {
		interval = time.Second
	}
	c := &Counter{sink: sink, interval: interval, pending: map[string]int64{}, stop: make(chan struct{}), done: make(chan struct{})}
	go c.loop()
	return c
}

// Add records one click. It takes one mutex for one map increment and never touches the network.
func (c *Counter) Add(code string) {
	c.mu.Lock()
	c.pending[code]++
	c.mu.Unlock()
}

func (c *Counter) loop() {
	defer close(c.done)
	t := time.NewTicker(c.interval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			c.Flush(context.Background())
		case <-c.stop:
			return
		}
	}
}

// Flush writes the pending counts. On failure they are put back, so a database blip loses nothing.
func (c *Counter) Flush(ctx context.Context) {
	c.mu.Lock()
	batch := c.pending
	c.pending = map[string]int64{}
	c.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.sink.AddClicks(fctx, batch); err != nil {
		slog.Warn("click flush failed, keeping counts for the next round", "err", err, "codes", len(batch))
		c.mu.Lock()
		for k, v := range batch {
			c.pending[k] += v
		}
		c.mu.Unlock()
	}
}

// Close stops the loop and does a final flush.
func (c *Counter) Close(ctx context.Context) {
	close(c.stop)
	<-c.done
	c.Flush(ctx)
}

// Pending is the number of codes waiting to be written, for tests.
func (c *Counter) Pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pending)
}
