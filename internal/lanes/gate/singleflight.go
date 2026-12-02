// Package gate implements a high-concurrency scoped Go and multi-toolchain test gate for Lanes v2.
package gate

import "sync"

type call[T any] struct {
	wg  sync.WaitGroup
	val T
	err error
}

// singleflight deduplicates concurrent calls for the same key.
type singleflight[T any] struct {
	mu sync.Mutex
	m  map[string]*call[T]
}

func (g *singleflight[T]) do(key string, fn func() (T, error)) (T, error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*call[T])
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err
	}
	c := new(call[T])
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	c.val, c.err = fn()
	c.wg.Done()

	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()
	return c.val, c.err
}
