//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// AcquireWorker holds one active slot across processes sharing stateDir; process exit releases the kernel lock.
func AcquireWorker(ctx context.Context, stateDir string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("proc: empty worker state directory")
	}
	dir := filepath.Join(stateDir, "codemode", "workers")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("worker directory: %w", err)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		for i := range WorkerLimit() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			path := filepath.Join(dir, strconv.Itoa((os.Getpid()+i)%WorkerLimit()))
			release, err := tryWorker(path)
			if err != nil || release != nil {
				return release, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func tryWorker(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open worker slot: %w", err)
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		var once sync.Once
		return func() { once.Do(func() { _ = f.Close() }) }, nil
	}
	_ = f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
		return nil, nil
	}
	return nil, fmt.Errorf("lease worker: %w", err)
}
