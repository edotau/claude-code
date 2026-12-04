package loop

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/statefile"
)

const (
	LedgerPattern = "reviews/*.json"
	WriterPackage = "github.com/edotau/claude-code/internal/flow/review/loop"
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
	PatchID   string     `json:"patch_id"`
	Judgments []Judgment `json:"judgments"`
	Notes     []string   `json:"notes,omitempty"`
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
	for i, round := range ledger.Rounds {
		if round.N != i+1 {
			return errors.New("review ledger: round numbers must be contiguous")
		}
		if err := validRound(round, ledger.Bar); err != nil {
			return err
		}
	}
	return nil
}

func validRound(round subagents.ReviewRound, bar status.Severity) error {
	if !round.Verdict.IsValid() {
		return errors.New("review ledger: unknown round verdict")
	}
	if err := validEvidence(round); err != nil {
		return err
	}
	inferred := judge(round, bar)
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
	case status.ReviewerNotRun:
		if judgment.FindingsOpen != nil || judgment.Verdict != status.ReviewUnjudged {
			return errors.New("review ledger: not_run cannot carry a judgment or finding count")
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

func openLedger(cfg Config, patchID string) (Ledger, error) {
	ledger, exists, err := ReadLedger(cfg.StateDir, patchID)
	if err != nil {
		return ledger, err
	}
	if exists && (ledger.Repo != cfg.Repo || ledger.Bar != cfg.Bar) {
		return ledger, errors.New("review ledger: repository or severity bar differs from existing review")
	}
	if !exists {
		at := time.Now().UTC()
		id := ids.RunID("run-" + at.Format("20060102T150405.000") + "-" + patchID[:6])
		ledger.PatchID = patchID
		ledger.Review = subagents.Review{Schema: 1, ID: id}
		ledger.Trace = subagents.Trace{Run: id, Order: id.Order("review"), Stage: id.Order("review").Stage("review")}
	}
	ledger.Repo, ledger.Base, ledger.Head = cfg.Repo, cfg.Base, cfg.Head
	ledger.Bar, ledger.Cap = cfg.Bar, cfg.Rounds
	return ledger, nil
}

// recordReceipt is advisory: its failure is retained in the ledger without changing SHIP or gating landing.
func recordReceipt(ctx context.Context, cfg Config, ledger *Ledger) {
	payload, err := json.Marshal(ledger.Review)
	if err == nil {
		err = writeReceipt(ctx, cfg.Repo, ledger.PatchID, payload)
	}
	if err != nil {
		ledger.Notes = append(ledger.Notes, "advisory review receipt not recorded: "+err.Error())
	}
}

func writeReceipt(ctx context.Context, repo, patchID string, payload []byte) error {
	for range 3 {
		old, _, err := refs.ReadRef(ctx, repo, refs.ReviewRef(patchID))
		if err != nil {
			return err
		}
		_, err = refs.WriteReview(ctx, repo, patchID, payload, old)
		if !errors.Is(err, refs.ErrConflict) {
			return err
		}
	}
	return fmt.Errorf("review receipt: %w", refs.ErrConflict)
}
