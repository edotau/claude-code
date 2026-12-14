package bank

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

const (
	// DefaultHandoffMaxAge is how long session handoffs stay in memory/handoffs/ before rotating to archive/.
	DefaultHandoffMaxAge = 14 * 24 * time.Hour
	// DefaultHistoryMaxBytes caps sessionHistory.md before older ## sections rotate into monthly archive files.
	DefaultHistoryMaxBytes = 32 * 1024
)

// RotateOptions configures local memory bank rotation before archival offload or meditation.
type RotateOptions struct {
	HandoffMaxAge   time.Duration
	HistoryMaxBytes int
	DryRun          bool
}

// RotateReport summarizes rotated handoffs, rotated sessionHistory sections, and loose root notes.
type RotateReport struct {
	DryRun                 bool     `json:"dry_run,omitempty"`
	HandoffsRotated        int      `json:"handoffs_rotated,omitempty"`
	HandoffsBytes          int64    `json:"handoffs_bytes,omitempty"`
	HistorySectionsRotated int      `json:"history_sections_rotated,omitempty"`
	HistoryArchiveFiles    []string `json:"history_archive_files,omitempty"`
	MisplacedRootNotes     []string `json:"misplaced_root_notes,omitempty"`
}

// RotateBank moves aged handoffs into archive/handoffs/, rotates sessionHistory.md overflow into monthly archive
// files, and reports loose root markdown notes without ever splitting or moving topic notes.
func RotateBank(bankDir string, now time.Time, opts RotateOptions) (RotateReport, error) {
	if opts.HandoffMaxAge <= 0 {
		opts.HandoffMaxAge = DefaultHandoffMaxAge
	}
	if opts.HistoryMaxBytes <= 0 {
		opts.HistoryMaxBytes = DefaultHistoryMaxBytes
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rep := RotateReport{DryRun: opts.DryRun}
	var err error
	if rep.HandoffsRotated, rep.HandoffsBytes, err = rotateHandoffs(bankDir, now, opts.HandoffMaxAge, opts.DryRun); err != nil {
		return rep, err
	}
	n, size, err := rotatePlanHandoffs(bankDir, now, opts.HandoffMaxAge, opts.DryRun)
	rep.HandoffsRotated += n
	rep.HandoffsBytes += size
	if err != nil {
		return rep, err
	}
	if rep.HistorySectionsRotated, rep.HistoryArchiveFiles, err = rotateSessionHistory(bankDir, now, opts.HistoryMaxBytes, opts.DryRun); err != nil {
		return rep, err
	}
	rep.MisplacedRootNotes = scanMisplacedRootNotes(bankDir)
	return rep, nil
}

func rotateHandoffs(bankDir string, now time.Time, maxAge time.Duration, dryRun bool) (int, int64, error) {
	srcDir := filepath.Join(bankDir, "handoffs")
	entries, err := os.ReadDir(srcDir)
	if os.IsNotExist(err) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("bank: read handoffs dir: %w", err)
	}
	dstDir := filepath.Join(bankDir, "archive", "handoffs")
	cutoff := now.Add(-maxAge)
	var count int
	var total int64
	for _, e := range entries {
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			continue
		}
		if dryRun {
			count++
			total += info.Size()
			continue
		}
		if err := os.MkdirAll(dstDir, 0o755); err != nil {
			return count, total, fmt.Errorf("bank: create archive handoffs dir: %w", err)
		}
		dst := uniqueArchiveTarget(dstDir, e.Name(), info.ModTime())
		if err := movePreserveModTime(filepath.Join(srcDir, e.Name()), dst, info.ModTime()); err != nil {
			return count, total, err
		}
		count++
		total += info.Size()
	}
	return count, total, nil
}

