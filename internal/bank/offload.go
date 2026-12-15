package bank

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/store/vault"
)

const (
	// ArchiveEnvFile lives under state/memory/ beside memory.db so tests isolate it with --db.
	ArchiveEnvFile = ".env"
	// DefaultArchiveMinAge avoids offloading archive files created during an active session.
	DefaultArchiveMinAge = "14d"
)

const starterArchiveEnv = `# Opt-in non-secret rclone archive targets for off-disk memory/archive/ offload.
# Set MEMORY_ARCHIVE_ENABLED=true and MEMORY_ARCHIVE_REMOTE=<remote>:<path> to opt in;
# when disabled or unconfigured, memory/archive/ stays on disk locally.
# Encrypted rclone.conf password is read from state/vault-v1.db via MEMORY_ARCHIVE_VAULT_KEY.
MEMORY_ARCHIVE_ENABLED=false
MEMORY_ARCHIVE_REMOTE=
MEMORY_ARCHIVE_CACHE_REMOTE=
MEMORY_ARCHIVE_RCLONE_CONFIG=
MEMORY_ARCHIVE_VAULT_KEY=
MEMORY_ARCHIVE_MIN_AGE=14d
MEMORY_ARCHIVE_BUNDLE=true
`

// ArchiveConfig holds non-secret rclone offload settings loaded from state/memory/.env and process env.
type ArchiveConfig struct {
	EnvPath      string `json:"env_path"`
	Enabled      bool   `json:"enabled"`
	Remote       string `json:"remote"`
	CacheRemote  string `json:"cache_remote,omitempty"`
	RcloneConfig string `json:"rclone_config,omitempty"`
	VaultKey     string `json:"vault_key,omitempty"`
	MinAge       string `json:"min_age"`
	Bundle       bool   `json:"bundle"`
	enabledSet   bool
}

// OffDiskEnabled reports whether the user has opted into shared off-disk archiving with a remote target.
func (c ArchiveConfig) OffDiskEnabled() bool {
	if c.enabledSet {
		return c.Enabled && strings.TrimSpace(c.Remote) != ""
	}
	return strings.TrimSpace(c.Remote) != ""
}

// ArchiveOptions configures memory/archive offload, list, and restore runs.
type ArchiveOptions struct {
	BankDir      string
	DBPath       string
	EnvPath      string
	VaultPath    string
	Remote       string
	CacheRemote  string
	RcloneConfig string
	VaultKey     string
	MinAge       string
	Bundle       *bool
	DryRun       bool
	KeepLocal    bool
	Force        bool
	RcloneBin    string
	ZstdBin      string
	Now          func() time.Time
}

// ArchivedItem is one remote object returned by rclone lsjson.
type ArchivedItem struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	ModTime string `json:"mod_time,omitempty"`
	IsDir   bool   `json:"is_dir,omitempty"`
}

// ArchiveReport summarizes one OffloadArchive run.
type ArchiveReport struct {
	ArchiveDir     string       `json:"archive_dir"`
	EnvPath        string       `json:"env_path"`
	Remote         string       `json:"remote"`
	CacheRemote    string       `json:"cache_remote,omitempty"`
	MinAge         string       `json:"min_age"`
	Bundle         bool         `json:"bundle"`
	DryRun         bool         `json:"dry_run"`
	KeepLocal      bool         `json:"keep_local,omitempty"`
	CandidateFiles int          `json:"candidate_files"`
	CandidateBytes int64        `json:"candidate_bytes"`
	BundleName     string       `json:"bundle_name,omitempty"`
	BundleBytes    int64        `json:"bundle_bytes,omitempty"`
	UploadedFiles  int          `json:"uploaded_files"`
	RemovedLocal   int          `json:"removed_local"`
	Rotation       RotateReport `json:"rotation,omitzero"`
}

// ArchiveListReport holds remote archive items discovered on the configured remote.
type ArchiveListReport struct {
	Remote  string         `json:"remote"`
	EnvPath string         `json:"env_path"`
	Items   []ArchivedItem `json:"items"`
}

// ArchiveRestoreReport summarizes one RestoreArchive run.
type ArchiveRestoreReport struct {
	ArchiveDir string `json:"archive_dir"`
	Source     string `json:"source"`
	Name       string `json:"name"`
	Extracted  int    `json:"extracted"`
	Skipped    int    `json:"skipped"`
}

