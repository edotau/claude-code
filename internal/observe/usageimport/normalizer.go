package usageimport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/store/ledger"
)

// SchemaVersion is the ledger UsageRow version; maxLineBytes caps a JSONL line at 8 MiB; readerBufSize is the buffer.
const (
	SchemaVersion = ledger.SchemaVersion
	maxLineBytes  = 8 * 1024 * 1024
	readerBufSize = 64 * 1024
)

// Cursor tracks the byte offset and modification time of an imported usage file.
type Cursor struct {
	Path    string `json:"path"`
	Offset  int64  `json:"offset"`
	MtimeNS int64  `json:"mtime_ns"`
}

// ParseResult holds normalized usage rows and the updated file cursor position.
type ParseResult struct {
	Rows       []meter.UsageRow `json:"rows"`
	NextOffset int64            `json:"next_offset"`
	MtimeNS    int64            `json:"mtime_ns"`
	Skipped    int              `json:"skipped"`
}

// Normalizer discovers and incrementally parses vendor usage transcripts into meter.UsageRow records.
type Normalizer interface {
	Name() string
	Discover(ctx context.Context) ([]string, error)
	ParseFile(ctx context.Context, path string, fromOffset int64) (ParseResult, error)
}

// lineHandler processes a single complete JSONL line at lineOffset and returns rows or ok=false if skipped.
type lineHandler func(lineOffset int64, line []byte) (rows []meter.UsageRow, recognized bool, malformed bool)

// rowID computes a deterministic, idempotent UsageRow ID from the normalizer name, file path, and key.
func rowID(source, path, key string) string {
	payload := source + "\x00" + filepath.Clean(path) + "\x00" + key
	return source + ":" + fsx.SHA256Bytes([]byte(payload))
}

// discoverFiles walks existing root directories and returns sorted, deduplicated file paths matching keep.
func discoverFiles(ctx context.Context, roots []string, keep func(rel string, d fs.DirEntry) bool) ([]string, error) {
	var out []string
	for _, root := range roots {
		if root == "" {
			continue
		}
		files, err := discoverRoot(ctx, root, keep)
		if err != nil {
			return nil, err
		}
		out = append(out, files...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func discoverRoot(ctx context.Context, root string, keep func(rel string, d fs.DirEntry) bool) ([]string, error) {
	info, err := os.Stat(root)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat %q: %w", root, err)
	}
	var found []string
	walkErr := fsx.Walk(root, nil, func(rel string, d fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() || !keep(rel, d) {
			return nil
		}
		found = append(found, filepath.Join(root, filepath.FromSlash(rel)))
		return nil
	})
	if errors.Is(walkErr, fs.ErrNotExist) {
		return nil, nil
	}
	return found, walkErr
}

// parseDocument reads a whole JSON document as one record, or hands a malformed one to asLines.
func parseDocument(
	ctx context.Context, path string,
	record func(session string, doc []byte) (rows []meter.UsageRow, handled, malformed bool),
	asLines func() (ParseResult, error),
) (ParseResult, error) {
	if err := ctx.Err(); err != nil {
		return ParseResult{}, err
	}
	file, info, err := openAndStat(path)
	if err != nil {
		return ParseResult{}, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxLineBytes))
	if err != nil {
		return ParseResult{}, err
	}
	res := ParseResult{NextOffset: info.Size(), MtimeNS: info.ModTime().UnixNano()}
	doc := bytes.TrimSpace(data)
	if len(doc) == 0 {
		return res, nil
	}
	rows, _, malformed := record(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)), doc)
	if malformed {
		return asLines()
	}
	res.Rows = rows
	return res, nil
}

// parseJSONLFile scans lines from fromOffset (0 if out of range); replay feeds earlier lines to fn unreported.
func parseJSONLFile(
	ctx context.Context,
	path string,
	fromOffset int64,
	replay bool,
	fn lineHandler,
) (ParseResult, error) {
	file, info, err := openAndStat(path)
	if err != nil {
		return ParseResult{}, err
	}
	defer func() { _ = file.Close() }()

	size := info.Size()
	mtimeNS := info.ModTime().UnixNano()
	if fromOffset < 0 || fromOffset > size {
		fromOffset = 0
	}
	if fromOffset == size {
		return ParseResult{NextOffset: size, MtimeNS: mtimeNS}, nil
	}
	start := fromOffset
	if replay {
		start = 0
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return ParseResult{}, fmt.Errorf("seek %q to %d: %w", path, start, err)
	}
	return scanLines(ctx, bufio.NewReaderSize(file, readerBufSize), start, fromOffset, mtimeNS, fn)
}

func openAndStat(path string) (*os.File, fs.FileInfo, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %q: %w", path, err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, fmt.Errorf("stat %q: %w", path, err)
	}
	return file, info, nil
}

