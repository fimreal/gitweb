package cache

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2"
)

const (
	MaxMemoryBytes = 32 << 20
	MaxItemBytes   = 2 << 20
)

type entry struct {
	data     []byte
	expireAt time.Time
}

// Cache is an in-memory LRU with a TTL, entry cap and byte budget.
// All accounting and eviction happens under mu.
type Cache struct {
	mu    sync.Mutex
	c     *lru.Cache[string, *entry]
	ttl   time.Duration
	bytes int
}

func New(ttl time.Duration, maxEntries int) *Cache {
	cache := &Cache{ttl: ttl}
	c, err := lru.NewWithEvict(maxEntries, func(_ string, e *entry) { cache.bytes -= len(e.data) })
	if err != nil {
		panic(err)
	}
	cache.c = c
	return cache
}

func (c *Cache) Get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.c.Get(key)
	if !ok {
		return nil, false
	}
	if !time.Now().Before(e.expireAt) {
		c.c.Remove(key)
		return nil, false
	}
	return e.data, true
}

func (c *Cache) Set(key string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.c.Remove(key)
	if len(data) > MaxItemBytes {
		return
	}
	for c.bytes+len(data) > MaxMemoryBytes {
		c.c.RemoveOldest()
	}
	c.bytes += len(data)
	c.c.Add(key, &entry{data: data, expireAt: time.Now().Add(c.ttl)})
}

func (c *Cache) Invalidate(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range c.c.Keys() {
		if strings.HasPrefix(key, prefix) {
			c.c.Remove(key)
		}
	}
}

func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.c.Len()
}

func (c *Cache) CleanExpired() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for _, key := range c.c.Keys() {
		if e, ok := c.c.Peek(key); ok && !now.Before(e.expireAt) {
			c.c.Remove(key)
		}
	}
}

func (c *Cache) RunJanitor(ctx context.Context) {
	interval := min(c.ttl, time.Minute)
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.CleanExpired()
		case <-ctx.Done():
			return
		}
	}
}
