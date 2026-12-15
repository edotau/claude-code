package review

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

var debtMarkerPattern = regexp.MustCompile(`\b(TODO|FIXME|HACK|XXX)\b`)

// DebtItem scores one file's markers and static findings by Priority = (Impact + Risk) * (6 - Effort).
type DebtItem struct {
	Score       int    `json:"score"`
	File        string `json:"file"`
	Description string `json:"description"`
	Impact      int    `json:"impact"`
	Risk        int    `json:"risk"`
	Effort      int    `json:"effort"`
	Markers     int    `json:"markers"`
	Violations  int    `json:"violations"`
}

// DebtReport summarizes ranked technical-debt hotspots across the target scope.
type DebtReport struct {
	Schema       int        `json:"schema"`
	Repo         string     `json:"repo"`
	FilesScanned int        `json:"files_scanned"`
	Items        []DebtItem `json:"items"`
}

// ScanDebt collects TODO/FIXME/HACK/XXX markers and graph.OpCheck violations across targets and ranks hotspots.
func ScanDebt(ctx context.Context, q graph.Querier, root string, targets []string) (DebtReport, error) {
	files, err := collectDebtFiles(root, targets)
	if err != nil {
		return DebtReport{}, err
	}
	markers := map[string]int{}
	for _, rel := range files {
		if ctx.Err() != nil {
			return DebtReport{}, ctx.Err()
		}
		if n := countDebtMarkers(filepath.Join(root, filepath.FromSlash(rel))); n > 0 {
			markers[rel] = n
		}
	}
	viols := collectGraphViolations(ctx, q, root, files)
	items := scoreDebtItems(markers, viols)
	return DebtReport{Schema: 1, Repo: root, FilesScanned: len(files), Items: items}, nil
}

func collectDebtFiles(root string, targets []string) ([]string, error) {
	roots := targets
	if len(roots) == 0 {
		roots = []string{"."}
	}
	seen := map[string]bool{}
	var out []string
	for _, target := range roots {
		abs := target
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(root, target)
		}
		err := filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
			return visitDebtEntry(root, p, d, walkErr, seen, &out)
		})
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(out)
	return out, nil
}

func visitDebtEntry(root, p string, d fs.DirEntry, walkErr error, seen map[string]bool, out *[]string) error {
	if walkErr != nil {
		return walkErr
	}
	if d.IsDir() {
		switch d.Name() {
		case ".git", "vendor", "node_modules", "state", "bin", ".cache":
			return filepath.SkipDir
		}
		return nil
	}
	if !isDebtSourceExt(filepath.Ext(p)) {
		return nil
	}
	rel, err := filepath.Rel(root, p)
	if err != nil || strings.HasPrefix(rel, "..") {
		return nil
	}
	slash := filepath.ToSlash(rel)
	if !seen[slash] {
		seen[slash] = true
		*out = append(*out, slash)
	}
	return nil
}

func isDebtSourceExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".py", ".rs", ".sh", ".md":
		return true
	default:
		return false
	}
}

func countDebtMarkers(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	count := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if debtMarkerPattern.MatchString(sc.Text()) {
			count++
		}
	}
	return count
}

func collectGraphViolations(ctx context.Context, q graph.Querier, root string, files []string) map[string]int {
	out := map[string]int{}
	if q == nil {
		return out
	}
	allowed := make(map[string]bool, len(files))
	for _, f := range files {
		allowed[f] = true
	}
	res, err := q.Query(ctx, graph.Query{Op: graph.OpCheck, Root: root}.Normalized())
	if err != nil || res.Check == nil {
		return out
	}
	for _, v := range res.Check.Violations {
		rel := filepath.ToSlash(strings.TrimPrefix(v.File, "./"))
		if allowed[rel] {
			out[rel]++
		}
	}
	return out
}

func scoreDebtItems(markers, viols map[string]int) []DebtItem {
	keys := map[string]bool{}
	for k := range markers {
		keys[k] = true
	}
	for k := range viols {
		keys[k] = true
	}
	items := make([]DebtItem, 0, len(keys))
	for file := range keys {
		m, v := markers[file], viols[file]
		impact := min(5, max(1, v*2+m))
		risk := min(5, max(1, v*2+(m+1)/2))
		effort := min(5, max(1, (m+v+1)/2))
		desc := fmt.Sprintf("%d marker(s), %d graph check finding(s)", m, v)
		items = append(items, DebtItem{
			Score:       (impact + risk) * (6 - effort),
			File:        file,
			Description: desc,
			Impact:      impact,
			Risk:        risk,
			Effort:      effort,
			Markers:     m,
			Violations:  v,
		})
	}
	slices.SortFunc(items, func(a, b DebtItem) int {
		if a.Score != b.Score {
			return b.Score - a.Score
		}
		return strings.Compare(a.File, b.File)
	})
	return items
}
