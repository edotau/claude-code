package fsx

import "sync"

type stampEntry[V any] struct {
	modNS int64
	size  int64
	val   V
}

// StampCache caches parsed file values keyed by path and invalidated when (modNS, size) changes.
type StampCache[V any] struct {
	mu      sync.RWMutex
	cap     int
	clone   func(V) V
	entries map[string]stampEntry[V]
}

// NewStampCache constructs a bounded file-stamp cache; clone is optional for value types with slices/maps.
func NewStampCache[V any](capacity int, clone func(V) V) *StampCache[V] {
	if capacity <= 0 {
		capacity = 128
	}
	return &StampCache[V]{
		cap:     capacity,
		clone:   clone,
		entries: make(map[string]stampEntry[V], min(capacity, 32)),
	}
}

// Get returns the cached value when path matches modNS and size.
func (c *StampCache[V]) Get(path string, modNS, size int64) (V, bool) {
	c.mu.RLock()
	entry, ok := c.entries[path]
	c.mu.RUnlock()
	if !ok || entry.modNS != modNS || entry.size != size {
		var zero V
		return zero, false
	}
	if c.clone != nil {
		return c.clone(entry.val), true
	}
	return entry.val, true
}

// Put stores val for path at (modNS, size), clearing the map when capacity is reached.
func (c *StampCache[V]) Put(path string, modNS, size int64, val V) {
	if c.clone != nil {
		val = c.clone(val)
	}
	c.mu.Lock()
	if _, exists := c.entries[path]; !exists && len(c.entries) >= c.cap {
		clear(c.entries)
	}
	c.entries[path] = stampEntry[V]{modNS: modNS, size: size, val: val}
	c.mu.Unlock()
}

// Delete removes path from the cache.
func (c *StampCache[V]) Delete(path string) {
	c.mu.Lock()
	delete(c.entries, path)
	c.mu.Unlock()
}
