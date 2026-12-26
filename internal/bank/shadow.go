package bank

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ShadowMinGap spaces shadow bundle uploads so repeated hook runs make one upload round.
const ShadowMinGap = 6 * time.Hour

// ShadowResult describes the shadow bundle of one repository.
type ShadowResult struct {
	Repo   string `json:"repo"`
	Bundle string `json:"bundle,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	Error  string `json:"error,omitempty"`
}

// ShadowReport describes one shadow round over a set of repositories.
type ShadowReport struct {
	Repos   []ShadowResult `json:"repos,omitempty"`
	Skipped string         `json:"skipped,omitempty"`
}

// ShadowRepos bundles each repo and copies the bundle one way to the off-disk remotes, at most once per ShadowMinGap.
func ShadowRepos(ctx context.Context, cfg ArchiveConfig, vaultPath, stateDir string, repos []string, now time.Time) (ShadowReport, error) {
	if !cfg.OffDiskEnabled() {
		return ShadowReport{Skipped: "off-disk archive not enabled"}, nil
	}
	stamp := filepath.Join(stateDir, "memory", "shadow.stamp")
	if fi, err := os.Stat(stamp); err == nil && now.Sub(fi.ModTime()) < ShadowMinGap {
		return ShadowReport{Skipped: "ran less than " + ShadowMinGap.String() + " ago"}, nil
	}
	unlock, err := acquireArchiveLock(ctx, filepath.Join(stateDir, "memory", "shadow.lock"))
	if err != nil {
		return ShadowReport{}, err
	}
	defer unlock()
	if fi, err := os.Stat(stamp); err == nil && now.Sub(fi.ModTime()) < ShadowMinGap {
		return ShadowReport{Skipped: "ran less than " + ShadowMinGap.String() + " ago"}, nil
	}
	if err := touchStamp(stamp, now); err != nil {
		return ShadowReport{}, err
	}
	env, err := RcloneEnv(ctx, cfg, vaultPath)
	if err != nil {
		return ShadowReport{}, err
	}
	var rep ShadowReport
	for _, repo := range repos {
		res := ShadowResult{Repo: repo}
		if err := shadowOne(ctx, cfg, env, stateDir, repo, &res); err != nil {
			res.Error = err.Error()
		}
		rep.Repos = append(rep.Repos, res)
	}
	return rep, nil
}

// shadowName names a bundle by machine and path, since two machines keep a repo at one path and must not share a file.
func shadowName(host, repo string) string {
	repo = filepath.Clean(repo)
	sum := sha256.Sum256([]byte(repo))
	return strings.ToLower(host) + "-" + filepath.Base(repo) + "-" + hex.EncodeToString(sum[:4]) + ".bundle"
}

func shadowOne(ctx context.Context, cfg ArchiveConfig, env []string, stateDir, repo string, res *ShadowResult) error {
	name := shadowName(shortHost(), repo)
	path := filepath.Join(stateDir, "shadows", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("bank: shadow dir: %w", err)
	}
	if _, err := bankGit(ctx, repo, "bundle", "create", path, "--all"); err != nil {
		return err
	}
	if _, err := bankGit(ctx, repo, "bundle", "verify", path); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("bank: stat shadow bundle: %w", err)
	}
	res.Bundle, res.Bytes = path, info.Size()
	for _, remote := range []string{cfg.CacheRemote, cfg.Remote} {
		if strings.TrimSpace(remote) == "" {
			continue
		}
		dst := joinRemote(remote, "shadows/"+name)
		if _, err := runRclone(ctx, cfg, env, "rclone", "copyto", path, dst); err != nil {
			return err
		}
		if err := verifyRemoteFile(ctx, cfg, env, "rclone", dst, info.Size()); err != nil {
			return err
		}
	}
	return nil
}
