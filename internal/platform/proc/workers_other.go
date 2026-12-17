//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd

package proc

import (
	"context"
	"sync"
)

var localWorkers = make(chan struct{}, WorkerLimit())

// acquireWorker falls back to process-local admission on systems without the supported file-lock implementation.
func acquireWorker(ctx context.Context, _ string) (func(), string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	select {
	case <-ctx.Done():
		return nil, "", ctx.Err()
	case localWorkers <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-localWorkers }) }, "", nil
	}
}
