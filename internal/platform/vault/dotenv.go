package vault

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// EnvName is a valid secret or env var name (letters, digits, _; not leading a digit); import accepts only this shape.
var EnvName = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`) })

// Pair is one NAME=value line.
type Pair struct{ Name, Value string }

// ParseDotenv reads strict NAME=value lines, skipping blanks and # lines; any other line is a "line N: …" problem.
func ParseDotenv(r io.Reader) (pairs []Pair, problems []string) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for n := 1; sc.Scan(); n++ {
		trimmed := bytes.TrimSpace(sc.Bytes())
		if len(trimmed) == 0 || trimmed[0] == '#' {
			continue
		}
		line := sc.Text()
		name, value, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		value = UnquoteDotenv(value)
		switch {
		case !ok || !EnvName().MatchString(name):
			problems = append(problems, fmt.Sprintf("line %d: want NAME=value", n))
		case value == "":
			problems = append(problems, fmt.Sprintf("line %d: %s has no value", n, name))
		default:
			pairs = append(pairs, Pair{name, value})
		}
	}
	if err := sc.Err(); err != nil { // e.g. a line past the 4 MiB limit: nothing after it was read
		problems = append(problems, fmt.Sprintf("read stopped early: %v", err))
	}
	return pairs, problems
}

// UnquoteDotenv is the dotenv value rule ParseDotenv and providers.ReadEnvFile share: trim, strip one quote pair.
func UnquoteDotenv(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}
	return value
}

// Stored is one vault record's display metadata, never its value.
type Stored struct {
	Name, Prefix, Label string
	Len                 int
	SetAt               time.Time
}

func (s Stored) Masked() string {
	if s.Prefix == "" {
		return fmt.Sprintf("%d chars", s.Len)
	}
	return fmt.Sprintf("%s*** (%d chars)", s.Prefix, s.Len)
}

// ExportPairs decrypts the selected vault secrets; any failure discards all pairs before a caller can write them.
func ExportPairs(only []string) ([]Pair, error) {
	stored, err := ListStored(only)
	if err != nil {
		return nil, err
	}
	var out []Pair
	for _, s := range stored {
		value, found, err := ReadSecret(s.Name)
		if err != nil {
			return nil, fmt.Errorf("export: %s: %w", s.Name, err)
		}
		if !found {
			return nil, fmt.Errorf("export: %s: no longer stored in the vault", s.Name)
		}
		out = append(out, Pair{s.Name, value})
	}
	return out, nil
}

// ListStored lists only vault records, filtered and sorted, without decrypting or including process env values.
func ListStored(only []string) ([]Stored, error) {
	meta, err := LoadMeta()
	if err != nil {
		return nil, err
	}
	var out []Stored
	for _, n := range slices.Sorted(maps.Keys(meta)) {
		if len(only) > 0 && !slices.Contains(only, n) {
			continue
		}
		m := meta[n]
		out = append(out, Stored{Name: n, Prefix: m.Prefix, Len: m.Len, SetAt: m.SetAt})
	}
	return out, nil
}

// ListCache lists the Cache snapshots by name with label, size and set-time, without decrypting.
func ListCache() ([]Stored, error) {
	var out []Stored
	err := View(func(tx *Tx) error {
		for _, n := range tx.Names(Cache) {
			r, _, err := tx.RecordIn(Cache, n)
			if err != nil {
				return err
			}
			out = append(out, Stored{Name: n, Label: r.Label, Len: r.Len, SetAt: r.SetAt})
		}
		return nil
	})
	return out, err
}

// AppendDotenv appends NAME=value lines to path (0600, header when new), skipping names it has; symlinks are refused.
func AppendDotenv(path string, pairs []Pair) (added int, skipped []string, err error) {
	abs, aerr := filepath.Abs(path)
	if aerr != nil {
		return 0, nil, aerr
	}
	// Resolve the parent so /tmp/x/.env and /private/tmp/x/.env share one lock; the file itself is never a link.
	canon := paths.FoldCase(filepath.Join(paths.CanonDeep(filepath.Dir(abs)), filepath.Base(abs)))
	lockPath := filepath.Join(paths.ConfigDir(), "state", "dotenv-"+textutil.SHA256Hex([]byte(canon))[:16])
	err = paths.WithFileLock(lockPath, func() (lerr error) {
		added, skipped, lerr = appendDotenvLocked(path, pairs)
		return lerr
	})
	return added, skipped, err
}

func appendDotenvLocked(path string, pairs []Pair) (added int, skipped []string, err error) {
	if fi, lerr := os.Lstat(path); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return 0, nil, fmt.Errorf("%s is a symlink; refusing to write through it", path)
	}
	existing, have, err := readDotenvNames(path)
	if err != nil {
		return 0, nil, err
	}
	var b strings.Builder
	if len(existing) == 0 {
		b.WriteString(dotenvHeader)
	} else if !strings.HasSuffix(string(existing), "\n") {
		b.WriteString("\n")
	}
	for _, p := range pairs {
		if have[p.Name] {
			skipped = append(skipped, p.Name)
			continue
		}
		if strings.ContainsAny(p.Value, "\r\n") { // the format has no escapes: a multi-line value cannot round-trip
			return 0, nil, fmt.Errorf("%s holds a newline; a .env line cannot carry it", p.Name)
		}
		b.WriteString(p.Name)
		b.WriteString("=")
		b.WriteString(quoteDotenvValue(p.Value))
		b.WriteString("\n")
		added++
	}
	if err := writeDotenv(path, b.String()); err != nil {
		return 0, nil, err
	}
	warnIfUntrackedDefault(path)
	return added, skipped, nil
}

// readDotenvNames returns path's bytes and the names it already defines; an absent file is empty, not an error.
func readDotenvNames(path string) ([]byte, map[string]bool, error) {
	have := map[string]bool{}
	existing, err := os.ReadFile(path)
	switch {
	case err == nil:
		for line := range strings.SplitSeq(string(existing), "\n") {
			if name, _, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
				have[strings.TrimSpace(strings.TrimPrefix(name, "export "))] = true
			}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, nil, err
	}
	return existing, have, nil
}

// dotenvWrite is writeDotenv's append; a seam so tests can force a partial write on any OS.
var dotenvWrite = (*os.File).WriteString

// writeDotenv appends text to path without following a symlink, tightening it to 0600 first.
func writeDotenv(path, text string) error {
	f, err := paths.OpenNoFollow(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		return errors.Join(err, f.Close())
	}
	if err := f.Chmod(0o600); err != nil { // an existing .env keeps its old mode until now: tighten before writing
		return errors.Join(err, f.Close())
	}
	if _, err := dotenvWrite(f, text); err != nil { // a partial append would read back as set: roll it back
		return errors.Join(err, f.Truncate(fi.Size()), f.Close())
	}
	return f.Close()
}

// quoteDotenvValue quotes v holding a space, `#`, `$` or quote; ParseDotenv strips one plain pair, so it round-trips.
func quoteDotenvValue(v string) string {
	if v == "" || !strings.ContainsAny(v, " \t\"'$#") {
		return v
	}
	if !strings.Contains(v, "'") {
		return "'" + v + "'"
	}
	return `"` + v + `"`
}

// warnIfUntrackedDefault warns on stderr when path is the default ./.env and this git work tree does not ignore it.
func warnIfUntrackedDefault(path string) {
	if path != ".env" {
		return
	}
	// Exit 1 alone means "not ignored"; 0 is ignored and 128 is not a work tree (or another git failure).
	var exit *exec.ExitError
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "git", "check-ignore", "-q", path).Run(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return
	}
	fmt.Fprintf(os.Stderr, "claude-code: warning: %s is not covered by .gitignore here; it holds plaintext secrets\n", path)
}

// dotenvHeader opens a .env that export creates.
const dotenvHeader = "# claude-code vault export — plaintext credentials; keep this file private and out of git.\n"
