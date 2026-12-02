// Package review stores review verdicts in per-patch-id Git refs.
package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// VerdictRefPrefix is the Git ref namespace storing per-patch-id review verdicts.
const VerdictRefPrefix = "refs/lanes-review/"

// Verdict records the outcome of a review round for a specific patch-id.
type Verdict struct {
	PatchID      string    `json:"patch_id"`
	Clean        bool      `json:"clean"`
	Round        int       `json:"round"`
	Reviewers    []string  `json:"reviewers,omitempty"`
	FindingsOpen int       `json:"findings_open"`
	RecordedAt   time.Time `json:"recorded_at"`
	CommitOID    string    `json:"commit_oid,omitempty"`
}

// Store reads and writes review verdicts in a Git repository's refs.
type Store struct {
	Dir string
}

// NewStore returns a review verdict store rooted at dir.
func NewStore(dir string) *Store {
	return &Store{Dir: dir}
}

// PatchID computes the stable patch-id of base..tip, or "" when the diff is empty.
func (s *Store) PatchID(ctx context.Context, base, tip string) (string, error) {
	if base == "" || tip == "" {
		return "", errors.New("review: base and tip are required")
	}
	diff, err := s.runGit(ctx, false, nil, "diff", "--binary", base+".."+tip)
	if err != nil {
		return "", fmt.Errorf("review diff: %w", err)
	}
	if len(bytes.TrimSpace(diff)) == 0 {
		return "", nil
	}
	out, err := s.runGit(ctx, false, diff, "patch-id", "--stable")
	if err != nil {
		return "", fmt.Errorf("review patch-id: %w", err)
	}
	fields := bytes.Fields(out)
	if len(fields) == 0 {
		return "", nil
	}
	return string(fields[0]), nil
}

// Record stores v as a JSON blob pointed to by VerdictRefPrefix + slug(v.PatchID).
func (s *Store) Record(ctx context.Context, commitOID string, v Verdict) error {
	slug := patchRefSlug(v.PatchID)
	if slug == "" {
		return errors.New("review: verdict patch-id is required")
	}
	if v.CommitOID == "" {
		v.CommitOID = commitOID
	}
	if v.RecordedAt.IsZero() {
		v.RecordedAt = time.Now().UTC()
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("review marshal verdict: %w", err)
	}
	out, err := s.runGit(ctx, true, raw, "hash-object", "-w", "--stdin")
	if err != nil {
		return fmt.Errorf("review write verdict blob: %w", err)
	}
	blobOID := strings.TrimSpace(string(out))
	refName := VerdictRefPrefix + slug
	if err := refs.UpdateDirect(ctx, s.Dir, refs.Update{Op: refs.OpUpdate, Ref: refName, NewOID: blobOID}); err != nil {
		return fmt.Errorf("review update verdict ref: %w", err)
	}
	return nil
}

// Recorded looks up the verdict stored for patchID, returning (zero, false, nil) if none exists.
func (s *Store) Recorded(ctx context.Context, patchID string) (Verdict, bool, error) {
	slug := patchRefSlug(patchID)
	if slug == "" {
		return Verdict{}, false, nil
	}
	refName := VerdictRefPrefix + slug
	out, err := s.runGit(ctx, false, nil, "cat-file", "blob", refName)
	if err == nil {
		return decodeVerdict(out)
	}
	if ctx.Err() == nil && isMissingRefErr(err) {
		if _, symErr := s.runGit(ctx, false, nil, "symbolic-ref", "-q", refName); symErr != nil {
			var ge *gitError
			var ee *exec.ExitError
			if errors.As(symErr, &ge) && errors.As(symErr, &ee) && ee.ExitCode() == 1 && ge.stderr == "" {
				return Verdict{}, false, nil
			}
			return Verdict{}, false, fmt.Errorf("review resolve verdict ref: %w", symErr)
		}
	}
	return Verdict{}, false, fmt.Errorf("review read verdict ref: %w", err)
}

func isMissingRefErr(err error) bool {
	var ge *gitError
	var ee *exec.ExitError
	if !errors.As(err, &ge) || !errors.As(err, &ee) {
		return false
	}
	return strings.Contains(strings.ToLower(ge.stderr), "not a valid object name")
}

func decodeVerdict(raw []byte) (Verdict, bool, error) {
	var v Verdict
	if err := json.Unmarshal(raw, &v); err != nil {
		return Verdict{}, false, fmt.Errorf("review decode verdict: %w", err)
	}
	return v, true, nil
}

func patchRefSlug(patchID string) string {
	if strings.TrimSpace(patchID) == "" {
		return ""
	}
	slug := refs.TargetSlug(patchID)
	if slug == "HEAD" && strings.TrimSpace(patchID) != "HEAD" {
		return ""
	}
	return slug
}

// RecordedForRange computes PatchID(base, tip) and returns any recorded verdict for it.
func (s *Store) RecordedForRange(ctx context.Context, base, tip string) (Verdict, bool, error) {
	patchID, err := s.PatchID(ctx, base, tip)
	if err != nil || patchID == "" {
		return Verdict{}, false, err
	}
	return s.Recorded(ctx, patchID)
}

func (s *Store) runGit(ctx context.Context, write bool, stdin []byte, args ...string) ([]byte, error) {
	var full []string
	if s.Dir != "" {
		full = append(full, "-C", s.Dir)
	}
	if write {
		full = append(full, "-c", "core.filesRefLockTimeout=1000", "-c", "gc.auto=0")
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	env := append(proc.GitEnv(), "LC_ALL=C")
	if !write {
		env = append(env, "GIT_OPTIONAL_LOCKS=0")
	}
	cmd.Env = env
	cmd.WaitDelay = proc.ExecWaitDelay
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, &gitError{args: full, err: err, stderr: strings.TrimSpace(errb.String())}
	}
	return out.Bytes(), nil
}

type gitError struct {
	args   []string
	err    error
	stderr string
}

func (e *gitError) Error() string {
	return fmt.Sprintf("git %s: %v: %s", strings.Join(e.args, " "), e.err, e.stderr)
}

func (e *gitError) Unwrap() error { return e.err }