func scanLines(
	ctx context.Context,
	reader *bufio.Reader,
	startOffset int64,
	emitFrom int64,
	mtimeNS int64,
	fn lineHandler,
) (ParseResult, error) {
	res := ParseResult{NextOffset: emitFrom, MtimeNS: mtimeNS}
	offset := startOffset
	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		raw, rawLen, tooLong, err := readBoundedLine(reader, maxLineBytes)
		if rawLen == 0 && errors.Is(err, io.EOF) {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return res, err
		}
		into := &res
		if offset < emitFrom {
			into = &ParseResult{}
		}
		advance, stop := consumeLine(into, offset, raw, rawLen, tooLong, errors.Is(err, io.EOF), fn)
		offset += advance
		res.NextOffset = max(offset, emitFrom)
		if stop || errors.Is(err, io.EOF) {
			break
		}
	}
	return res, nil
}

func consumeLine(
	res *ParseResult,
	offset int64,
	raw []byte,
	rawLen int64,
	tooLong bool,
	atEOF bool,
	fn lineHandler,
) (advance int64, stop bool) {
	hasNewline := len(raw) > 0 && raw[len(raw)-1] == '\n'
	if tooLong {
		res.Skipped++
		if !hasNewline && atEOF {
			return 0, true
		}
		return rawLen, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return rawLen, false
	}
	if !hasNewline && atEOF && !json.Valid(trimmed) {
		return 0, true
	}
	rows, recognized, malformed := fn(offset, trimmed)
	if malformed {
		res.Skipped++
	} else if recognized {
		res.Rows = append(res.Rows, rows...)
	}
	return rawLen, false
}

// readBoundedLine reads until '\n' or EOF, capping buffered memory at limit bytes and draining any excess.
func readBoundedLine(r *bufio.Reader, limit int) (line []byte, rawLen int64, tooLong bool, err error) {
	frag, err := r.ReadSlice('\n')
	rawLen = int64(len(frag))
	if !errors.Is(err, bufio.ErrBufferFull) {
		out := append([]byte(nil), frag...)
		return out, rawLen, len(out) > limit, err
	}
	buf := append([]byte(nil), frag...)
	for errors.Is(err, bufio.ErrBufferFull) {
		frag, err = r.ReadSlice('\n')
		rawLen += int64(len(frag))
		if !tooLong && len(buf)+len(frag) <= limit {
			buf = append(buf, frag...)
		} else {
			tooLong = true
			if len(frag) > 0 && frag[len(frag)-1] == '\n' {
				buf = append(buf[:0], '\n')
			}
		}
	}
	return buf, rawLen, tooLong, err
}

func parseTimestamp(raw any, fallback time.Time) time.Time {
	switch v := raw.(type) {
	case string:
		if ts, ok := parseTimeString(strings.TrimSpace(v)); ok {
			return ts
		}
	case float64:
		if ts, ok := parseEpochFloat(v); ok {
			return ts
		}
	case json.Number:
		if ts, ok := parseJSONNumberTime(v); ok {
			return ts
		}
	case int64:
		if ts, ok := parseEpochInt(v); ok {
			return ts
		}
	}
	if fallback.IsZero() {
		return time.Now().UTC()
	}
	return fallback.UTC()
}

func parseTimeString(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return parseEpochInt(n)
	}
	return time.Time{}, false
}

func parseJSONNumberTime(n json.Number) (time.Time, bool) {
	if i, err := n.Int64(); err == nil {
		return parseEpochInt(i)
	}
	if f, err := n.Float64(); err == nil {
		return parseEpochFloat(f)
	}
	return time.Time{}, false
}

func parseEpochInt(v int64) (time.Time, bool) {
	switch {
	case v <= 0:
		return time.Time{}, false
	case v >= 1e16:
		return time.Unix(0, v).UTC(), true
	case v >= 1e14:
		return time.UnixMicro(v).UTC(), true
	case v >= 1e11:
		return time.UnixMilli(v).UTC(), true
	default:
		return time.Unix(v, 0).UTC(), true
	}
}

func parseEpochFloat(v float64) (time.Time, bool) {
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return time.Time{}, false
	}
	if v >= 1e11 {
		return parseEpochInt(int64(v))
	}
	sec, frac := math.Modf(v)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC(), true
}

// usd is a JSON dollar amount held in micro-USD; it is scaled from the decimal text and never passes through float64.
type usd meter.MicroUSD

// UnmarshalJSON accepts a number or a quoted number; anything else, and any amount outside (0, MaxInt64], is 0.
func (u *usd) UnmarshalJSON(data []byte) error {
	*u = 0
	amount, ok := new(big.Rat).SetString(string(bytes.Trim(data, `"`)))
	if !ok || amount.Sign() <= 0 {
		return nil
	}
	amount.Mul(amount, big.NewRat(int64(meter.MicrosPerUSD), 1))
	twice := new(big.Int).Lsh(amount.Num(), 1)
	micros := twice.Add(twice, amount.Denom()).Quo(twice, new(big.Int).Lsh(amount.Denom(), 1))
	if micros.IsInt64() {
		*u = usd(micros.Int64())
	}
	return nil
}

func cleanModel(model string) string {
	m := strings.TrimSpace(model)
	if m == "" || m == "<synthetic>" {
		return ""
	}
	return m
}

// isProxiedWorkspaceModel reports Databricks serving and AI Gateway model ids, which are logged once by the proxy.
func isProxiedWorkspaceModel(model string) bool {
	low := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(low, "system.ai.") || strings.HasPrefix(low, "databricks-")
}
