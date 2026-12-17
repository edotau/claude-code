//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd

package proc

import (
	"context"
	"crypto/rand"
	"sync"
)

var localWorkers = make(chan struct{}, WorkerLimit())
var localWorkerScopes sync.Map

// acquireWorker falls back to process-local admission on systems without the supported file-lock implementation.
func acquireWorker(ctx context.Context, stateDir string) (func(), string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	scope := WorkerScope(ctx)
	if dir, ok := localWorkerScopes.Load(scope); ok && dir == stateDir {
		return func() {}, scope, nil
	}
	select {
	case <-ctx.Done():
		return nil, "", ctx.Err()
	case localWorkers <- struct{}{}:
		scope = rand.Text()
		localWorkerScopes.Store(scope, stateDir)
		var once sync.Once
		return func() {
			once.Do(func() { localWorkerScopes.Delete(scope); <-localWorkers })
		}, scope, nil
	}
}
