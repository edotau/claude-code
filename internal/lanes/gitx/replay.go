package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/proc"
)

const replayRef = "refs/heads/_lanes_replay"

// Replay replays base..tip onto onto via git replay --ref-action=print without updating refs.
func (r *Runner) Replay(ctx context.Context, onto, base, tip string) (newTip string, conflict bool, err error) {
	if !r.replaySupported(ctx) {
		return "", false, errReplayUnsupported
	}
	out, err := r.Write(ctx, "replay", "--ref-action=print", "--ref="+replayRef, "--onto", onto, base+".."+tip)
	if err != nil {
		if code, ok := exitCode(err); ok && code == 1 && ctx.Err() == nil {
			return "", true, nil
		}
		return "", false, err
	}
	oid, err := parseReplayUpdate(string(out), onto)
	if err != nil {
		return "", false, err
	}
	return oid, false, nil
}

// errReplayUnsupported sends callers to ReplayFallback; git before replay --ref-action (2.43) exits 1 like a conflict.
var errReplayUnsupported = errors.New("git replay --ref-action unavailable in this git")

var replayProbe struct {
	once sync.Once
	ok   bool
}

// replaySupported probes `git replay -h` once per process; usage that names --ref-action means Replay can run.
func (r *Runner) replaySupported(ctx context.Context) bool {
	replayProbe.once.Do(func() {
		out, _ := proc.CombinedOutputCapped(r.Command(ctx, true, "replay", "-h"))
		replayProbe.ok = strings.Contains(string(out), "--ref-action")
	})
	return replayProbe.ok
}

func parseReplayUpdate(out, onto string) (string, error) {
	var last string
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "update" {
			return "", fmt.Errorf("git replay: unexpected output line %q", line)
		}
		last = fields[2]
	}
	if last != "" {
		return last, nil
	}
	return onto, nil
}

// ReplayFallback replays commits in base..tip onto onto using merge-tree + commit-tree.
func (r *Runner) ReplayFallback(ctx context.Context, onto, base, tip string) (newTip string, conflict bool, err error) {
	cur, err := r.RevParse(ctx, onto+"^{commit}")
	if err != nil {
		return "", false, err
	}
	commits, err := r.revListLinear(ctx, base, tip)
	if err != nil {
		return "", false, err
	}
	for _, c := range commits {
		next, conflicted, err := r.replayOneCommit(ctx, cur, c)
		if err != nil || conflicted {
			return "", conflicted, err
		}
		cur = next
	}
	return cur, false, nil
}

func (r *Runner) revListLinear(ctx context.Context, base, tip string) ([]string, error) {
	out, err := r.Read(ctx, "rev-list", "--reverse", "--topo-order", "--no-merges", base+".."+tip)
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(string(out))
	if text == "" {
		return nil, nil
	}
	return strings.Split(text, "\n"), nil
}

func (r *Runner) replayOneCommit(ctx context.Context, cur, commitOID string) (string, bool, error) {
	parent, err := r.commitParent(ctx, commitOID)
	if err != nil {
		return "", false, err
	}
	res, err := r.MergeTree(ctx, parent, cur, commitOID)
	if err != nil {
		return "", false, err
	}
	if !res.Clean {
		return "", true, nil
	}
	curTree, err := r.RevParse(ctx, cur+"^{tree}")
	if err == nil && res.TreeOID == curTree {
		return cur, false, nil
	}
	next, err := r.commitTreeFrom(ctx, res.TreeOID, cur, commitOID)
	return next, false, err
}

func (r *Runner) commitParent(ctx context.Context, commitOID string) (string, error) {
	out, err := r.Read(ctx, "rev-list", "--parents", "-n", "1", commitOID)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return "", fmt.Errorf("git rev-list --parents %s: empty output", commitOID)
	}
	if len(fields) > 1 {
		return fields[1], nil
	}
	// Root commit has no parent; use the empty tree as the merge base.
	emptyTree, err := r.Read(ctx, "hash-object", "-t", "tree", "/dev/null")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(emptyTree)), nil
}

type commitMeta struct {
	authorName, authorEmail, authorDate          string
	committerName, committerEmail, committerDate string
	body                                         []byte
}

func (r *Runner) readCommitMeta(ctx context.Context, commitOID string) (commitMeta, error) {
	out, err := r.Read(ctx, "log", "-1", "--format=%an%x00%ae%x00%aI%x00%cn%x00%ce%x00%cI%x00%B", commitOID)
	if err != nil {
		return commitMeta{}, err
	}
	parts := bytes.SplitN(out, []byte{0}, 7)
	if len(parts) < 7 {
		return commitMeta{}, fmt.Errorf("git log %s: malformed metadata", commitOID)
	}
	return commitMeta{
		authorName:     string(parts[0]),
		authorEmail:    string(parts[1]),
		authorDate:     string(parts[2]),
		committerName:  string(parts[3]),
		committerEmail: string(parts[4]),
		committerDate:  string(parts[5]),
		body:           parts[6],
	}, nil
}

func (r *Runner) commitTreeFrom(ctx context.Context, treeOID, parentOID, srcCommitOID string) (string, error) {
	meta, err := r.readCommitMeta(ctx, srcCommitOID)
	if err != nil {
		return "", err
	}
	cmd := r.Command(ctx, false, "commit-tree", treeOID, "-p", parentOID)
	cmd.Env = slices.Concat(cmd.Env, []string{
		"GIT_AUTHOR_NAME=" + meta.authorName,
		"GIT_AUTHOR_EMAIL=" + meta.authorEmail,
		"GIT_AUTHOR_DATE=" + meta.authorDate,
		"GIT_COMMITTER_NAME=" + meta.committerName,
		"GIT_COMMITTER_EMAIL=" + meta.committerEmail,
		"GIT_COMMITTER_DATE=" + meta.committerDate,
	})
	cmd.Stdin = bytes.NewReader(meta.body)
	out, err := proc.CombinedOutputCapped(cmd)
	if err != nil {
		return "", wrapGitErr([]string{"commit-tree", treeOID}, out, err)
	}
	return strings.TrimSpace(string(out)), nil
}
