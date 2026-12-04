//go:build unix

package bank

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// lockPoll is how often a waiting writer retries; the free case never sleeps.
const lockPoll = 2 * time.Millisecond

// lockBank takes the exclusive advisory lock on path, waiting until ctx ends; a context that ends first gives errBusy.
// The kernel drops the lock when the process dies, so a crashed writer never strands the bank.
func lockBank(ctx context.Context, path string) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("bank: open lock: %w", err)
	}
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = file.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return nil, errors.Join(fmt.Errorf("bank: lock: %w", err), file.Close())
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(errBusy, file.Close())
		case <-time.After(lockPoll):
		}
	}
}
