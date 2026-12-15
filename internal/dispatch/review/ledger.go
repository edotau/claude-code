package review

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/store/statefile"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

const (
	LedgerPattern = "reviews/*.json"
	WriterPackage = "github.com/edotau/claude-code/internal/dispatch/review"
)

// Judgment adds nullable counts absent from core.ReviewerRun; not_run always has a JSON null findings_open.
type Judgment struct {
	subagents.ReviewerRun
	Round        int                  `json:"round"`
	Family       string               `json:"family"`
	Lens         string               `json:"lens"`
	FindingsOpen *int                 `json:"findings_open"`
	Verdict      status.ReviewVerdict `json:"verdict"`
	Error        string               `json:"error,omitempty"`
}

// Ledger keeps the shared Review wire shape plus execution evidence and advisory receipt diagnostics.
type Ledger struct {
	subagents.Review
	PatchID      string     `json:"patch_id"`
	CommonDir    string     `json:"common_dir,omitempty"`
	Judgments    []Judgment `json:"judgments"`
	Notes        []string   `json:"notes,omitempty"`
	Supersedes   string     `json:"supersedes,omitempty"`
	SupersededBy string     `json:"superseded_by,omitempty"`
}

// Register is explicit wiring for the versioned format and R42 writer manifest; there is no init registration.
func Register(registry *statefile.Registry, writers *statefile.WriterManifest) error {
	if err := registry.Register(statefile.Format{Name: "review-ledger", Owner: WriterPackage,
		Kind: statefile.KindRecord, Glob: LedgerPattern, Version: 1}); err != nil {
		return err
	}
	writers.Register(WriterPackage, LedgerPattern)
	return nil
}

func ledgerPath(stateDir, patchID string) (string, error) {
	if len(patchID) != 40 && len(patchID) != 64 || strings.ToLower(patchID) != patchID {
		return "", errors.New("review ledger: invalid patch ID")
	}
	if _, err := hex.DecodeString(patchID); err != nil {
		return "", fmt.Errorf("review ledger: invalid patch ID: %w", err)
	}
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	return filepath.Join(stateDir, "reviews", patchID+".json"), nil
}

// LedgersByOwner returns the ledgers owned by ref, oldest update first, joining errors from undecodable files.
func LedgersByOwner(stateDir string, ref ids.TaskRef) ([]Ledger, error) {
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	files, err := filepath.Glob(filepath.Join(stateDir, LedgerPattern))
	if err != nil {
		return nil, err
	}
	var out []Ledger
	var errs []error
	for _, file := range files {
		patchID := strings.TrimSuffix(filepath.Base(file), ".json")
		if strings.HasSuffix(patchID, "-loop") {
			continue
		}
		ledger, exists, err := ReadLedger(stateDir, patchID)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", file, err))
			continue
		}
		if exists && ledger.Trace.Owner == ref {
			out = append(out, ledger)
		}
	}
	slices.SortFunc(out, func(a, b Ledger) int { return a.Updated.Compare(b.Updated) })
	return out, errors.Join(errs...)
}

