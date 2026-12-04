package refs

import (
	"context"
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
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/statefile"
)

// receiptTries bounds CAS retries when another writer replaces the same receipt ref concurrently.
const receiptTries = 4

// LedgerPattern is the state-relative path this package appends receipts to (R42 writer registry).
const LedgerPattern = "lanes/*/landed-*.jsonl"

// WriterPackage is the import path registered as the writer of LedgerPattern.
const WriterPackage = "github.com/edotau/claude-code/internal/flow/lane/refs"

// RegisterWriters records this package's state writes in the explicit writer manifest.
func RegisterWriters(m *statefile.WriterManifest) { m.Register(WriterPackage, LedgerPattern) }

// WriteLandedRef points refs/lanes/<lane>/landed at noteJSON once commitSHA is confirmed as a commit.
func WriteLandedRef(ctx context.Context, repoRoot string, lane ids.LaneName, commitSHA string,
	noteJSON []byte) (string, error) {
	return writeReceiptRef(ctx, repoRoot, lane, LandedRef(lane), commitSHA, noteJSON)
}

// WriteEjectedRef points refs/lanes/<lane>/ejected at noteJSON once commitSHA (the ejected tip) is confirmed.
func WriteEjectedRef(ctx context.Context, repoRoot string, lane ids.LaneName, commitSHA string,
	noteJSON []byte) (string, error) {
	return writeReceiptRef(ctx, repoRoot, lane, EjectedRef(lane), commitSHA, noteJSON)
}

// writeReceiptRef replaces the newest receipt: a re-landed lane keeps one ref while the ledger keeps every row.
func writeReceiptRef(ctx context.Context, repoRoot string, lane ids.LaneName, ref, commitSHA string,
	noteJSON []byte) (string, error) {
	if !lane.IsValid() {
		return "", fmt.Errorf("receipt: invalid lane name %q", lane)
	}
	if _, err := gitx.RevParse(ctx, repoRoot, commitSHA+"^{commit}"); err != nil {
		return "", fmt.Errorf("receipt %s: %q is not a commit: %w", ref, commitSHA, err)
	}
	for range receiptTries {
		old, _, err := ReadRef(ctx, repoRoot, ref)
		if err != nil {
			return "", err
		}
		oid, err := WriteJSON(ctx, repoRoot, ref, noteJSON, old)
		if !errors.Is(err, ErrStale) {
			return oid, err
		}
	}
	return "", fmt.Errorf("receipt %s: %d concurrent replacements: %w", ref, receiptTries, ErrStale)
}

// RecordReceipt writes receipt to its landed or ejected ref and appends it to the repository's monthly ledger.
func RecordReceipt(ctx context.Context, repoRoot, stateDir string, receipt subagents.LandReceipt) error {
	if receipt.Schema == 0 {
		receipt.Schema = 1
	}
	if receipt.At.IsZero() {
		receipt.At = time.Now().UTC()
	}
	if err := validReceipt(receipt); err != nil {
		return err
	}
	payload, err := marshalJSON(receipt)
	if err != nil {
		return err
	}
	switch receipt.Result {
	case status.LandLanded:
		_, err = WriteLandedRef(ctx, repoRoot, receipt.Lane, receipt.AfterOID, payload)
	case status.LandEjected:
		_, err = WriteEjectedRef(ctx, repoRoot, receipt.Lane, receipt.TipOID, payload)
	default:
		return fmt.Errorf("receipt for %s: result %q is not landed or ejected", receipt.Lane, receipt.Result)
	}
	if err != nil {
		return err
	}
	return AppendLedger(repoRoot, stateDir, receipt)
}

// ReadReceipt decodes the receipt on ref; ok is false when the lane has none.
func ReadReceipt(ctx context.Context, repoRoot, ref string) (subagents.LandReceipt, bool, error) {
	var receipt subagents.LandReceipt
	_, ok, err := ReadJSON(ctx, repoRoot, ref, &receipt)
	return receipt, ok, err
}

// LedgerPath is <stateDir>/lanes/<repo>/landed-YYYYMM.jsonl for the receipt month in UTC.
func LedgerPath(stateDir, repoName string, at time.Time) string {
	return filepath.Join(stateDir, "lanes", repoName, "landed-"+at.UTC().Format("200601")+".jsonl")
}

// AppendLedger adds one terminal receipt row to the untracked monthly log; receipts are never written as Markdown.
func AppendLedger(repoRoot, stateDir string, receipt subagents.LandReceipt) error {
	return AppendReceipt(stateDir, repoRoot, receipt)
}

