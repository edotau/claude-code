package bank

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/store/vault"
)

func TestInitAndLoadArchiveEnv(t *testing.T) {
	dir := t.TempDir()
	envPath := DefaultArchiveEnvPath(filepath.Join(dir, "memory.db"))
	created, err := InitArchiveEnv(envPath)
	if err != nil || !created {
		t.Fatalf("InitArchiveEnv(first) = (%v, %v), want (true, nil)", created, err)
	}
	info, err := os.Stat(envPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stat %s = (%v, %v), want mode 0600", envPath, info, err)
	}
	custom := "MEMORY_ARCHIVE_REMOTE=custom_crypt:vault/mem\nMEMORY_ARCHIVE_CACHE_REMOTE=lan:cache\nMEMORY_ARCHIVE_MIN_AGE=7d\nMEMORY_ARCHIVE_BUNDLE=false\n"
	if err := os.WriteFile(envPath, []byte(custom), 0o600); err != nil {
		t.Fatal(err)
	}
	if created, err := InitArchiveEnv(envPath); err != nil || created {
		t.Fatalf("InitArchiveEnv(second) = (%v, %v), want (false, nil)", created, err)
	}
	cfg, err := LoadArchiveConfig(envPath, true)
	if err != nil {
		t.Fatalf("LoadArchiveConfig: %v", err)
	}
	if cfg.Remote != "custom_crypt:vault/mem" || cfg.CacheRemote != "lan:cache" || cfg.MinAge != "7d" || cfg.Bundle {
		t.Fatalf("loaded cfg = %+v, want file values", cfg)
	}
	t.Setenv("MEMORY_ARCHIVE_REMOTE", "env_remote:mem")
	t.Setenv("MEMORY_ARCHIVE_BUNDLE", "true")
	cfg, err = LoadArchiveConfig(envPath, true)
	if err != nil {
		t.Fatalf("LoadArchiveConfig(env override): %v", err)
	}
	if cfg.Remote != "env_remote:mem" || !cfg.Bundle {
		t.Fatalf("overridden cfg = %+v, want env overrides", cfg)
	}
}