type archiveSetup struct {
	bankDir    string
	archiveDir string
	lockPath   string
	vaultPath  string
	rcloneBin  string
	zstdBin    string
	now        time.Time
	cfg        ArchiveConfig
	minAge     time.Duration
}

type archiveCandidate struct {
	rel  string
	size int64
	mode fs.FileMode
	mod  time.Time
}

type rcloneJSONEntry struct {
	Path    string `json:"Path"`
	Name    string `json:"Name"`
	Size    int64  `json:"Size"`
	ModTime string `json:"ModTime"`
	IsDir   bool   `json:"IsDir"`
}

// DefaultArchiveEnvPath returns the state/memory/.env path colocated beside dbPath.
func DefaultArchiveEnvPath(dbPath string) string {
	if dbPath == "" {
		_, dbPath = DefaultPaths()
	}
	return filepath.Join(filepath.Dir(dbPath), ArchiveEnvFile)
}

// InitArchiveEnv creates a non-secret starter state/memory/.env if absent; existing files are preserved.
func InitArchiveEnv(envPath string) (bool, error) {
	if envPath == "" {
		envPath = DefaultArchiveEnvPath("")
	}
	if _, err := os.Stat(envPath); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("bank: stat archive env %s: %w", envPath, err)
	}
	if err := os.MkdirAll(filepath.Dir(envPath), 0o700); err != nil {
		return false, fmt.Errorf("bank: create archive env dir %s: %w", filepath.Dir(envPath), err)
	}
	if err := fsx.WriteAtomic(envPath, []byte(starterArchiveEnv), 0o600); err != nil {
		return false, fmt.Errorf("bank: write archive env %s: %w", envPath, err)
	}
	return true, nil
}

// LoadArchiveConfig loads built-in defaults, state/memory/.env, and MEMORY_ARCHIVE_* env overrides.
func LoadArchiveConfig(envPath string, explicit bool) (ArchiveConfig, error) {
	if envPath == "" {
		envPath = DefaultArchiveEnvPath("")
	}
	cfg := ArchiveConfig{
		EnvPath: envPath,
		MinAge:  DefaultArchiveMinAge,
		Bundle:  true,
	}
	raw, err := os.ReadFile(envPath)
	if err != nil {
		if !os.IsNotExist(err) || explicit {
			return cfg, fmt.Errorf("bank: read archive env %s: %w", envPath, err)
		}
	} else if err := parseArchiveEnvFile(&cfg, string(raw)); err != nil {
		return cfg, fmt.Errorf("bank: parse %s: %w", envPath, err)
	}
	if err := overlayArchiveProcessEnv(&cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func parseArchiveEnvFile(cfg *ArchiveConfig, text string) error {
	for lineNo, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("line %d: missing '='", lineNo+1)
		}
		val = stripMatchingQuotes(strings.TrimSpace(val))
		if err := applyArchiveEnvKV(cfg, strings.TrimSpace(key), val); err != nil {
			return fmt.Errorf("line %d: %w", lineNo+1, err)
		}
	}
	return nil
}

func stripMatchingQuotes(val string) string {
	if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
		return val[1 : len(val)-1]
	}
	return val
}

func applyArchiveEnvKV(cfg *ArchiveConfig, key, val string) error {
	switch key {
	case "MEMORY_ARCHIVE_ENABLED":
		if val == "" {
			return nil
		}
		b, err := strconv.ParseBool(val)
		if err != nil {
			return fmt.Errorf("invalid MEMORY_ARCHIVE_ENABLED %q: %w", val, err)
		}
		cfg.Enabled, cfg.enabledSet = b, true
	case "MEMORY_ARCHIVE_REMOTE":
		cfg.Remote = val
	case "MEMORY_ARCHIVE_CACHE_REMOTE":
		cfg.CacheRemote = val
	case "MEMORY_ARCHIVE_RCLONE_CONFIG":
		cfg.RcloneConfig = val
	case "MEMORY_ARCHIVE_VAULT_KEY":
		cfg.VaultKey = val
	case "MEMORY_ARCHIVE_MIN_AGE":
		cfg.MinAge = val
	case "MEMORY_ARCHIVE_BUNDLE":
		if val == "" {
			return nil
		}
		b, err := strconv.ParseBool(val)
		if err != nil {
			return fmt.Errorf("invalid MEMORY_ARCHIVE_BUNDLE %q: %w", val, err)
		}
		cfg.Bundle = b
	}
	return nil
}

