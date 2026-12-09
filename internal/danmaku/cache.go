package danmaku

import (
	"context"
	"sync"
	"time"
)

type cacheEntry[V any] struct {
	value     V
	expiresAt time.Time
}

type flightCall[V any] struct {
	done  chan struct{}
	value V
	err   error
}

// ttlCache is a bounded, concurrency-safe in-memory TTL cache with singleflight deduplication.
type ttlCache[V any] struct {
	mu       sync.Mutex
	maxItems int
	entries  map[string]cacheEntry[V]
	inflight map[string]*flightCall[V]
	now      func() time.Time
}

func newTTLCache[V any](maxItems int) *ttlCache[V] {
	if maxItems <= 0 {
		maxItems = 256
	}
	return &ttlCache[V]{
		maxItems: maxItems,
		entries:  make(map[string]cacheEntry[V]),
		inflight: make(map[string]*flightCall[V]),
		now:      time.Now,
	}
}

func (c *ttlCache[V]) Get(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		var zero V
		return zero, false
	}
	if !c.now().Before(entry.expiresAt) {
		delete(c.entries, key)
		var zero V
		return zero, false
	}
	return entry.value, true
}

func (c *ttlCache[V]) Set(key string, value V, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.entries) >= c.maxItems {
		c.evictLocked(now)
	}
	c.entries[key] = cacheEntry[V]{
		value:     value,
		expiresAt: now.Add(ttl),
	}
}

// GetOrLoad returns a cached value when fresh, or deduplicates concurrent loads for the same key.
// shouldCache controls whether a successful result is persisted in the cache.
func (c *ttlCache[V]) GetOrLoad(
	ctx context.Context,
	key string,
	ttl time.Duration,
	shouldCache func(V) bool,
	loader func(context.Context) (V, error),
) (V, error) {
	if value, ok := c.Get(key); ok {
		return value, nil
	}

	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && c.now().Before(entry.expiresAt) {
		c.mu.Unlock()
		return entry.value, nil
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.value, call.err
		case <-ctx.Done():
			var zero V
			return zero, ctx.Err()
		}
	}

	call := &flightCall[V]{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	go func() {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultTimeout*2)
		defer cancel()

		value, err := loader(loadCtx)
		call.value = value
		call.err = err

		c.mu.Lock()
		delete(c.inflight, key)
		if err == nil && ttl > 0 && (shouldCache == nil || shouldCache(value)) {
			now := c.now()
			if len(c.entries) >= c.maxItems {
				c.evictLocked(now)
			}
			c.entries[key] = cacheEntry[V]{
				value:     value,
				expiresAt: now.Add(ttl),
			}
		}
		close(call.done)
		c.mu.Unlock()
	}()

	select {
	case <-call.done:
		return call.value, call.err
	case <-ctx.Done():
		var zero V
		return zero, ctx.Err()
	}
}

func (c *ttlCache[V]) evictLocked(now time.Time) {
	for k, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) < c.maxItems {
		return
	}
	var oldestKey string
	var oldestExpiry time.Time
	first := true
	for k, entry := range c.entries {
		if first || entry.expiresAt.Before(oldestExpiry) {
			oldestKey = k
			oldestExpiry = entry.expiresAt
			first = false
		}
	}
	if !first {
		delete(c.entries, oldestKey)
	}
}