func TestParseMinAge(t *testing.T) {
	cases := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"", 0, false},
		{"0", 0, false},
		{"14d", 14 * 24 * time.Hour, false},
		{"2w", 14 * 24 * time.Hour, false},
		{"6h", 6 * time.Hour, false},
		{"-1d", 0, true},
		{"bogus", 0, true},
	}
	for _, tc := range cases {
		got, err := parseMinAge(tc.in)
		if (err != nil) != tc.wantErr || (!tc.wantErr && got != tc.want) {
			t.Errorf("parseMinAge(%q) = (%v, %v), want (%v, err=%v)", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
}

const fakeRcloneTemplate = `#!/usr/bin/env bash
set -euo pipefail
if [[ "${RCLONE_CONFIG_PASS:-}" != "__PASS__" ]]; then
  echo "bad RCLONE_CONFIG_PASS=${RCLONE_CONFIG_PASS:-}" >&2
  exit 2
fi
ROOT="__ROOT__"
map_path() {
  local spec="$1"
  local remote="${spec%%:*}"
  local rest="${spec#*:}"
  rest="${rest#/}"
  printf '%s/%s/%s' "$ROOT" "$remote" "$rest"
}
if [[ "${1:-}" == "--config" ]]; then shift 2; fi
cmd="${1:-}"; shift
case "$cmd" in
  copyto)
    src="$1"; dst="$2"
    if [[ "$src" == *:* ]]; then src="$(map_path "$src")"; fi
    if [[ "$dst" == *:* ]]; then dst="$(map_path "$dst")"; fi
    mkdir -p "$(dirname "$dst")"
    cp "$src" "$dst"
    ;;
  lsjson)
    while [[ "${1:-}" == --* ]]; do shift; done
    target="$(map_path "$1")"
    if [[ ! -e "$target" ]]; then
      echo "directory not found" >&2
      exit 3
    fi
    /usr/bin/python3 - "$target" <<'PY'
import json, os, sys
t = sys.argv[1]
out = []
if os.path.isfile(t):
    st = os.stat(t)
    out.append({"Path": os.path.basename(t), "Name": os.path.basename(t), "Size": st.st_size, "ModTime": "2026-12-09T15:00:00Z", "IsDir": False})
else:
    for name in sorted(os.listdir(t)):
        p = os.path.join(t, name)
        st = os.stat(p)
        out.append({"Path": name, "Name": name, "Size": st.st_size, "ModTime": "2026-12-09T15:00:00Z", "IsDir": os.path.isdir(p)})
print(json.dumps(out))
PY
    ;;
  *)
    echo "unsupported fake rclone cmd: $cmd" >&2
    exit 4
    ;;
esac
`

func writeFakeRclone(t *testing.T, rootDir, wantPass string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "rclone")
	body := strings.NewReplacer("__PASS__", wantPass, "__ROOT__", rootDir).Replace(fakeRcloneTemplate)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func seedTestVault(t *testing.T, keyName, secret string) string {
	t.Helper()
	t.Setenv(vault.EnvKeyVar, strings.Repeat("ab", 32))
	t.Setenv("RCLONE_CONFIG_PASS", "")
	t.Setenv("RCLONE_PASSWORD_COMMAND", "")
	vaultPath := filepath.Join(t.TempDir(), "vault-v1.db")
	vs, _, _, err := vault.Init(t.Context(), vault.Options{Path: vaultPath})
	if err != nil {
		t.Fatalf("vault.Init: %v", err)
	}
	defer func() { _ = vs.Close() }()
	if err := vs.SetSecret(t.Context(), keyName, secret); err != nil {
		t.Fatalf("vault.SetSecret: %v", err)
	}
	return vaultPath
}

func seedArchiveFixture(t *testing.T, archiveDir string, now time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(archiveDir, "old"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-20 * 24 * time.Hour)
	for rel, body := range map[string]string{
		"old/a.md": "# old a\n",
		"b.md":     "# old b\n",
		"fresh.md": "# fresh\n",
	} {
		p := filepath.Join(archiveDir, filepath.FromSlash(rel))
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if rel != "fresh.md" {
			if err := os.Chtimes(p, oldTime, oldTime); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestOffloadListAndRestoreBundleWithVault(t *testing.T) {
	base := t.TempDir()
	bankDir := filepath.Join(base, "memory")
	archiveDir := filepath.Join(bankDir, "archive")
	now := time.Date(2026, 12, 9, 15, 30, 0, 0, time.UTC)
	seedArchiveFixture(t, archiveDir, now)

	vaultPath := seedTestVault(t, DefaultArchiveVaultKey, "test-pass-123")
	remoteRoot := filepath.Join(base, "remotes")
	opts := ArchiveOptions{
		BankDir:     bankDir,
		DBPath:      filepath.Join(base, "state", "memory.db"),
		VaultPath:   vaultPath,
		Remote:      "primary:vault/memory-archive",
		CacheRemote: "cache:vault/memory-archive",
		MinAge:      "14d",
		RcloneBin:   writeFakeRclone(t, remoteRoot, "test-pass-123"),
		Now:         func() time.Time { return now },
	}
	if dry, err := OffloadArchive(t.Context(), withDryRun(opts)); err != nil || dry.CandidateFiles != 2 || dry.RemovedLocal != 0 || dry.BundleName == "" {
		t.Fatalf("dry-run OffloadArchive = (%+v, %v)", dry, err)
	}
	rep, err := OffloadArchive(t.Context(), opts)
	if err != nil || rep.CandidateFiles != 2 || rep.UploadedFiles != 2 || rep.RemovedLocal != 2 || rep.BundleBytes == 0 {
		t.Fatalf("OffloadArchive = (%+v, %v)", rep, err)
	}
	assertPostOffloadState(t, archiveDir, remoteRoot, rep.BundleName)
	verifyListAndRestore(t, opts, archiveDir, rep)
}

func assertPostOffloadState(t *testing.T, archiveDir, remoteRoot, bundleName string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(archiveDir, "old")); !os.IsNotExist(err) {
		t.Fatalf("expected empty old/ subdir pruned, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(archiveDir, "fresh.md")); err != nil {
		t.Fatalf("fresh.md should remain: %v", err)
	}
	if _, err := os.Stat(filepath.Join(remoteRoot, "cache", "vault", "memory-archive", bundleName)); err != nil {
		t.Fatalf("bundle missing from cache remote: %v", err)
	}
}

func verifyListAndRestore(t *testing.T, opts ArchiveOptions, archiveDir string, rep ArchiveReport) {
	t.Helper()
	listed, err := ListArchives(t.Context(), opts)
	if err != nil || len(listed.Items) != 1 || listed.Items[0].Name != rep.BundleName || listed.Items[0].Size != rep.BundleBytes {
		t.Fatalf("ListArchives = (%+v, %v)", listed, err)
	}
	restored, err := RestoreArchive(t.Context(), opts, rep.BundleName)
	if err != nil || restored.Extracted != 2 || restored.Skipped != 0 {
		t.Fatalf("RestoreArchive = (%+v, %v)", restored, err)
	}
	gotA, err := os.ReadFile(filepath.Join(archiveDir, "old", "a.md"))
	if err != nil || string(gotA) != "# old a\n" {
		t.Fatalf("restored old/a.md = (%q, %v)", gotA, err)
	}
	again, err := RestoreArchive(t.Context(), opts, rep.BundleName)
	if err != nil || again.Extracted != 0 || again.Skipped != 2 {
		t.Fatalf("RestoreArchive(skip existing) = (%+v, %v)", again, err)
	}
}

func withDryRun(opts ArchiveOptions) ArchiveOptions {
	opts.DryRun = true
	return opts
}