func overlayArchiveProcessEnv(cfg *ArchiveConfig) error {
	keys := []string{
		"MEMORY_ARCHIVE_ENABLED",
		"MEMORY_ARCHIVE_REMOTE",
		"MEMORY_ARCHIVE_CACHE_REMOTE",
		"MEMORY_ARCHIVE_RCLONE_CONFIG",
		"MEMORY_ARCHIVE_VAULT_KEY",
		"MEMORY_ARCHIVE_MIN_AGE",
		"MEMORY_ARCHIVE_BUNDLE",
	}
	for _, k := range keys {
		if val, ok := os.LookupEnv(k); ok && val != "" {
			if err := applyArchiveEnvKV(cfg, k, val); err != nil {
				return fmt.Errorf("bank: env %s: %w", k, err)
			}
		}
	}
	return nil
}

func resolveArchiveSetup(opts ArchiveOptions) (archiveSetup, error) {
	defBank, defDB := DefaultPaths()
	bankDir := cmp.Or(opts.BankDir, defBank)
	dbPath := cmp.Or(opts.DBPath, defDB)
	envPath := cmp.Or(opts.EnvPath, DefaultArchiveEnvPath(dbPath))
	cfg, err := LoadArchiveConfig(envPath, opts.EnvPath != "")
	if err != nil {
		return archiveSetup{}, err
	}
	if opts.Remote != "" {
		cfg.Remote, cfg.Enabled, cfg.enabledSet = opts.Remote, true, true
	}
	if opts.CacheRemote != "" {
		cfg.CacheRemote = opts.CacheRemote
	}
	if opts.RcloneConfig != "" {
		cfg.RcloneConfig = opts.RcloneConfig
	}
	if opts.VaultKey != "" {
		cfg.VaultKey = opts.VaultKey
	}
	if opts.MinAge != "" {
		cfg.MinAge = opts.MinAge
	}
	if opts.Bundle != nil {
		cfg.Bundle = *opts.Bundle
	}
	minAge, err := parseMinAge(cfg.MinAge)
	if err != nil {
		return archiveSetup{}, fmt.Errorf("bank: invalid min-age %q: %w", cfg.MinAge, err)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return archiveSetup{
		bankDir:    bankDir,
		archiveDir: filepath.Join(bankDir, "archive"),
		lockPath:   filepath.Join(filepath.Dir(dbPath), "archive.lock"),
		vaultPath:  cmp.Or(opts.VaultPath, filepath.Join(paths.StateDir(), "vault-v1.db")),
		rcloneBin:  cmp.Or(opts.RcloneBin, "rclone"),
		zstdBin:    cmp.Or(opts.ZstdBin, "zstd"),
		now:        nowFn().UTC(),
		cfg:        cfg,
		minAge:     minAge,
	}, nil
}

func parseMinAge(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, nil
	}
	var dur time.Duration
	var err error
	switch {
	case strings.HasSuffix(s, "d"):
		n, perr := strconv.ParseFloat(strings.TrimSuffix(s, "d"), 64)
		if perr != nil {
			return 0, perr
		}
		dur = time.Duration(n * float64(24*time.Hour))
	case strings.HasSuffix(s, "w"):
		n, perr := strconv.ParseFloat(strings.TrimSuffix(s, "w"), 64)
		if perr != nil {
			return 0, perr
		}
		dur = time.Duration(n * float64(7*24*time.Hour))
	default:
		dur, err = time.ParseDuration(s)
		if err != nil {
			return 0, err
		}
	}
	if dur < 0 {
		return 0, errors.New("duration must be non-negative")
	}
	return dur, nil
}

// RcloneEnv injects RCLONE_CONFIG_PASS into the child env from vault when no rclone password env is already set.
func RcloneEnv(ctx context.Context, cfg ArchiveConfig, vaultPath string) ([]string, error) {
	env := os.Environ()
	if os.Getenv("RCLONE_CONFIG_PASS") != "" || os.Getenv("RCLONE_PASSWORD_COMMAND") != "" || cfg.VaultKey == "" {
		return env, nil
	}
	vs, err := vault.OpenReadOnly(ctx, vault.Options{Path: vaultPath})
	if err != nil {
		if errors.Is(err, vault.ErrNotInitialized) || os.IsNotExist(err) {
			return env, nil
		}
		return nil, fmt.Errorf("bank: open vault for %s: %w", cfg.VaultKey, err)
	}
	defer func() { _ = vs.Close() }()
	secret, err := vs.GetSecret(ctx, cfg.VaultKey)
	if err != nil {
		if errors.Is(err, vault.ErrNotFound) {
			return env, nil
		}
		return nil, fmt.Errorf("bank: read vault key %s: %w", cfg.VaultKey, err)
	}
	return append(env, "RCLONE_CONFIG_PASS="+secret), nil
}

