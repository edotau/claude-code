package fsx

import (
	"context"
	"os"
	"time"
)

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
		ok, err := tryAdvisoryLock(file, exclusive)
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
