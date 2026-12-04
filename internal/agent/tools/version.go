package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
)

// versionProbeTimeout bounds a `--version` call; it is not a login probe, so it is not agent.ProbeTimeout.
const versionProbeTimeout = 5 * time.Second

// cliProbeTimeout is the preflight probe deadline, the same 2s as agent.CLIVersionAt's own.
const cliProbeTimeout = 2 * time.Second

// FirstVersionLine is the first line of `path --version`, bounded by ctx and timeout; any error is "" (best-effort).
func FirstVersionLine(ctx context.Context, path string, timeout time.Duration) string {
	line, _, _ := strings.Cut(versionOutput(ctx, path, timeout, "--version"), "\n")
	return strings.TrimSpace(line)
}

// versionOutput is the trimmed output of `path arg` (go version, tmux -V); any error is "".
func versionOutput(ctx context.Context, path string, timeout time.Duration, arg string) string {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, arg)
	// a version probe gets no login or route credential
	cmd.Env = agent.EnvSpec{Mode: agent.EnvAgent}.Environ(agent.ProbeContext(ctx, ""))
	if filepath.Base(path) == "pi" {
		cmd.Env = append(cmd.Env, PiNodePathEnv(ctx)...) // the pi bin's `env node` must not pick an older PATH node
	}
	cmd.WaitDelay = 200 * time.Millisecond // lets stdout drain under load
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Named failures of Version; callers match with errors.Is.
var (
	ErrAgentNotInstalled = errors.New("not installed")
	errVersionUnknown    = errors.New("version not recognized")
)

// Version is the installed version of the named agent's CLI, resolved as a launch resolves it (bin/ link, then PATH).
func Version(name string) (string, error) {
	if _, ok := agent.LookupSchema(name); !ok {
		return "", fmt.Errorf("unknown agent %q", name)
	}
	path, err := paths.AgentBin(name)
	if err != nil {
		if path, err = paths.LookPathReal(agentid.Binary(name)); err != nil {
			return "", fmt.Errorf("%w: %v", ErrAgentNotInstalled, err)
		}
	}
	return versionAt(path)
}

// versionAt is Version for a resolved binary path; --version runs once per path+size+mtime.
func versionAt(path string) (string, error) {
	line := versionLine(path)
	if v := textutil.FirstVersion(line); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%w: %q", errVersionUnknown, line)
}

// VersionProblem is "" when version is in the row's bounds, else "below <min>: <reason>" or "above <max>: <reason>".
func VersionProblem(spec agent.CLI, version string) string {
	if c, ok := textutil.CompareVersions(version, spec.MinVersion); ok && c < 0 {
		return "below " + spec.MinVersion + ": " + spec.MinReason
	}
	hi, wild := boundParts(spec.MaxVersion)
	v := version
	if wild { // ".x" fixes only the bound's leading parts
		parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(version), "v"), ".")
		v = strings.Join(parts[:min(len(parts), len(strings.Split(hi, ".")))], ".")
	}
	if c, ok := textutil.CompareVersions(v, hi); ok && c > 0 {
		return "above " + spec.MaxVersion + ": " + spec.MaxReason
	}
	return ""
}

// VersionWarning is the one-line launch warning for the agent's binary at path, "" when in bounds or unknown.
func VersionWarning(name, path string) string {
	schema, ok := agent.LookupSchema(name)
	spec := schema.CLI
	if !ok || (spec.MinVersion == "" && spec.MaxVersion == "") {
		return "" // no bound: skip the probe entirely
	}
	v, err := versionAt(path)
	if err != nil {
		return ""
	}
	if p := VersionProblem(spec, v); p != "" {
		return fmt.Sprintf("claude-code: %s %s %s", name, v, p)
	}
	return ""
}

// boundParts strips a trailing ".x" or ".*" ("1.x") from a bound; wild reports it.
func boundParts(s string) (bound string, wild bool) {
	for _, suffix := range []string{".x", ".*"} {
		if t, ok := strings.CutSuffix(s, suffix); ok {
			return t, true
		}
	}
	return s, false
}

var (
	versionMu   sync.Mutex
	versionMemo = map[string]string{}
	// versionWriteMu serializes writeVersionCache's read-modify-write so concurrent callers cannot drop each other's rows.
	versionWriteMu sync.Mutex
)

func versionCacheFile() string { return filepath.Join(paths.StateDir(), "agentversion.json") }