func runRclone(ctx context.Context, cfg ArchiveConfig, env []string, bin string, args ...string) (proc.Result, error) {
	fullArgs := args
	if cfg.RcloneConfig != "" {
		fullArgs = append([]string{"--config", cfg.RcloneConfig}, args...)
	}
	res, err := proc.Run(ctx, proc.Spec{Name: bin, Args: fullArgs, Env: env})
	if err != nil {
		detail := strings.TrimSpace(string(res.Stderr))
		if detail != "" {
			return res, fmt.Errorf("bank: rclone %s: %w: %s", args[0], err, detail)
		}
		return res, fmt.Errorf("bank: rclone %s: %w", args[0], err)
	}
	return res, nil
}

func joinRemote(remote, elem string) string {
	return strings.TrimRight(remote, "/") + "/" + strings.TrimLeft(elem, "/")
}

func acquireArchiveLock(ctx context.Context, lockPath string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("bank: create archive lock dir: %w", err)
	}
	return lockBank(ctx, lockPath)
}

func requireOffDiskEnabled(cfg ArchiveConfig) error {
	if cfg.OffDiskEnabled() {
		return nil
	}
	if cfg.enabledSet && cfg.Enabled && strings.TrimSpace(cfg.Remote) == "" {
		return fmt.Errorf("bank: off-disk archive is enabled in %s but MEMORY_ARCHIVE_REMOTE is empty", cfg.EnvPath)
	}
	return fmt.Errorf("bank: off-disk memory archive is not enabled (set MEMORY_ARCHIVE_ENABLED=true and MEMORY_ARCHIVE_REMOTE in %s)", cfg.EnvPath)
}

// OffloadArchive bundles or moves aged memory/archive/ files to configured rclone remotes, then cleans local copies.
func OffloadArchive(ctx context.Context, opts ArchiveOptions) (ArchiveReport, error) {
	s, err := resolveArchiveSetup(opts)
	if err != nil {
		return ArchiveReport{}, err
	}
	if err := requireOffDiskEnabled(s.cfg); err != nil {
		return ArchiveReport{}, err
	}
	rep := ArchiveReport{
		ArchiveDir:  s.archiveDir,
		EnvPath:     s.cfg.EnvPath,
		Remote:      s.cfg.Remote,
		CacheRemote: s.cfg.CacheRemote,
		MinAge:      s.cfg.MinAge,
		Bundle:      s.cfg.Bundle,
		DryRun:      opts.DryRun,
		KeepLocal:   opts.KeepLocal,
	}
	if !opts.DryRun {
		unlock, err := acquireArchiveLock(ctx, s.lockPath)
		if err != nil {
			return rep, err
		}
		defer unlock()
	}
	files, err := prepareArchiveCandidates(s, opts.DryRun, &rep)
	if err != nil || len(files) == 0 || opts.DryRun {
		return rep, err
	}
	env, err := RcloneEnv(ctx, s.cfg, s.vaultPath)
	if err != nil {
		return rep, err
	}
	if s.cfg.Bundle {
		err = offloadBundled(ctx, s, env, files, opts.KeepLocal, &rep)
	} else {
		err = offloadUnbundled(ctx, s, env, files, opts.KeepLocal, &rep)
	}
	return rep, err
}

func prepareArchiveCandidates(s archiveSetup, dryRun bool, rep *ArchiveReport) ([]archiveCandidate, error) {
	rotAge := s.minAge
	if rotAge <= 0 {
		rotAge = DefaultHandoffMaxAge
	}
	var err error
	if rep.Rotation, err = RotateBank(s.bankDir, s.now, RotateOptions{HandoffMaxAge: rotAge, DryRun: dryRun}); err != nil {
		return nil, err
	}
	files, totalBytes, err := collectArchiveCandidates(s.archiveDir, s.now.Add(-s.minAge), s.minAge > 0)
	if err != nil {
		return nil, err
	}
	rep.CandidateFiles, rep.CandidateBytes = len(files), totalBytes
	if dryRun && rep.Rotation.HandoffsRotated > 0 {
		rep.CandidateFiles += rep.Rotation.HandoffsRotated
		rep.CandidateBytes += rep.Rotation.HandoffsBytes
	}
	if (len(files) == 0 || dryRun) && s.cfg.Bundle && rep.CandidateFiles > 0 {
		rep.BundleName = plannedBundleName(s.now, s.zstdBin)
	}
	return files, nil
}