// rotatePlanHandoffs archives retired plans/<repo>/handoffs files older than maxAge; open handoffs never move.
func rotatePlanHandoffs(bankDir string, now time.Time, maxAge time.Duration, dryRun bool) (int, int64, error) {
	cutoff := now.Add(-maxAge)
	var count int
	var total int64
	for _, rel := range planHandoffs(bankDir) {
		src := resolveRel(bankDir, rel)
		info, err := os.Stat(src)
		if err != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			continue
		}
		raw, err := os.ReadFile(src)
		if err != nil || !retiredHandoff(rel, string(raw)) {
			continue
		}
		if !dryRun {
			dstDir := filepath.Join(filepath.Dir(filepath.Dir(src)), "archive", "handoffs")
			if err := os.MkdirAll(dstDir, 0o755); err != nil {
				return count, total, fmt.Errorf("bank: create archive handoffs dir: %w", err)
			}
			dst := uniqueArchiveTarget(dstDir, filepath.Base(src), info.ModTime())
			if err := movePreserveModTime(src, dst, info.ModTime()); err != nil {
				return count, total, err
			}
		}
		count++
		total += info.Size()
	}
	return count, total, nil
}

func uniqueArchiveTarget(dir, name string, mod time.Time) string {
	dst := filepath.Join(dir, name)
	if _, err := os.Lstat(dst); os.IsNotExist(err) {
		return dst
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	base := fmt.Sprintf("%s-%d", stem, mod.UTC().Unix())
	for n := 0; ; n++ {
		cand := filepath.Join(dir, base+ext)
		if n > 0 {
			cand = filepath.Join(dir, fmt.Sprintf("%s-%d%s", base, n, ext))
		}
		if _, err := os.Lstat(cand); os.IsNotExist(err) {
			return cand
		}
	}
}

func movePreserveModTime(src, dst string, mod time.Time) error {
	if err := os.Rename(src, dst); err == nil {
		return os.Chtimes(dst, mod, mod)
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("bank: open %s: %w", src, err)
	}
	data, readErr := io.ReadAll(in)
	_ = in.Close()
	if readErr != nil {
		return fmt.Errorf("bank: read %s: %w", src, readErr)
	}
	if err := fsx.WriteAtomic(dst, data, 0o644); err != nil {
		return fmt.Errorf("bank: write %s: %w", dst, err)
	}
	if err := os.Chtimes(dst, mod, mod); err != nil {
		return fmt.Errorf("bank: chtimes %s: %w", dst, err)
	}
	return os.Remove(src)
}

func rotateSessionHistory(bankDir string, now time.Time, maxBytes int, dryRun bool) (int, []string, error) {
	path := filepath.Join(bankDir, "sessionHistory.md")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) || len(raw) <= maxBytes {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, fmt.Errorf("bank: read sessionHistory.md: %w", err)
	}
	header, sections := splitHistorySections(string(raw))
	if len(sections) <= 1 {
		return 0, nil, nil
	}
	kept, rotated := partitionHistorySections(header, sections, maxBytes)
	if len(rotated) == 0 {
		return 0, nil, nil
	}
	byMonth := groupHistoryByMonth(rotated, now)
	months := make([]string, 0, len(byMonth))
	for m := range byMonth {
		months = append(months, m)
	}
	slices.Sort(months)
	files := make([]string, 0, len(months))
	for _, m := range months {
		files = append(files, filepath.Join("archive", "sessionHistory-"+m+".md"))
	}
	if dryRun {
		return len(rotated), files, nil
	}
	if err := writeHistoryRotation(bankDir, path, header, kept, months, byMonth); err != nil {
		return 0, nil, err
	}
	return len(rotated), files, nil
}

func splitHistorySections(text string) (string, []string) {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	var fence byte
	var splits []int
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if f := fenceChar(trimmed); f != 0 {
			switch fence {
			case 0:
				fence = f
			case f:
				fence = 0
			}
			continue
		}
		if fence == 0 && strings.HasPrefix(line, "## ") {
			splits = append(splits, i)
		}
	}
	if len(splits) == 0 {
		return normalized, nil
	}
	header := strings.Join(lines[:splits[0]], "\n")
	if header != "" {
		header += "\n"
	}
	sections := make([]string, 0, len(splits))
	for i, start := range splits {
		end := len(lines)
		if i+1 < len(splits) {
			end = splits[i+1]
		}
		sec := strings.TrimRight(strings.Join(lines[start:end], "\n"), "\n") + "\n"
		sections = append(sections, sec)
	}
	return header, sections
}

