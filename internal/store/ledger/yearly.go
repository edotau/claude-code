package ledger

import (
	"fmt"
	"path/filepath"
	"slices"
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
func (s *Store) logFiles() []logFile {
	files := []logFile{{path: s.logPath, source: LedgerCursorSource}}
	ext := filepath.Ext(s.logPath)
	stem := strings.TrimSuffix(s.logPath, ext)
	yearly, _ := filepath.Glob(stem + "-[0-9][0-9][0-9][0-9]" + ext)
	slices.Sort(yearly)
	for _, path := range yearly {
		files = append(files, logFile{path: path, source: LedgerCursorSource + ":" + filepath.Base(path)})
	}
	return files
}