func plannedBundleName(now time.Time, zstdBin string) string {
	ext := ".tar.gz"
	if _, err := exec.LookPath(zstdBin); err == nil {
		ext = ".tar.zst"
	}
	return "memory-archive-" + now.Format("20060102-150405") + ext
}

func isArchiveJunk(name string) bool {
	if name == ".DS_Store" || name == ".localized" || strings.HasPrefix(name, ".tmp-") {
		return true
	}
	for _, suf := range []string{".part", ".crdownload", ".download"} {
		if strings.HasSuffix(name, suf) {
			return true
		}
	}
	return strings.Contains(name, ".tmp-")
}

func collectArchiveCandidates(archiveDir string, cutoff time.Time, hasCutoff bool) ([]archiveCandidate, int64, error) {
	if _, err := os.Stat(archiveDir); os.IsNotExist(err) {
		return nil, 0, nil
	} else if err != nil {
		return nil, 0, fmt.Errorf("bank: stat archive dir %s: %w", archiveDir, err)
	}
	var out []archiveCandidate
	var total int64
	err := filepath.WalkDir(archiveDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 || isArchiveJunk(d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return err
		}
		if hasCutoff && info.ModTime().After(cutoff) {
			return nil
		}
		rel, err := filepath.Rel(archiveDir, path)
		if err != nil {
			return err
		}
		out = append(out, archiveCandidate{
			rel: filepath.ToSlash(rel), size: info.Size(), mode: info.Mode(), mod: info.ModTime(),
		})
		total += info.Size()
		return nil
	})
	if err != nil {
		return nil, 0, fmt.Errorf("bank: walk %s: %w", archiveDir, err)
	}
	slices.SortFunc(out, func(a, b archiveCandidate) int { return cmp.Compare(a.rel, b.rel) })
	return out, total, nil
}

func offloadBundled(
	ctx context.Context,
	s archiveSetup,
	env []string,
	files []archiveCandidate,
	keepLocal bool,
	rep *ArchiveReport,
) error {
	tmpDir, err := os.MkdirTemp("", "claude-mem-archive-*")
	if err != nil {
		return fmt.Errorf("bank: create staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	baseName := "memory-archive-" + s.now.Format("20060102-150405")
	bundlePath, bundleName, bundleBytes, err := buildArchiveBundle(ctx, s.archiveDir, tmpDir, baseName, s.zstdBin, files)
	if err != nil {
		return err
	}
	rep.BundleName, rep.BundleBytes = bundleName, bundleBytes
	if s.cfg.CacheRemote != "" {
		dst := joinRemote(s.cfg.CacheRemote, bundleName)
		if _, err := runRclone(ctx, s.cfg, env, s.rcloneBin, "copyto", bundlePath, dst); err != nil {
			return err
		}
	}
	remoteDst := joinRemote(s.cfg.Remote, bundleName)
	if _, err := runRclone(ctx, s.cfg, env, s.rcloneBin, "copyto", bundlePath, remoteDst); err != nil {
		return err
	}
	if err := verifyRemoteFile(ctx, s.cfg, env, s.rcloneBin, remoteDst, bundleBytes); err != nil {
		return err
	}
	rep.UploadedFiles = len(files)
	if !keepLocal {
		removed, err := removeArchivedLocal(s.archiveDir, files)
		rep.RemovedLocal = removed
		return err
	}
	return nil
}

func buildArchiveBundle(
	ctx context.Context,
	archiveDir, tmpDir, baseName, zstdBin string,
	files []archiveCandidate,
) (string, string, int64, error) {
	tarPath := filepath.Join(tmpDir, baseName+".tar")
	if err := writeArchiveTar(archiveDir, tarPath, files); err != nil {
		return "", "", 0, err
	}
	var bundleName, bundlePath string
	if _, err := exec.LookPath(zstdBin); err == nil {
		bundleName = baseName + ".tar.zst"
		bundlePath = filepath.Join(tmpDir, bundleName)
		if res, err := proc.Run(ctx, proc.Spec{
			Name: zstdBin, Args: []string{"-q", "-f", tarPath, "-o", bundlePath},
		}); err != nil {
			return "", "", 0, fmt.Errorf("bank: zstd compress: %w: %s", err, strings.TrimSpace(string(res.Stderr)))
		}
	} else {
		bundleName = baseName + ".tar.gz"
		bundlePath = filepath.Join(tmpDir, bundleName)
		if err := compressGzip(tarPath, bundlePath); err != nil {
			return "", "", 0, err
		}
	}
	info, err := os.Stat(bundlePath)
	if err != nil {
		return "", "", 0, fmt.Errorf("bank: stat bundle %s: %w", bundlePath, err)
	}
	return bundlePath, bundleName, info.Size(), nil
}

func writeArchiveTar(archiveDir, tarPath string, files []archiveCandidate) error {
	f, err := os.OpenFile(tarPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("bank: create tar %s: %w", tarPath, err)
	}
	tw := tar.NewWriter(f)
	for _, c := range files {
		if err := addTarFile(tw, archiveDir, c); err != nil {
			return errors.Join(err, tw.Close(), f.Close())
		}
	}
	if err := tw.Close(); err != nil {
		return errors.Join(fmt.Errorf("bank: finalize tar: %w", err), f.Close())
	}
	return f.Close()
}

func addTarFile(tw *tar.Writer, archiveDir string, c archiveCandidate) error {
	srcPath := filepath.Join(archiveDir, filepath.FromSlash(c.rel))
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("bank: open %s: %w", c.rel, err)
	}
	defer func() { _ = src.Close() }()
	hdr := &tar.Header{Name: c.rel, Mode: int64(c.mode.Perm()), Size: c.size, ModTime: c.mod}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("bank: write tar header %s: %w", c.rel, err)
	}
	if _, err := io.CopyN(tw, src, c.size); err != nil {
		return fmt.Errorf("bank: write tar body %s: %w", c.rel, err)
	}
	return nil
}