func fenceChar(trimmed string) byte {
	if strings.HasPrefix(trimmed, "```") {
		return '`'
	}
	if strings.HasPrefix(trimmed, "~~~") {
		return '~'
	}
	return 0
}

// partitionHistorySections keeps newest sections within maxBytes, respecting either newest-first or oldest-first order.
func partitionHistorySections(header string, sections []string, maxBytes int) (kept, rotated []string) {
	var firstDate, lastDate string
	for _, sec := range sections {
		if d := sectionDatePrefix(sec); d != "" {
			if firstDate == "" {
				firstDate = d
			}
			lastDate = d
		}
	}
	newestFirst := firstDate == "" || lastDate == "" || firstDate >= lastDate
	budget := len(header)
	if newestFirst {
		cut := 1
		budget += len(sections[0]) + 1
		for cut < len(sections) && budget+len(sections[cut])+1 <= maxBytes {
			budget += len(sections[cut]) + 1
			cut++
		}
		return sections[:cut], sections[cut:]
	}
	cut := len(sections) - 1
	budget += len(sections[cut]) + 1
	for cut > 0 && budget+len(sections[cut-1])+1 <= maxBytes {
		cut--
		budget += len(sections[cut]) + 1
	}
	return sections[cut:], sections[:cut]
}

func sectionDatePrefix(section string) string {
	line, _, _ := strings.Cut(section, "\n")
	rest := strings.TrimSpace(strings.TrimPrefix(line, "## "))
	if len(rest) >= 10 && rest[4] == '-' && rest[7] == '-' && isDigits(rest[0:4]) && isDigits(rest[5:7]) && isDigits(rest[8:10]) {
		return rest[:10]
	}
	return ""
}

func isDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func groupHistoryByMonth(sections []string, now time.Time) map[string][]string {
	fallback := now.UTC().Format("2006-01")
	out := map[string][]string{}
	for _, sec := range sections {
		month := fallback
		if d := sectionDatePrefix(sec); len(d) >= 7 {
			month = d[:7]
		}
		out[month] = append(out[month], sec)
	}
	return out
}

func writeHistoryRotation(
	bankDir, historyPath, header string, kept, months []string, byMonth map[string][]string,
) error {
	archiveDir := filepath.Join(bankDir, "archive")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return fmt.Errorf("bank: create archive dir: %w", err)
	}
	for _, m := range months {
		dst := filepath.Join(archiveDir, "sessionHistory-"+m+".md")
		existing, err := os.ReadFile(dst)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("bank: read %s: %w", dst, err)
		}
		var b strings.Builder
		if len(existing) > 0 {
			b.WriteString(strings.TrimRight(string(existing), "\n"))
			b.WriteString("\n\n")
		} else {
			fmt.Fprintf(&b, "# Session History Archive (%s)\n\n", m)
		}
		b.WriteString(strings.Join(byMonth[m], "\n"))
		if err := fsx.WriteAtomic(dst, []byte(b.String()), 0o644); err != nil {
			return fmt.Errorf("bank: write %s: %w", dst, err)
		}
	}
	var out strings.Builder
	out.WriteString(strings.TrimRight(header, "\n"))
	if out.Len() > 0 {
		out.WriteString("\n\n")
	}
	out.WriteString(strings.Join(kept, "\n"))
	return fsx.WriteAtomic(historyPath, []byte(out.String()), 0o644)
}

func scanMisplacedRootNotes(bankDir string) []string {
	entries, err := os.ReadDir(bankDir)
	if err != nil {
		return nil
	}
	exempt := make(map[string]bool, len(starterBankFiles))
	for _, f := range starterBankFiles {
		exempt[f.name] = true
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		if isIndexFile(e.Name()) || exempt[e.Name()] {
			continue
		}
		out = append(out, e.Name())
	}
	slices.Sort(out)
	return out
}
