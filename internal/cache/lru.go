package cache

import (
	"container/list"
	"context"
	"hash/fnv"
	"sync"
	"time"
)

const shards = 16

// LRU is a sharded in-process cache. Sharding keeps the lock hold time off the critical path when many goroutines
// read at once: a single mutex around a linked list becomes the bottleneck long before the CPU does.
type LRU struct {
	shard [shards]*lruShard
	now   func() time.Time
}

type lruShard struct {
	mu    sync.Mutex
	cap   int
	order *list.List // front = most recently used
	items map[string]*list.Element
}

type lruItem struct {
	key      string
	entry    Entry
	deadline time.Time
}

// NewLRU holds roughly capacity entries in total.
func NewLRU(capacity int, now func() time.Time) *LRU {
	if capacity < shards {
		capacity = shards
	}
	if now == nil {
		now = time.Now
	}
	l := &LRU{now: now}
	for i := range l.shard {
		l.shard[i] = &lruShard{cap: capacity / shards, order: list.New(), items: map[string]*list.Element{}}
	}
	return l
}

func (l *LRU) pick(key string) *lruShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return l.shard[h.Sum32()%shards]
}

func (l *LRU) Name() string { return "lru" }

func (l *LRU) Get(_ context.Context, key string) (Entry, bool, error) {
	s := l.pick(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.items[key]
	if !ok {
		return Entry{}, false, nil
	}
	it := el.Value.(*lruItem)
	if !l.now().Before(it.deadline) {
		s.order.Remove(el)
		delete(s.items, key)
		return Entry{}, false, nil
	}
	s.order.MoveToFront(el)
	return it.entry, true, nil
}

func (l *LRU) Set(_ context.Context, key string, e Entry, ttl time.Duration) error {
	s := l.pick(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	deadline := l.now().Add(ttl)
	if el, ok := s.items[key]; ok {
		it := el.Value.(*lruItem)
		it.entry, it.deadline = e, deadline
		s.order.MoveToFront(el)
		return nil
	}
	s.items[key] = s.order.PushFront(&lruItem{key: key, entry: e, deadline: deadline})
	for s.order.Len() > s.cap {
		last := s.order.Back()
		s.order.Remove(last)
		delete(s.items, last.Value.(*lruItem).key)
	}
	return nil
}

func (l *LRU) Delete(_ context.Context, key string) error {
	s := l.pick(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.items[key]; ok {
		s.order.Remove(el)
		delete(s.items, key)
	}
	return nil
}

// Len is the number of entries held, for tests.
func (l *LRU) Len() int {
	n := 0
	for _, s := range l.shard {
		s.mu.Lock()
		n += s.order.Len()
		s.mu.Unlock()
	}
	return n
}