func compressGzip(srcPath, dstPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("bank: open tar for gzip: %w", err)
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("bank: create gzip bundle: %w", err)
	}
	gw := gzip.NewWriter(dst)
	if _, err := io.Copy(gw, src); err != nil {
		return errors.Join(fmt.Errorf("bank: gzip write: %w", err), gw.Close(), dst.Close())
	}
	if err := gw.Close(); err != nil {
		return errors.Join(fmt.Errorf("bank: gzip close: %w", err), dst.Close())
	}
	return dst.Close()
}

func offloadUnbundled(
	ctx context.Context,
	s archiveSetup,
	env []string,
	files []archiveCandidate,
	keepLocal bool,
	rep *ArchiveReport,
) error {
	tmpDir, err := os.MkdirTemp("", "claude-mem-archive-*")
	if err != nil {
		return fmt.Errorf("bank: create manifest dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	manifestPath := filepath.Join(tmpDir, "files.nul")
	var b strings.Builder
	for _, c := range files {
		b.WriteString(c.rel)
		b.WriteByte(0)
	}
	if err := os.WriteFile(manifestPath, []byte(b.String()), 0o600); err != nil {
		return fmt.Errorf("bank: write manifest: %w", err)
	}
	copyArgs := []string{"copy", "--files-from-raw", manifestPath, "--from0", s.archiveDir}
	if s.cfg.CacheRemote != "" {
		if _, err := runRclone(ctx, s.cfg, env, s.rcloneBin, append(slices.Clone(copyArgs), s.cfg.CacheRemote)...); err != nil {
			return err
		}
	}
	if _, err := runRclone(ctx, s.cfg, env, s.rcloneBin, append(copyArgs, s.cfg.Remote)...); err != nil {
		return err
	}
	if err := verifyRemoteFiles(ctx, s.cfg, env, s.rcloneBin, files); err != nil {
		return err
	}
	rep.UploadedFiles = len(files)
	if !keepLocal {
		removed, err := removeArchivedLocal(s.archiveDir, files)
		rep.RemovedLocal = removed
		return err
	}
	return nil
}

func verifyRemoteFile(ctx context.Context, cfg ArchiveConfig, env []string, bin, remotePath string, wantSize int64) error {
	res, err := runRclone(ctx, cfg, env, bin, "lsjson", remotePath)
	if err != nil {
		return err
	}
	var entries []rcloneJSONEntry
	if err := json.Unmarshal(res.Stdout, &entries); err != nil {
		return fmt.Errorf("bank: decode rclone lsjson for %s: %w", remotePath, err)
	}
	for _, e := range entries {
		if !e.IsDir && e.Size == wantSize {
			return nil
		}
	}
	return fmt.Errorf("bank: remote verify failed for %s: expected size %d not found", remotePath, wantSize)
}

func verifyRemoteFiles(ctx context.Context, cfg ArchiveConfig, env []string, bin string, files []archiveCandidate) error {
	res, err := runRclone(ctx, cfg, env, bin, "lsjson", "--recursive", "--files-only", cfg.Remote)
	if err != nil {
		return err
	}
	var entries []rcloneJSONEntry
	if err := json.Unmarshal(res.Stdout, &entries); err != nil {
		return fmt.Errorf("bank: decode rclone lsjson: %w", err)
	}
	byPath := make(map[string]int64, len(entries))
	for _, e := range entries {
		byPath[filepath.ToSlash(e.Path)] = e.Size
	}
	for _, c := range files {
		if got, ok := byPath[c.rel]; !ok || got != c.size {
			return fmt.Errorf("bank: remote verify failed for %s (got=%d ok=%v want=%d)", c.rel, got, ok, c.size)
		}
	}
	return nil
}

// removeArchivedLocal deletes archived files and empty subdirs, removing archiveDir itself once emptied.
func removeArchivedLocal(archiveDir string, files []archiveCandidate) (int, error) {
	removed := 0
	for _, c := range files {
		p := filepath.Join(archiveDir, filepath.FromSlash(c.rel))
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return removed, fmt.Errorf("bank: remove %s: %w", c.rel, err)
		}
		removed++
	}
	var dirs []string
	_ = filepath.WalkDir(archiveDir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && path != archiveDir {
			dirs = append(dirs, path)
		}
		return nil
	})
	for _, dir := range slices.Backward(dirs) {
		_ = os.Remove(dir) // succeeds only when empty; non-empty subdirs with fresh files stay
	}
	_ = os.Remove(archiveDir) // removes archiveDir only when all local archive files have been offloaded
	return removed, nil
}