// versionLine is FirstVersionLine under versionProbeTimeout, cached in-process and in the state dir by path+size+mtime.
func versionLine(path string) string {
	return ProbedVersionLine(path, func(p string) string {
		return FirstVersionLine(context.Background(), p, versionProbeTimeout)
	})
}

func init() { agent.CLIVersionAt = cachedCLIVersion }

// cachedCLIVersion is agent.CLIVersionAt through the shared cache: one --version spawn per binary, retried once at 5s.
func cachedCLIVersion(ctx context.Context, path string) string {
	return textutil.FirstVersion(ProbedVersionLine(path, func(p string) string {
		if line := FirstVersionLine(ctx, p, cliProbeTimeout); line != "" || ctx.Err() != nil {
			return line
		}
		return FirstVersionLine(ctx, p, versionProbeTimeout)
	}))
}

// ProbedVersionLine is versionLine with the caller's own probe (its timeout and parsing), sharing the same cache.
func ProbedVersionLine(path string, probe func(string) string) string {
	return ProbedSaltedLine(path, "", probe)
}

// ProbedSaltedLine is ProbedVersionLine with a salt that keys a probe whose line is not the first --version line.
func ProbedSaltedLine(path, salt string, probe func(string) string) string {
	key, ok := paths.BinKey(path)
	if !ok {
		return probe(path)
	}
	if salt != "" {
		key += "|" + salt
	}
	versionMu.Lock()
	line, hit := versionMemo[key]
	versionMu.Unlock()
	if hit {
		return line
	}
	if line = readVersionCache()[key]; line == "" {
		if line = probe(path); line == "" {
			return ""
		}
		writeVersionCache(path, key, line)
	}
	versionMu.Lock()
	versionMemo[key] = line
	versionMu.Unlock()
	return line
}

// DropSaltedLine forgets the cached row for path and salt, in memory and on disk; other salts stay.
func DropSaltedLine(path, salt string) {
	key, ok := paths.BinKey(path)
	if !ok {
		return
	}
	if salt != "" {
		key += "|" + salt
	}
	versionMu.Lock()
	delete(versionMemo, key)
	versionMu.Unlock()
	writeVersionCache(path, key, "")
}

// readVersionCache loads the disk cache; a missing or corrupt file is an empty cache.
func readVersionCache() map[string]string {
	data, err := os.ReadFile(versionCacheFile())
	if err != nil {
		return map[string]string{}
	}
	var f versionFile // a v0 (bare map), newer or corrupt cache is a miss, never migrated
	if from, err := schemas.Decode(versionFormat, data, &f); err != nil || from != schemaVersion || f.Versions == nil {
		return map[string]string{}
	}
	return f.Versions
}

// writeVersionCache records key (empty line: removes it), pruning other builds' rows but keeping this build's salts.
func writeVersionCache(path, key, line string) {
	versionWriteMu.Lock()
	defer versionWriteMu.Unlock()
	_ = paths.WithFileLock(versionCacheFile(), func() error {
		cache := readVersionCache()
		stamp := strings.SplitN(strings.TrimPrefix(key, path+"|"), "|", 3) // size, mtime, salt
		build := path + "|" + strings.Join(stamp[:min(len(stamp), 2)], "|")
		for k := range cache {
			if strings.HasPrefix(k, path+"|") && k != build && !strings.HasPrefix(k, build+"|") {
				delete(cache, k)
			}
		}
		if line == "" {
			delete(cache, key) // an empty line drops the row
		} else {
			cache[key] = line
		}
		data, err := json.Marshal(versionFile{Schema: schemaVersion, Versions: cache})
		if err != nil {
			return err
		}
		return paths.AtomicWriteNoSync(versionCacheFile(), data, 0o600)
	})
}

// schemaVersion is the agentversion cache's current schema version.
const schemaVersion = 1

// versionFile is agentversion.json on disk.
type versionFile struct {
	Schema   int               `json:"schema"`
	Versions map[string]string `json:"versions"`
}

var versionFormat = schemas.Register(schemas.Format{
	Name: "agentversion", Owner: "internal/agent/tools", Kind: schemas.Cache,
	Glob:    versionCacheFile,
	New:     func() any { return &versionFile{} },
	Version: schemaVersion, Keep: "cache; a mismatch is a miss, rebuilt by the next --version probe",
})
