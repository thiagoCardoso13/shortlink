package clicks

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type sink struct {
	mu    sync.Mutex
	total map[string]int64
	calls int
	fail  bool
}

func (s *sink) AddClicks(_ context.Context, m map[string]int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.fail {
		return errors.New("db down")
	}
	if s.total == nil {
		s.total = map[string]int64{}
	}
	for k, v := range m {
		s.total[k] += v
	}
	return nil
}

func (s *sink) get(k string) int64 { s.mu.Lock(); defer s.mu.Unlock(); return s.total[k] }

func TestBatchesAndFlushesOnClose(t *testing.T) {
	s := &sink{}
	c := New(s, time.Hour) // the ticker never fires: only Close flushes
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); c.Add("a"); c.Add("b") }()
	}
	wg.Wait()
	c.Close(context.Background())
	if s.get("a") != 100 || s.get("b") != 100 {
		t.Fatalf("a=%d b=%d", s.get("a"), s.get("b"))
	}
	if s.calls != 1 {
		t.Fatalf("200 clicks cost %d database writes, want 1", s.calls)
	}
}

func TestFailedFlushKeepsCounts(t *testing.T) {
	s := &sink{fail: true}
	c := New(s, time.Hour)
	c.Add("a")
	c.Add("a")
	c.Flush(context.Background())
	if c.Pending() != 1 {
		t.Fatal("counts were dropped after a failed write")
	}
	s.mu.Lock()
	s.fail = false
	s.mu.Unlock()
	c.Add("a")
	c.Close(context.Background())
	if s.get("a") != 3 {
		t.Fatalf("got %d, want 3", s.get("a"))
	}
}

func TestTickerFlushes(t *testing.T) {
	s := &sink{}
	c := New(s, 20*time.Millisecond)
	defer c.Close(context.Background())
	c.Add("x")
	deadline := time.Now().Add(2 * time.Second)
	for s.get("x") != 1 {
		if time.Now().After(deadline) {
			t.Fatal("never flushed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
