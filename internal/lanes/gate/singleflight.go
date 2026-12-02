// Package gate implements a high-concurrency scoped Go and multi-toolchain test gate for Lanes v2.
package gate

import (
	"context"
	"sync"
)

type call[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// singleflight deduplicates concurrent calls for the same key.
type singleflight[T any] struct {
	mu sync.Mutex
	m  map[string]*call[T]
}

func (g *singleflight[T]) do(key string, fn func() (T, error)) (T, error) {
	return g.doCtx(context.Background(), key, fn)
}

func (g *singleflight[T]) doCtx(ctx context.Context, key string, fn func() (T, error)) (T, error) {
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	c := g.startOrJoin(key, fn)
	select {
	case <-c.done:
		return c.val, c.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func (g *singleflight[T]) startOrJoin(key string, fn func() (T, error)) *call[T] {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*call[T])
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		return c
	}
	c := &call[T]{done: make(chan struct{})}
	g.m[key] = c
	g.mu.Unlock()

	go func() {
		defer func() {
			g.mu.Lock()
			delete(g.m, key)
			g.mu.Unlock()
			close(c.done)
		}()
		c.val, c.err = fn()
	}()
	return c
}