// ListArchives lists archived bundles or files on the configured primary rclone remote.
func ListArchives(ctx context.Context, opts ArchiveOptions) (ArchiveListReport, error) {
	s, err := resolveArchiveSetup(opts)
	if err != nil {
		return ArchiveListReport{}, err
	}
	if err := requireOffDiskEnabled(s.cfg); err != nil {
		return ArchiveListReport{}, err
	}
	env, err := RcloneEnv(ctx, s.cfg, s.vaultPath)
	if err != nil {
		return ArchiveListReport{}, err
	}
	rep := ArchiveListReport{Remote: s.cfg.Remote, EnvPath: s.cfg.EnvPath, Items: []ArchivedItem{}}
	res, err := runRclone(ctx, s.cfg, env, s.rcloneBin, "lsjson", "--files-only", s.cfg.Remote)
	if err != nil {
		if strings.Contains(strings.ToLower(string(res.Stderr)), "directory not found") {
			return rep, nil
		}
		return rep, err
	}
	var entries []rcloneJSONEntry
	if err := json.Unmarshal(res.Stdout, &entries); err != nil {
		return rep, fmt.Errorf("bank: decode rclone lsjson: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir {
			rep.Items = append(rep.Items, ArchivedItem{
				Name: e.Name, Path: e.Path, Size: e.Size, ModTime: e.ModTime,
			})
		}
	}
	slices.SortFunc(rep.Items, func(a, b ArchivedItem) int { return cmp.Compare(a.Name, b.Name) })
	return rep, nil
}

