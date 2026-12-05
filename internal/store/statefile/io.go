package statefile

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// maxLineBytes bounds a single JSONL record so one corrupt line cannot exhaust memory.
const maxLineBytes = 4 << 20

// ReadJSON reads path and decodes it as the named format, migrating older schema versions in memory.
func ReadJSON[T any](r *Registry, name, path string) (T, error) {
	var v T
	raw, err := os.ReadFile(path)
	if err != nil {
		return v, fmt.Errorf("read %q: %w", path, err)
	}
	if _, err := r.Decode(name, raw, &v); err != nil {
		return v, fmt.Errorf("read %q: %w", path, err)
	}
	return v, nil
}

// WriteJSON encodes v as the named format and atomically replaces path with it.
func WriteJSON(r *Registry, name, path string, v any, perm os.FileMode) error {
	data, err := r.Encode(name, v)
	if err != nil {
		return fmt.Errorf("write %q: %w", path, err)
	}
	if err := fsx.WriteAtomic(path, data, perm); err != nil {
		return fmt.Errorf("write %q: %w", path, err)
	}
	return nil
}

// AppendJSONL marshals v onto one line and appends it to path under an advisory lock.
func AppendJSONL(path string, v any, perm os.FileMode) error {
	line, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("append %q: marshal: %w", path, err)
	}
	if len(line) > maxLineBytes {
		return fmt.Errorf("append %q: record of %d bytes exceeds %d", path, len(line), maxLineBytes)
	}
	return fsx.AppendLine(path, line, perm)
}

// AppendJSONLBatch marshals values as newline-delimited JSON and appends the entire batch in one locked write.
func AppendJSONLBatch[T any](path string, values []T, perm os.FileMode) error {
	if len(values) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for i, v := range values {
		line, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("append %q[%d]: marshal: %w", path, i, err)
		}
		if len(line) > maxLineBytes {
			return fmt.Errorf("append %q[%d]: record of %d bytes exceeds %d", path, i, len(line), maxLineBytes)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return fsx.AppendLine(path, buf.Bytes(), perm)
}

// ScanJSONL streams path one record at a time, skipping blank lines; an error from fn stops the scan unwrapped.
func ScanJSONL[T any](path string, fn func(T) error) (err error) {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("scan %q: %w", path, err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64<<10), maxLineBytes+len("\r\n"))
	for lineNo := 1; scanner.Scan(); lineNo++ {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var v T
		if err := json.Unmarshal(line, &v); err != nil {
			return fmt.Errorf("scan %q line %d: %w", path, lineNo, err)
		}
		if err := fn(v); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan %q: %w", path, err)
	}
	return nil
}
