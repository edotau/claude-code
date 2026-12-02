// Package review stores review verdicts in Git notes keyed by stable patch-id.
package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const notesLockTimeout = 5 * time.Second

// NotesRef is the Git notes reference storing review verdicts.
const NotesRef = "refs/notes/lanes-review"

// keyPrefix namespaces patch-ids hashed into synthetic Git note target blobs.
const keyPrefix = "lanes-review-key:"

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

// Store reads and writes review verdicts in a Git repository's notes ref.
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

// Record stores v as a JSON Git note under NotesRef keyed by v.PatchID.
func (s *Store) Record(ctx context.Context, commitOID string, v Verdict) error {
	if v.PatchID == "" {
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
	keyOID, err := s.keyBlobOID(ctx, v.PatchID, true)
	if err != nil {
		return err
	}
	return s.withNotesLock(ctx, func() error {
		if _, err := s.runGit(ctx, true, nil, "notes", "--ref="+NotesRef, "add", "-f", "-m", string(raw), keyOID); err != nil {
			return fmt.Errorf("review record note: %w", err)
		}
		return nil
	})
}

func (s *Store) withNotesLock(ctx context.Context, fn func() error) error {
	out, err := s.runGit(ctx, false, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return fn() // fallback if common git dir is unavailable
	}
	lockPath := filepath.Join(strings.TrimSpace(string(out)), "lanes", "review-notes.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return fmt.Errorf("review notes lock dir: %w", err)
	}
	ran, err := paths.TryFileLock(lockPath, notesLockTimeout, fn)
	if err != nil {
		return err
	}
	if !ran {
		return errors.New("review record note: notes lock busy")
	}
	return nil
}

// Recorded looks up the verdict stored for patchID, returning (zero, false, nil) if none exists.
func (s *Store) Recorded(ctx context.Context, patchID string) (Verdict, bool, error) {
	if patchID == "" {
		return Verdict{}, false, nil
	}
	keyOID, err := s.keyBlobOID(ctx, patchID, false)
	if err != nil {
		return Verdict{}, false, err
	}
	out, err := s.runGit(ctx, false, nil, "notes", "--ref="+NotesRef, "show", keyOID)
	if err != nil {
		if isMissingNote(err) {
			return Verdict{}, false, nil
		}
		return Verdict{}, false, fmt.Errorf("review show note: %w", err)
	}
	var v Verdict
	if err := json.Unmarshal(out, &v); err != nil {
		return Verdict{}, false, fmt.Errorf("review decode note: %w", err)
	}
	return v, true, nil
}

// RecordedForRange computes PatchID(base, tip) and returns any recorded verdict for it.
func (s *Store) RecordedForRange(ctx context.Context, base, tip string) (Verdict, bool, error) {
	patchID, err := s.PatchID(ctx, base, tip)
	if err != nil || patchID == "" {
		return Verdict{}, false, err
	}
	return s.Recorded(ctx, patchID)
}

func (s *Store) keyBlobOID(ctx context.Context, patchID string, write bool) (string, error) {
	args := []string{"hash-object", "--stdin"}
	if write {
		args = []string{"hash-object", "-w", "--stdin"}
	}
	out, err := s.runGit(ctx, write, []byte(keyPrefix+patchID), args...)
	if err != nil {
		return "", fmt.Errorf("review hash key: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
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
	env := proc.GitEnv()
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

func isMissingNote(err error) bool {
	var ge *gitError
	var ee *exec.ExitError
	if !errors.As(err, &ge) || !errors.As(err, &ee) {
		return false
	}
	msg := strings.ToLower(ge.stderr)
	return strings.Contains(msg, "no note found") || strings.Contains(msg, "unable to read") || strings.Contains(msg, "not a valid object")
}