// RestoreArchive downloads name (preferring CacheRemote, else Remote) and restores it into memory/archive/.
func RestoreArchive(ctx context.Context, opts ArchiveOptions, name string) (ArchiveRestoreReport, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || strings.ContainsAny(name, `/\`) {
		return ArchiveRestoreReport{}, fmt.Errorf("bank: invalid archive name %q", name)
	}
	s, err := resolveArchiveSetup(opts)
	if err != nil {
		return ArchiveRestoreReport{}, err
	}
	if err := requireOffDiskEnabled(s.cfg); err != nil {
		return ArchiveRestoreReport{}, err
	}
	if err := os.MkdirAll(s.archiveDir, 0o755); err != nil {
		return ArchiveRestoreReport{}, fmt.Errorf("bank: create archive dir: %w", err)
	}
	unlock, err := acquireArchiveLock(ctx, s.lockPath)
	if err != nil {
		return ArchiveRestoreReport{}, err
	}
	defer unlock()
	env, err := RcloneEnv(ctx, s.cfg, s.vaultPath)
	if err != nil {
		return ArchiveRestoreReport{}, err
	}
	tmpDir, err := os.MkdirTemp("", "claude-mem-restore-*")
	if err != nil {
		return ArchiveRestoreReport{}, fmt.Errorf("bank: create restore temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	localPath := filepath.Join(tmpDir, name)
	source, err := downloadArchive(ctx, s, env, name, localPath)
	if err != nil {
		return ArchiveRestoreReport{}, err
	}
	extracted, skipped, err := extractArchiveBundle(ctx, localPath, name, s.archiveDir, tmpDir, s.zstdBin, opts.Force)
	if err != nil {
		return ArchiveRestoreReport{}, err
	}
	return ArchiveRestoreReport{
		ArchiveDir: s.archiveDir, Source: source, Name: name, Extracted: extracted, Skipped: skipped,
	}, nil
}

func downloadArchive(ctx context.Context, s archiveSetup, env []string, name, localPath string) (string, error) {
	if s.cfg.CacheRemote != "" {
		src := joinRemote(s.cfg.CacheRemote, name)
		if _, err := runRclone(ctx, s.cfg, env, s.rcloneBin, "copyto", src, localPath); err == nil {
			return src, nil
		}
	}
	src := joinRemote(s.cfg.Remote, name)
	if _, err := runRclone(ctx, s.cfg, env, s.rcloneBin, "copyto", src, localPath); err != nil {
		return "", err
	}
	return src, nil
}

func extractArchiveBundle(
	ctx context.Context,
	srcPath, name, archiveDir, tmpDir, zstdBin string,
	force bool,
) (int, int, error) {
	switch {
	case strings.HasSuffix(name, ".tar.zst"):
		tarPath := filepath.Join(tmpDir, "restore.tar")
		if res, err := proc.Run(ctx, proc.Spec{
			Name: zstdBin, Args: []string{"-d", "-q", "-f", srcPath, "-o", tarPath},
		}); err != nil {
			return 0, 0, fmt.Errorf("bank: zstd decompress: %w: %s", err, strings.TrimSpace(string(res.Stderr)))
		}
		return extractTarFile(tarPath, archiveDir, force)
	case strings.HasSuffix(name, ".tar.gz"):
		f, err := os.Open(srcPath)
		if err != nil {
			return 0, 0, err
		}
		defer func() { _ = f.Close() }()
		gr, err := gzip.NewReader(f)
		if err != nil {
			return 0, 0, fmt.Errorf("bank: gzip open: %w", err)
		}
		defer func() { _ = gr.Close() }()
		return extractTarReader(gr, archiveDir, force)
	case strings.HasSuffix(name, ".tar"):
		return extractTarFile(srcPath, archiveDir, force)
	default:
		return restoreSingleFile(srcPath, filepath.Join(archiveDir, name), force)
	}
}

func extractTarFile(tarPath, archiveDir string, force bool) (int, int, error) {
	f, err := os.Open(tarPath)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = f.Close() }()
	return extractTarReader(f, archiveDir, force)
}

func extractTarReader(r io.Reader, archiveDir string, force bool) (int, int, error) {
	tr := tar.NewReader(r)
	extracted, skipped := 0, 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return extracted, skipped, nil
		}
		if err != nil {
			return extracted, skipped, fmt.Errorf("bank: read tar entry: %w", err)
		}
		rel := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		if rel == "" || rel == "." || hdr.Typeflag == tar.TypeDir {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(rel)) || hdr.Typeflag != tar.TypeReg {
			return extracted, skipped, fmt.Errorf("bank: unsafe or unsupported tar entry %q", hdr.Name)
		}
		dst := filepath.Join(archiveDir, filepath.FromSlash(rel))
		if !force {
			if _, err := os.Stat(dst); err == nil {
				skipped++
				continue
			}
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return extracted, skipped, fmt.Errorf("bank: read %s: %w", rel, err)
		}
		if err := writeRestoredFile(dst, data, hdr.FileInfo().Mode().Perm()); err != nil {
			return extracted, skipped, err
		}
		extracted++
	}
}

func restoreSingleFile(srcPath, dst string, force bool) (int, int, error) {
	if !force {
		if _, err := os.Stat(dst); err == nil {
			return 0, 1, nil
		}
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return 0, 0, err
	}
	if err := writeRestoredFile(dst, data, 0o644); err != nil {
		return 0, 0, err
	}
	return 1, 0, nil
}

func writeRestoredFile(dst string, data []byte, perm fs.FileMode) error {
	if perm == 0 {
		perm = 0o644
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("bank: create restore dir: %w", err)
	}
	return fsx.WriteAtomic(dst, data, perm)
}
