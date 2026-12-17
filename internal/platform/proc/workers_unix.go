//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package proc

import (
	"context"
	"crypto/rand"
	"encoding/json"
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

// acquireWorker holds one active slot across processes sharing stateDir; process exit releases the kernel lock.
func acquireWorker(ctx context.Context, stateDir string) (func(), string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(stateDir) == "" {
		return nil, "", errors.New("proc: empty worker state directory")
	}
	dir := filepath.Join(stateDir, "codemode", "workers")
	if scope := inheritedWorker(ctx, dir); scope != "" {
		return func() {}, scope, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", fmt.Errorf("worker directory: %w", err)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		for i := range WorkerLimit() {
			if err := ctx.Err(); err != nil {
				return nil, "", err
			}
			path := filepath.Join(dir, strconv.Itoa((os.Getpid()+i)%WorkerLimit()))
			release, scope, err := tryWorker(path)
			if err != nil || release != nil {
				return release, scope, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func tryWorker(path string) (func(), string, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, "", fmt.Errorf("open worker slot: %w", err)
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		token := rand.Text()
		if _, err := f.WriteAt([]byte(token), 0); err != nil {
			_ = f.Close()
			return nil, "", fmt.Errorf("write worker generation: %w", err)
		}
		scope, _ := json.Marshal(workerScope{Path: path, Token: token})
		var once sync.Once
		return func() { once.Do(func() { _ = f.Close() }) }, string(scope), nil
	}
	_ = f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
		return nil, "", nil
	}
	return nil, "", fmt.Errorf("lease worker: %w", err)
}

type workerScope struct {
	Path  string
	Token string
}

func inheritedWorker(ctx context.Context, dir string) string {
	raw := WorkerScope(ctx)
	var scope workerScope
	if len(raw) > 4096 || json.Unmarshal([]byte(raw), &scope) != nil || len(scope.Token) < 16 || len(scope.Token) > 128 {
		return ""
	}
	n, err := strconv.Atoi(filepath.Base(scope.Path))
	if err != nil || n < 0 || n >= WorkerLimit() || filepath.Clean(filepath.Dir(scope.Path)) != filepath.Clean(dir) {
		return ""
	}
	f, err := os.OpenFile(scope.Path, os.O_RDWR, 0)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		return ""
	}
	token := make([]byte, len(scope.Token))
	if _, err := f.ReadAt(token, 0); err != nil || string(token) != scope.Token {
		return ""
	}
	return raw
}