// ScanLedger streams one month of receipts for repoName; a missing month yields no rows.
func ScanLedger(stateDir, repoName string, month time.Time, fn func(subagents.LandReceipt) error) error {
	if !directoryName(repoName) {
		return fmt.Errorf("invalid repository directory name %q", repoName)
	}
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	path := LedgerPath(stateDir, repoName, month)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return statefile.ScanJSONL(path, fn)
}

// WriteReview stores a review verdict payload on refs/lanes-review/<patchID> by CAS from oldSHA ("" to create).
func WriteReview(ctx context.Context, repoRoot, patchID string, verdictJSON []byte, oldSHA string) (string, error) {
	if !isHex(patchID) {
		return "", fmt.Errorf("write review: patch-id %q is not hex", patchID)
	}
	return WriteJSON(ctx, repoRoot, ReviewRef(patchID), verdictJSON, oldSHA)
}

// ReadReview decodes the verdict stored for patchID into dst; it is advisory and never gates landing.
func ReadReview(ctx context.Context, repoRoot, patchID string, dst any) (string, bool, error) {
	if !isHex(patchID) {
		return "", false, fmt.Errorf("read review: patch-id %q is not hex", patchID)
	}
	return ReadJSON(ctx, repoRoot, ReviewRef(patchID), dst)
}

func isHex(s string) bool {
	if len(s) < 7 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func marshalJSON(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("marshal ref payload: %w", err)
	}
	return data, nil
}

// RepoName derives a shared directory name from the common git directory, not the linked lane's basename.
func RepoName(repo string) (string, error) {
	common, err := paths.GitCommonDir(repo)
	if err != nil {
		return "", err
	}
	name := strings.TrimSuffix(filepath.Base(common), ".git")
	if filepath.Base(common) == ".git" {
		name = filepath.Base(filepath.Dir(common))
	}
	if !directoryName(name) {
		return "", fmt.Errorf("cannot derive repository name from %q", common)
	}
	return name, nil
}

func directoryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

// ReceiptPath returns the M7 monthly ledger location; stateDir defaults to paths.StateDir().
func ReceiptPath(stateDir, repo string, at time.Time) (string, error) {
	name, err := RepoName(repo)
	if err != nil {
		return "", err
	}
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	return LedgerPath(stateDir, name, at), nil
}

// AppendReceipt can retry a ledger append independently of the authoritative ref CAS.
func AppendReceipt(stateDir, repo string, receipt subagents.LandReceipt) error {
	if err := validReceipt(receipt); err != nil {
		return err
	}
	path, err := ReceiptPath(stateDir, repo, receipt.At)
	if err != nil {
		return err
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	return fsx.AppendLine(path, data, 0o600)
}

func validReceipt(receipt subagents.LandReceipt) error {
	if receipt.Schema != 1 || !receipt.Lane.IsValid() || !receipt.Result.Terminal() || receipt.At.IsZero() {
		return errors.New("invalid terminal lane receipt")
	}
	return nil
}

// WriteLanded records a typed terminal receipt with an explicit expected previous OID.
func WriteLanded(ctx context.Context, repo string, receipt subagents.LandReceipt, oldSHA string) (string, error) {
	return writeTerminal(ctx, repo, receipt, status.LandLanded, oldSHA)
}

// WriteEjected records a typed ejection without requiring review evidence.
func WriteEjected(ctx context.Context, repo string, receipt subagents.LandReceipt, oldSHA string) (string, error) {
	return writeTerminal(ctx, repo, receipt, status.LandEjected, oldSHA)
}

func writeTerminal(ctx context.Context, repo string, receipt subagents.LandReceipt,
	result status.LandStatus, oldSHA string) (string, error) {
	if err := validReceipt(receipt); err != nil {
		return "", err
	}
	if receipt.Result != result {
		return "", fmt.Errorf("expected %s receipt for %s", result, receipt.Lane)
	}
	ref := LanesPrefix + string(receipt.Lane) + "/" + string(result)
	return WriteJSON(ctx, repo, ref, receipt, oldSHA)
}

// Register declares the receipt format and its state-relative writer paths without global registration.
func Register(registry *statefile.Registry, writers *statefile.WriterManifest) error {
	err := registry.Register(statefile.Format{Name: "lane-receipt", Owner: WriterPackage,
		Kind: statefile.KindLog, Glob: LedgerPattern, Version: 1})
	if err != nil {
		return err
	}
	RegisterWriters(writers)
	return nil
}
