package bank

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// ShareMinGap spaces bank syncs so edit bursts make one round trip and a failed one waits before the next try.
const ShareMinGap = 2 * time.Minute

// ShareReport describes one bank git sync with the shared remote.
type ShareReport struct {
	Skipped   string `json:"skipped,omitempty"`
	Committed bool   `json:"committed"`
	Pulled    bool   `json:"pulled"`
	Pushed    bool   `json:"pushed"`
}

// ShareBank commits, rebases onto origin and pushes when an origin exists; stateDir holds the lock and run stamp.
func ShareBank(ctx context.Context, bankDir, stateDir string, now time.Time) (ShareReport, error) {
	if _, err := os.Stat(filepath.Join(bankDir, ".git")); err != nil {
		return ShareReport{Skipped: "not a git checkout"}, nil
	}
	stamp := filepath.Join(stateDir, "memory", "share.stamp")
	if fi, err := os.Stat(stamp); err == nil && now.Sub(fi.ModTime()) < ShareMinGap {
		return ShareReport{Skipped: "ran less than " + ShareMinGap.String() + " ago"}, nil
	}
	unlock, err := acquireArchiveLock(ctx, filepath.Join(stateDir, "memory", "share.lock"))
	if err != nil {
		return ShareReport{}, err
	}
	defer unlock()
	if err := touchStamp(stamp, now); err != nil {
		return ShareReport{}, err
	}
	return shareRound(ctx, bankDir)
}

// SettleRepo stages every change in dir and commits it as "settle: <short host>" when the index differs from HEAD.
func SettleRepo(ctx context.Context, dir string) (bool, error) {
	if _, err := bankGit(ctx, dir, "add", "-A"); err != nil {
		return false, err
	}
	if _, err := bankGit(ctx, dir, "diff", "--cached", "--quiet"); err == nil {
		return false, nil
	}
	if _, err := bankGit(ctx, dir, "commit", "-q", "-m", "settle: "+shortHost()); err != nil {
		return false, err
	}
	return true, nil
}

// shareRef holds origin's main as this job fetched it; only ShareBank writes it, so another fetch cannot race it.
const shareRef = "refs/claude-code/share"

// shortHost is this machine's name without its domain.
func shortHost() string {
	host, _ := os.Hostname()
	return strings.Split(host, ".")[0]
}

func shareRound(ctx context.Context, bankDir string) (ShareReport, error) {
	var rep ShareReport
	committed, err := SettleRepo(ctx, bankDir)
	rep.Committed = committed
	if err != nil {
		return rep, err
	}
	if _, err := bankGit(ctx, bankDir, "remote", "get-url", "origin"); err != nil {
		rep.Skipped = "no origin remote"
		return rep, nil
	}
	if _, err := bankGit(ctx, bankDir, "fetch", "-q", "--no-write-fetch-head", "--refmap=", "origin", "+refs/heads/main:"+shareRef); err != nil {
		return rep, err
	}
	if _, err := bankGit(ctx, bankDir, "rebase", "-q", shareRef); err != nil {
		_, _ = bankGit(ctx, bankDir, "rebase", "--abort")
		return rep, err
	}
	rep.Pulled = true
	ahead, err := bankGit(ctx, bankDir, "rev-list", "--count", shareRef+"..HEAD")
	if err != nil || strings.TrimSpace(ahead) == "0" {
		return rep, err
	}
	if _, err := bankGit(ctx, bankDir, "push", "-q", "origin", "HEAD:main"); err != nil {
		return rep, err
	}
	rep.Pushed = true
	return rep, nil
}

func bankGit(ctx context.Context, bankDir string, args ...string) (string, error) {
	res, err := proc.Run(ctx, proc.Spec{Dir: bankDir, Name: "git", Args: args})
	if err != nil {
		if detail := strings.TrimSpace(string(res.Stderr)); detail != "" {
			return string(res.Stdout), fmt.Errorf("bank: git %s: %w: %s", args[0], err, detail)
		}
		return string(res.Stdout), fmt.Errorf("bank: git %s: %w", args[0], err)
	}
	return string(res.Stdout), nil
}

func touchStamp(path string, now time.Time) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("bank: share stamp dir: %w", err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		return fmt.Errorf("bank: share stamp: %w", err)
	}
	return os.Chtimes(path, now, now)
}