func withLedgerLock(stateDir, patchID string, update func() error) error {
	path, err := ledgerPath(stateDir, patchID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsx.WithFileLock(path+".lock", update)
}

// ReadLedger reports missing ledgers separately; unsupported schemas and corrupt evidence are not treated as empty.
func ReadLedger(stateDir, patchID string) (Ledger, bool, error) {
	var ledger Ledger
	path, err := ledgerPath(stateDir, patchID)
	if err != nil {
		return ledger, false, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ledger, false, nil
	}
	if err != nil {
		return ledger, false, fmt.Errorf("read review ledger: %w", err)
	}
	if err := json.Unmarshal(data, &ledger); err != nil {
		return ledger, true, fmt.Errorf("decode review ledger: %w", err)
	}
	if ledger.PatchID != patchID {
		return ledger, true, errors.New("review ledger patch ID disagrees with filename")
	}
	return ledger, true, validLedger(ledger)
}

// WriteLedger atomically replaces a complete ledger; the owner serializes concurrent runs for the same patch ID.
func WriteLedger(stateDir string, ledger Ledger) error {
	path, err := ledgerPath(stateDir, ledger.PatchID)
	if err != nil {
		return err
	}
	if err := validLedger(ledger); err != nil {
		return err
	}
	data, err := json.MarshalIndent(ledger, "", "  ")
	if err != nil {
		return fmt.Errorf("encode review ledger: %w", err)
	}
	return fsx.WriteAtomic(path, append(data, '\n'), 0o600)
}

func validLedger(ledger Ledger) error {
	if ledger.Schema != 1 || !ledger.ID.IsValid() || !ledger.Bar.IsValid() {
		return errors.New("review ledger: invalid schema, run ID or severity bar")
	}
	for _, judgment := range ledger.Judgments {
		if err := validJudgment(judgment); err != nil {
			return err
		}
	}
	settled := settledIDs(ledger.Settled)
	for i, round := range ledger.Rounds {
		if round.N != i+1 {
			return errors.New("review ledger: round numbers must be contiguous")
		}
		if err := validRound(round, ledger.Bar, settled); err != nil {
			return err
		}
	}
	return nil
}

func validRound(round subagents.ReviewRound, bar status.Severity, settled map[ids.FindingID]bool) error {
	if !round.Verdict.IsValid() {
		return errors.New("review ledger: unknown round verdict")
	}
	if err := validEvidence(round); err != nil {
		return err
	}
	inferred := judgeRound(round, bar, settled)
	if inferred == status.ReviewUnjudged && round.Verdict != status.ReviewUnjudged {
		return errors.New("review ledger: zero judged reviewers require an unjudged round")
	}
	if inferred != status.ReviewShip && round.Verdict == status.ReviewShip {
		return errors.New("review ledger: findings or unjudged shards cannot become SHIP")
	}
	return nil
}

func validEvidence(round subagents.ReviewRound) error {
	for _, reviewer := range round.Reviewers {
		if !reviewer.Status.IsValid() {
			return errors.New("review ledger: unknown reviewer status")
		}
	}
	for _, finding := range round.Findings {
		if !finding.Severity.IsValid() || !finding.Resolution.IsValid() {
			return errors.New("review ledger: invalid finding severity or resolution")
		}
	}
	return nil
}

func validJudgment(judgment Judgment) error {
	switch judgment.Status {
	case status.ReviewerNotRun, status.ReviewerHedged:
		if judgment.FindingsOpen != nil || judgment.Verdict != status.ReviewUnjudged {
			return errors.New("review ledger: not_run and hedged cannot carry a judgment or finding count")
		}
	case status.ReviewerJudged:
		if judgment.Verdict != status.ReviewShip && judgment.Verdict != status.ReviewFixRequired {
			return errors.New("review ledger: judged reviewer requires a parsed verdict")
		}
		if judgment.FindingsOpen == nil || *judgment.FindingsOpen < 0 {
			return errors.New("review ledger: judged reviewer requires a finding count")
		}
	default:
		return errors.New("review ledger: unknown reviewer status")
	}
	return nil
}

// gitCommonDir returns the repository's canonical shared git directory, or "" if unavailable.
func gitCommonDir(repo string) string {
	if c, err := paths.GitCommonDir(repo); err == nil {
		return c
	}
	return ""
}

// sameReviewRepo reports whether ledger and repo belong to the same git repository, including removed worktrees.
func sameReviewRepo(ledger Ledger, repo string) bool {
	if ledger.Repo == repo {
		return true
	}
	if cb := gitCommonDir(repo); cb != "" {
		if ledger.CommonDir != "" && ledger.CommonDir == cb {
			return true
		}
		if ca := gitCommonDir(ledger.Repo); ca != "" && ca == cb {
			return true
		}
	}
	if _, err := os.Stat(ledger.Repo); errors.Is(err, os.ErrNotExist) {
		return removedWorktreeMatchesRepo(ledger.Repo, repo)
	}
	return false
}

func removedWorktreeMatchesRepo(gone, live string) bool {
	cleanGone := filepath.ToSlash(filepath.Clean(gone))
	cleanLive := filepath.ToSlash(filepath.Clean(live))
	if strings.HasPrefix(cleanGone, cleanLive+"/.claude/worktrees/") {
		return true
	}
	repoDir := filepath.Dir(filepath.Clean(gone))
	if filepath.Base(filepath.Dir(repoDir)) == "worktrees" {
		want := paths.RepoName(live)
		return want != "" && filepath.Base(repoDir) == want
	}
	return false
}

// rebarLedger updates ledger.Bar and re-judges prior decided rounds against the new severity bar.
func rebarLedger(ledger *Ledger, bar status.Severity) {
	if ledger.Bar == bar {
		return
	}
	ledger.Bar = bar
	settled := settledIDs(ledger.Settled)
	hasPriorOpen := false
	for i := range ledger.Rounds {
		r := &ledger.Rounds[i]
		if r.Verdict != status.ReviewUnjudged {
			v := judgeRound(*r, bar, settled)
			if v == status.ReviewShip && roundInterrupted(ledger.Notes, r.N) {
				v = status.ReviewUnjudged
			} else if v == status.ReviewShip && hasPriorOpen {
				v = status.ReviewFixRequired
			}
			r.Verdict = v
		}
		hasPriorOpen = hasPriorOpen || roundHasOpen(*r, bar, settled)
	}
}

func roundHasOpen(r subagents.ReviewRound, bar status.Severity, settled map[ids.FindingID]bool) bool {
	for _, f := range r.Findings {
		if !settled[f.ID] && f.Resolution == status.ResolutionOpen && f.Severity.AtLeast(bar) {
			return true
		}
	}
	return false
}

func roundInterrupted(notes []string, n int) bool {
	prefix := fmt.Sprintf("round %d interrupted:", n)
	for _, note := range notes {
		if strings.HasPrefix(note, prefix) {
			return true
		}
	}
	return false
}

func openLedger(cfg Config, patchID string) (Ledger, error) {
	ledger, exists, err := ReadLedger(cfg.StateDir, patchID)
	if err != nil {
		return ledger, err
	}
	if exists && !cfg.Bar.IsValid() {
		return ledger, errors.New("review ledger: unknown severity bar")
	}
	if exists && !sameReviewRepo(ledger, cfg.Repo) {
		if err := setAside(cfg.StateDir, ledger); err != nil {
			return ledger, err
		}
		ledger, exists = Ledger{}, false
	}
	if !exists {
		at := time.Now().UTC()
		id := ids.RunID("run-" + at.Format("20060102T150405.000") + "-" + patchID[:6])
		ledger.PatchID = patchID
		ledger.Review = subagents.Review{Schema: 1, ID: id}
		ledger.Trace = subagents.Trace{Run: id, Order: id.Order("review"), Stage: id.Order("review").Stage("review"), Owner: cfg.Owner}
	}
	if ledger.Trace.Owner == "" {
		ledger.Trace.Owner = cfg.Owner
	}
	ledger.Repo, ledger.Base, ledger.Head = cfg.Repo, cfg.Base, cfg.Head
	ledger.CommonDir = cmp.Or(gitCommonDir(cfg.Repo), ledger.CommonDir)
	rebarLedger(&ledger, cfg.Bar)
	ledger.Cap = cfg.Rounds
	return ledger, nil
}

// setAside keeps another repository's ledger of the same patch beside the live one, so this repository starts its own.
func setAside(stateDir string, ledger Ledger) error {
	path, err := ledgerPath(stateDir, ledger.PatchID)
	if err != nil {
		return err
	}
	dir := filepath.Join(filepath.Dir(path), "other")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	name := ledger.PatchID + "-" + textx.ShortHash([]byte(cmp.Or(ledger.CommonDir, ledger.Repo)), 12) + ".json"
	return withLedgerLock(stateDir, ledger.PatchID, func() error { return os.Rename(path, filepath.Join(dir, name)) })
}

func writeReceipt(ctx context.Context, repo, patchID string, payload []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for range 3 {
		old, _, err := gitx.ReadRef(ctx, repo, gitx.ReviewRef(patchID))
		if err != nil {
			return err
		}
		_, err = gitx.WriteReview(ctx, repo, patchID, payload, old)
		if !errors.Is(err, gitx.ErrConflict) {
			return err
		}
	}
	return fmt.Errorf("review receipt: %w", gitx.ErrConflict)
}

// RenderReviewTree displays the latest review round as a timed visual span tree.
func RenderReviewTree(w io.Writer, review subagents.Review) {
	theme := ansi.ThemeFor(w)
	if len(review.Rounds) == 0 {
		ansi.RenderSpanTree(w, theme, []*ansi.SpanNode{{Label: string(review.ID), Kind: "review", Status: "warn", Detail: "no rounds"}})
		return
	}
	rd := review.Rounds[len(review.Rounds)-1]
	var maxMS float64
	for _, rr := range rd.Reviewers {
		if rr.DurationMS > maxMS {
			maxMS = rr.DurationMS
		}
	}
	rootDetail := fmt.Sprintf("bar:%s  verdict:%s  findings:%d", review.Bar, rd.Verdict, len(rd.Findings))
	if tok := review.Usage.TotalTokens(); tok > 0 {
		rootDetail += fmt.Sprintf("  tokens:%d", tok)
	}
	root := &ansi.SpanNode{
		Label: string(review.ID), Kind: fmt.Sprintf("round-%d/%s", rd.N, rd.Phase), Status: string(rd.Verdict),
		DurationMS: maxMS, Detail: rootDetail,
	}
	for _, rr := range rd.Reviewers {
		detail := cmp.Or(rr.Route.DisplayModel(), "static")
		if tok := rr.Usage.TotalTokens(); tok > 0 {
			detail += fmt.Sprintf("  %dtok", tok)
		}
		root.Children = append(root.Children, &ansi.SpanNode{
			Label: string(rr.Step), Kind: rr.Shard, Status: reviewerSpanStatus(rr.Status),
			DurationMS: rr.DurationMS, Detail: detail,
		})
	}
	for _, f := range rd.Findings {
		spanStatus := findingSpanStatus(f.Severity, review.Bar)
		if f.Resolution == status.ResolutionFix {
			spanStatus = "ok"
		}
		root.Children = append(root.Children, &ansi.SpanNode{
			Label: fmt.Sprintf("%s:%d", f.File, f.Line), Kind: string(f.Severity),
			Status: spanStatus, Detail: textx.Truncate(f.Claim, 64),
		})
	}
	ansi.RenderSpanTree(w, theme, []*ansi.SpanNode{root})
}

func findingSpanStatus(sev, bar status.Severity) string {
	if !sev.AtLeast(bar) {
		return "skip"
	}
	if sev == status.SeverityCritical {
		return "fail"
	}
	return "warn"
}

func reviewerSpanStatus(s status.ReviewerStatus) string {
	if s == status.ReviewerJudged {
		return "ok"
	}
	return "warn"
}
