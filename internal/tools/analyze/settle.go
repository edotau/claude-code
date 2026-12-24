package analyze

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// keptVerdict is the one gate verdict that leaves a round's edit in the working tree.
const keptVerdict = "IMPROVED"

// SnapshotIn names the checkout to record.
type SnapshotIn struct {
	Root string `json:"root"`
}

// SnapshotOut is the git tree holding the working tree's files, uncommitted and untracked ones included.
type SnapshotOut struct {
	Tree string `json:"tree"`
}

// SettleIn is one round's edit: the tree before it, the files the worker says it changed, and the gate's verdict.
type SettleIn struct {
	Root         string   `json:"root"`
	StateDir     string   `json:"state_dir"`
	Suite        string   `json:"suite"`
	Tree         string   `json:"tree"`
	ChangedFiles []string `json:"changed_files"`
	Verdict      string   `json:"verdict"`
	Optimize     *bool    `json:"optimize,omitempty"`
}

// SettleOut says what became of the edit; Left holds files that changed meanwhile and were not the worker's.
type SettleOut struct {
	Kept     bool     `json:"kept"`
	Reverted []string `json:"reverted"`
	Left     []string `json:"left"`
	Patch    string   `json:"patch"`
	Summary  string   `json:"summary"`
}

// Snapshot writes the working tree as a git tree through a private index, so the real index and files are untouched.
func Snapshot(ctx context.Context, in SnapshotIn) (SnapshotOut, error) {
	tree, err := snapshotTree(ctx, paths.RepoRootOrDir(in.Root))
	return SnapshotOut{Tree: tree}, err
}

func snapshotTree(ctx context.Context, root string) (string, error) {
	dir, err := os.MkdirTemp("", "bench-snapshot-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	env, err := prepareSnapshotIndex(ctx, root, filepath.Join(dir, "index"))
	if err != nil {
		return "", err
	}
	for _, args := range [][]string{{"add", "-A"}, {"write-tree"}} {
		res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Args: args, Env: env})
		if err != nil {
			return "", fmt.Errorf("snapshot: git %s: %s", args[0], tailProcOutput(res, err))
		}
		if args[0] == "write-tree" {
			return strings.TrimSpace(string(res.Stdout)), nil
		}
	}
	return "", errors.New("snapshot: no tree written")
}

// prepareSnapshotIndex copies the git index keeping its mtime for racy-git and refreshes assume-unchanged files.
func prepareSnapshotIndex(ctx context.Context, root, index string) ([]string, error) {
	current, err := proc.Git(ctx, root, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return nil, err
	}
	var indexTime time.Time
	if info, err := os.Stat(current); err == nil {
		indexTime = info.ModTime()
		raw, err := os.ReadFile(current)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(index, raw, 0o600); err != nil {
			return nil, err
		}
	}
	env := append(os.Environ(), "GIT_INDEX_FILE="+index)
	listed, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Args: []string{"ls-files", "-v", "-z"}, Env: env})
	if err != nil {
		return nil, fmt.Errorf("snapshot: git ls-files: %s", tailProcOutput(listed, err))
	}
	if assumed := assumedUnchangedStdin(listed.Stdout); assumed != "" {
		cleared, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Env: env,
			Args: []string{"update-index", "--no-assume-unchanged", "-z", "--stdin"}, Stdin: strings.NewReader(assumed)})
		if err != nil {
			return nil, fmt.Errorf("snapshot: git update-index: %s", tailProcOutput(cleared, err))
		}
		indexTime = time.Unix(1, 0)
	}
	if !indexTime.IsZero() {
		_ = os.Chtimes(index, indexTime, indexTime)
	}
	return env, nil
}

// assumedUnchangedStdin extracts NUL-delimited paths whose git ls-files -v tag is lowercase (CE_VALID).
func assumedUnchangedStdin(raw []byte) string {
	var b strings.Builder
	for entry := range strings.SplitSeq(string(raw), "\x00") {
		if len(entry) > 2 && entry[1] == ' ' && entry[0] >= 'a' && entry[0] <= 'z' {
			b.WriteString(entry[2:])
			b.WriteByte(0)
		}
	}
	return b.String()
}

