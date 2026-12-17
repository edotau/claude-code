package fsx

import (
	"context"
	"os"
	"time"
)

// TryFileLock attempts a shared or exclusive coordination lock without waiting; closing file releases it.
func TryFileLock(file *os.File, exclusive bool) (bool, error) {
	return tryAdvisoryLock(file, exclusive)
}

// LockFile waits for a shared or exclusive coordination lock; closing file releases it, including on process exit.
func LockFile(ctx context.Context, file *os.File, exclusive bool) error {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ok, err := TryFileLock(file, exclusive)
		if err != nil || ok {
			return err
		}
		if timer == nil {
			timer = time.NewTimer(10 * time.Millisecond)
		} else {
			timer.Reset(10 * time.Millisecond)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}
