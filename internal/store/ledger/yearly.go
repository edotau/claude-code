package ledger

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// logFile is one JSONL file of the ledger and the cursor key that tracks how far the index has read it.
type logFile struct {
	path, source string
}

// yearlyPath names the file a row of year lives in: ledger.jsonl holds ledger-<yyyy>.jsonl beside it.
func yearlyPath(logPath string, year int) string {
	ext := filepath.Ext(logPath)
	return fmt.Sprintf("%s-%04d%s", strings.TrimSuffix(logPath, ext), year, ext)
}

// appendPath is where a row is appended: a store with a log writes by the row's own UTC year.
func (s *Store) appendPath(ts time.Time) string {
	if s.logPath == "" {
		return ""
	}
	return yearlyPath(s.logPath, ts.UTC().Year())
}

// logFiles lists the single-file ledger first, then every yearly file in year order, so old ledgers keep reading.
func (s *Store) logFiles() ([]logFile, error) {
	files := []logFile{{path: s.logPath, source: LedgerCursorSource}}
	ext := filepath.Ext(s.logPath)
	stem := strings.TrimSuffix(s.logPath, ext)
	// The directory is read, not globbed: a path holding "[" or "*" would never match its own pattern.
	entries, err := os.ReadDir(filepath.Dir(s.logPath))
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("ledger: list yearly files: %w", err) // a skipped year would index as if it were empty
	}
	var yearly []string
	for _, e := range entries {
		year, isYearly := strings.CutPrefix(strings.TrimSuffix(e.Name(), ext), filepath.Base(stem)+"-")
		if _, err := strconv.Atoi(year); isYearly && err == nil && len(year) == 4 && strings.HasSuffix(e.Name(), ext) {
			yearly = append(yearly, filepath.Join(filepath.Dir(s.logPath), e.Name()))
		}
	}
	slices.Sort(yearly)
	for _, path := range yearly {
		files = append(files, logFile{path: path, source: LedgerCursorSource + ":" + filepath.Base(path)})
	}
	return files, nil
}
