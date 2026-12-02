// Package adapter is the thin integration layer between Lanes v2 and the agent harnesses.
package adapter

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/sweep"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/vault"
)

// EngineEnv is the vault toggle selecting the lanes engine, mirroring WORKTREE_MODE.
const EngineEnv = "LANES_ENGINE"

const (
	createRetries = 3
	readyPoll     = 25 * time.Millisecond
)

func engineIs(mode string) bool {
	val, set := os.LookupEnv(EngineEnv)
	if !set {
		_ = vault.View(func(tx *vault.Tx) error {
			if v, ok := tx.Get(vault.Env, EngineEnv); ok {
				val = v
			}
			return nil
		})
	}
	return strings.EqualFold(strings.TrimSpace(val), mode)
}

// EngineV2Enabled reports whether the v2 engine is selected.
func EngineV2Enabled() bool { return engineIs("v2") }

// ShadowEnabled reports whether v2 runs in shadow mode beside the legacy engine.
func ShadowEnabled() bool { return engineIs("shadow") }

// CreateInput is the WorktreeCreate payload.
type CreateInput struct {
	Name, Branch, WorktreePath, CWD, SessionID, BaseRef string
}

// CreateOutput is what WorktreeCreate reports back to the harness.
type CreateOutput struct {
	Path, Branch string
	Port         int
	Meta         lane.Meta
}

// openStore opens the store at the first directory that holds a repository.
func openStore(dirs ...string) (*lane.Store, error) {
	var first error
	for _, d := range dirs {
		if d == "" {
			continue
		}
		s, err := lane.OpenStore(d)
		if err == nil {
			return s, nil
		}
		if first == nil {
			first = err
		}
	}
	if first == nil {
		first = errors.New("adapter: no directory to open a lane store")
	}
	return nil, first
}

func randSuffix() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func defaultLaneName(in CreateInput) string {
	if name := strings.TrimSpace(in.Name); name != "" {
		return name
	}
	if wt := strings.TrimSpace(in.WorktreePath); wt != "" {
		if base := filepath.Base(filepath.Clean(wt)); base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	return "lane-" + randSuffix()
}

// HandleCreate provisions a lane and runs CoW seeding synchronously so files exist before CLI exit.
func HandleCreate(ctx context.Context, in CreateInput, log io.Writer) (CreateOutput, error) {
	name := defaultLaneName(in)
	store, err := openStore(in.CWD, paths.ConfigDir())
	if err != nil {
		return CreateOutput{}, err
	}
	opt := lane.CreateOptions{
		Name: name, Branch: in.Branch, BaseRef: in.BaseRef,
		Session: in.SessionID, SyncSeed: true, Log: log,
	}
	meta, err := store.Create(ctx, opt)
	for try := 0; try < createRetries && err != nil && ctx.Err() == nil; try++ {
		if log != nil {
			fmt.Fprintf(log, "lane-create: %v; taking a unique name\n", err)
		}
		opt.Name, opt.Branch = name+"-"+randSuffix(), "" // R38: an overlap takes a unique name
		meta, err = store.Create(ctx, opt)
	}
	if err != nil {
		return CreateOutput{}, err
	}
	return CreateOutput{Path: meta.Path, Branch: meta.Branch, Port: meta.Port, Meta: meta}, nil
}

// RemoveInput is the WorktreeRemove payload.
type RemoveInput struct {
	WorktreePath, CWD   string
	Force, DeleteBranch bool
	IsInUse             func(string) (string, error)
}

// HandleRemove sweeps only the named lane, releasing self or stale managed locks only after safety checks pass.
func HandleRemove(ctx context.Context, in RemoveInput) (sweep.SweepResult, error) {
	store, err := openStore(in.CWD, in.WorktreePath, paths.ConfigDir())
	if err != nil {
		return sweep.SweepResult{}, err
	}
	rw := refs.NewWriter(store.MainDir)
	defer func() { _ = rw.Close() }()
	return sweep.Sweep(ctx, rw, sweep.SweepOptions{
		MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir,
		TargetRef: mainRef(ctx, store), Force: in.Force, DeleteBranches: in.DeleteBranch,
		CallerPID: os.Getpid(),
		OnlyNames: []string{filepath.Base(filepath.Clean(in.WorktreePath))}, IsInUse: in.IsInUse,
	})
}

func mainRef(ctx context.Context, s *lane.Store) string {
	if out, err := s.Git.Read(ctx, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		if b := strings.TrimSpace(string(out)); b != "" {
			return b
		}
	}
	return "HEAD"
}

// HarnessSpec describes one agent launch inside a lane.
type HarnessSpec struct {
	Agent, WorkDir string
	Lane           lane.Meta
	Argv           []string
	WaitReady      time.Duration
	ExtraEnv       map[string]string
}

// WaitReady polls for readyPath until timeout; absence after timeout or cancel is not an error (R40).
func WaitReady(ctx context.Context, readyPath string, timeout time.Duration) error {
	if readyPath == "" || timeout <= 0 {
		return nil
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(readyPoll)
	defer tick.Stop()
	for {
		if _, err := os.Stat(readyPath); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-deadline.C:
			return nil
		case <-tick.C:
		}
	}
}

// BuildLaunchCmd builds the harness command in the lane with LANE_* exported, leaving os.Environ untouched.
func BuildLaunchCmd(ctx context.Context, spec HarnessSpec) (*exec.Cmd, error) {
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("adapter: empty argv for agent %q", spec.Agent)
	}
	if spec.Lane.Path == "" {
		return nil, fmt.Errorf("adapter: lane %q has no path", spec.Lane.Name)
	}
	cmd := exec.CommandContext(ctx, spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = cmp.Or(spec.WorkDir, spec.Lane.Path)
	env := slices.Clone(os.Environ())
	env = append(env,
		"LANE_NAME="+spec.Lane.Name,
		"LANE_PATH="+spec.Lane.Path,
		"LANE_BRANCH="+spec.Lane.Branch,
		"LANE_BASE="+spec.Lane.Base,
		"LANE_PORT="+strconv.Itoa(spec.Lane.Port),
		"LANE_AGENT="+spec.Agent,
	)
	for k, v := range spec.ExtraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	return cmd, nil
}