// Settle keeps an edit the gate proved better; any other verdict, or none, saves the edit as a patch and undoes it.
func Settle(ctx context.Context, in SettleIn) (SettleOut, error) {
	out := SettleOut{Reverted: []string{}, Left: []string{}}
	if in.Optimize != nil && !*in.Optimize {
		out.Kept, out.Summary = true, "no optimization requested"
		return out, nil
	}
	root := paths.RepoRootOrDir(in.Root)
	now, err := snapshotTree(ctx, root)
	if err != nil {
		return out, err
	}
	changed, err := treeDelta(ctx, root, in.Tree, now)
	if err != nil {
		return out, err
	}
	if in.Verdict == keptVerdict {
		out.Kept, out.Summary = true, fmt.Sprintf("kept %d changed files", len(changed))
		return out, nil
	}
	var undo []string
	for _, file := range changed {
		if slices.ContainsFunc(in.ChangedFiles, func(f string) bool { return repoRelative(root, f) == file }) {
			undo = append(undo, file)
		} else {
			out.Left = append(out.Left, file)
		}
	}
	verdict := in.Verdict
	if verdict == "" {
		verdict = "no verdict"
	}
	out.Summary = fmt.Sprintf("%s: undid %d files, left %d the worker did not report", verdict, len(undo), len(out.Left))
	if len(undo) == 0 {
		return out, nil
	}
	if out.Patch, err = saveRejected(ctx, root, in, now, undo); err != nil {
		return out, err
	}
	if err := restoreFiles(ctx, root, in.Tree, undo); err != nil {
		return out, fmt.Errorf("%w; the edit is saved in %s", err, out.Patch)
	}
	out.Reverted = undo
	return out, nil
}

func treeDelta(ctx context.Context, root, before, after string) ([]string, error) {
	if before == "" {
		return nil, errors.New("settle: no snapshot to compare with")
	}
	return proc.GitNUL(ctx, root, "diff-tree", "-r", "-z", "--name-only", "--no-renames", before, after)
}

// repoRelative maps a worker's path, absolute or relative, to git's slash form under root.
func repoRelative(root, file string) string {
	if filepath.IsAbs(file) {
		if rel, err := filepath.Rel(root, file); err == nil {
			file = rel
		}
	}
	return filepath.ToSlash(filepath.Clean(file))
}

func saveRejected(ctx context.Context, root string, in SettleIn, now string, files []string) (string, error) {
	args := []string{"--literal-pathspecs", "diff", "--binary", "--no-renames", "--no-ext-diff", "--no-textconv",
		"--src-prefix=a/", "--dst-prefix=b/", in.Tree, now, "--"}
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Args: append(args, files...)})
	if err != nil {
		return "", fmt.Errorf("settle: git diff: %s", tailProcOutput(res, err))
	}
	stateDir := in.StateDir
	if strings.TrimSpace(stateDir) == "" {
		stateDir = paths.StateDir()
	}
	name := "rejected-" + time.Now().UTC().Format("20060102T150405.000") + ".patch"
	path := filepath.Join(stateDir, "benchmarks", sanitizeSuiteName(in.Suite, nil), name)
	return path, fsx.WriteAtomic(path, res.Stdout, 0o600)
}

// restoreFiles gives files their content in tree back and removes the ones tree does not hold.
func restoreFiles(ctx context.Context, root, tree string, files []string) error {
	args := append([]string{"--literal-pathspecs", "ls-tree", "-r", "-z", "--name-only", "--full-tree", tree, "--"}, files...)
	held, err := proc.GitNUL(ctx, root, args...)
	if err != nil {
		return err
	}
	if len(held) > 0 {
		if err := checkoutTreeFiles(ctx, root, tree, held); err != nil {
			return err
		}
	}
	for _, file := range files {
		if !slices.Contains(held, file) {
			if err := os.Remove(filepath.Join(root, filepath.FromSlash(file))); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// checkoutTreeFiles writes held paths from tree via a private index so assume-unchanged and staged files stay intact.
func checkoutTreeFiles(ctx context.Context, root, tree string, held []string) error {
	dir, err := os.MkdirTemp("", "bench-restore-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	env := append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
	if res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Args: []string{"read-tree", tree}, Env: env}); err != nil {
		return fmt.Errorf("restore: git read-tree: %s", tailProcOutput(res, err))
	}
	stdin := strings.NewReader(strings.Join(held, "\x00") + "\x00")
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Args: []string{"checkout-index", "-f", "-z", "--stdin"}, Env: env, Stdin: stdin})
	if err != nil {
		return fmt.Errorf("restore: git checkout-index: %s", tailProcOutput(res, err))
	}
	return nil
}
