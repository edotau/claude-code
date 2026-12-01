package tools

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// errPiChecksum marks a SHA-256 verification failure, which never falls back to another installer source.
var errPiChecksum = errors.New("sha256 mismatch")

// PiNodeBinDir is the bin dir of the Node Pi runs on: "" when the PATH node serves, else the newest nvm or mise one.
func PiNodeBinDir(ctx context.Context) (string, error) {
	pathNode, _ := depLookPath("node")
	return pickPiNode(ctx, pathNode, nvmDir(), miseDir(), false)
}

// PiNodePathEnv is the child-only PATH=<node bin>:$PATH entry for launching Pi, or nil when standalone or PATH serves.
func PiNodePathEnv(ctx context.Context) []string {
	if _, err := os.Stat(piStandaloneBin()); err == nil {
		return nil
	}
	dir, err := PiNodeBinDir(ctx)
	if err != nil {
		return nil
	}
	return pathEnv(dir)
}

func pathEnv(dir string) []string {
	if dir == "" {
		return nil
	}
	return []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
}

func nvmDir() string {
	if d := os.Getenv("NVM_DIR"); d != "" {
		return d
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".nvm")
	}
	return ""
}

func nodeOK(ctx context.Context, node string) bool {
	if node == "" {
		return false
	}
	real, err := filepath.EvalSymlinks(node)
	if err != nil {
		real = node
	}
	line := ProbedVersionLine(real, func(p string) string { return versionOutput(ctx, p, versionProbeTimeout, "--version") })
	c, ok := textutil.CompareVersions(textutil.FirstVersion(line), piMinNode)
	return ok && c >= 0
}

// pickPiNode is the node bin dir ("" = PATH's); withNPM also requires an npm beside the picked node.
func pickPiNode(ctx context.Context, pathNode, nvm, mise string, withNPM bool) (string, error) {
	if nodeOK(ctx, pathNode) && (!withNPM || npmIn("") != "") {
		return "", nil
	}
	for _, n := range nodeCandidates(nvm, mise) {
		if nodeOK(ctx, n) && (!withNPM || npmIn(filepath.Dir(n)) != "") {
			return filepath.Dir(n), nil
		}
	}
	return "", errNoPiNode
}

// nodeCandidates globs nvm and mise installs, newest first, non-versions last; every dir stays until npm is checked.
func nodeCandidates(nvm, mise string) []string {
	var cands []string
	if nvm != "" {
		cands, _ = filepath.Glob(filepath.Join(nvm, "versions", "node", "v*", "bin", "node"))
	}
	if mise != "" {
		m, _ := filepath.Glob(filepath.Join(mise, "installs", "node", "*", "bin", "node"))
		cands = append(cands, m...)
	}
	ver := map[string]string{}
	for _, n := range cands {
		real, err := filepath.EvalSymlinks(n)
		if err != nil {
			real = n
		}
		if v := nodeVer(real); v != "" {
			if _, ok := textutil.CompareVersions(v, v); ok {
				ver[n] = v
			}
		}
	}
	slices.SortStableFunc(cands, func(a, b string) int {
		if (ver[a] == "") != (ver[b] == "") {
			if ver[a] == "" {
				return 1
			}
			return -1
		}
		c, _ := textutil.CompareVersions(ver[b], ver[a])
		return c
	})
	return cands
}

// miseDir is mise's data dir; Windows' %LOCALAPPDATA%\mise layout has no bin/ so its glob matches nothing.
func miseDir() string {
	if d := os.Getenv("MISE_DATA_DIR"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "mise")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "share", "mise")
	}
	return ""
}

// npmIn is the npm in dir (PATH's for ""), or "" when absent; LookPath follows links and adds Windows' npm.cmd.
func npmIn(dir string) string {
	if dir == "" {
		npm, _ := depLookPath("npm")
		return npm
	}
	npm, _ := exec.LookPath(filepath.Join(dir, "npm"))
	return npm
}

// nodeVer is the version in .../vX.Y.Z/bin/node (nvm's v prefix dropped).
func nodeVer(node string) string {
	return strings.TrimPrefix(filepath.Base(filepath.Dir(filepath.Dir(node))), "v")
}

// piAssetName is the official earendil-works/pi standalone archive for goos/goarch, or "" when unmapped.
func piAssetName(goos, goarch string) string {
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[goarch]
	if arch == "" {
		return ""
	}
	switch goos {
	case "darwin", "linux":
		return "pi-" + goos + "-" + arch + ".tar.gz"
	case "windows":
		return "pi-windows-" + arch + ".zip"
	}
	return ""
}

func piStandaloneRoot() string { return filepath.Join(paths.StateDir(), "pi", "standalone") }
func piStandaloneDir() string  { return filepath.Join(piStandaloneRoot(), "v"+PiPin) }

func piStandaloneBin() string {
	name := "pi"
	if goosOverride == "windows" {
		name = "pi.exe"
	}
	return filepath.Join(piStandaloneDir(), "pi", name)
}

// piInstalledBin returns the standalone Pi binary when present, else the npm-installed one, else "".
func piInstalledBin() string {
	for _, p := range []string{piStandaloneBin(), filepath.Join(piPrefix(), "node_modules", ".bin", "pi")} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func installPiStandalone(ctx context.Context, w io.Writer, dir string, dryRun bool) error {
	asset := piAssetName(goosOverride, goarchOverride)
	base := piReleaseBaseURL + "/v" + PiPin
	url, sumsURL := base+"/"+asset, base+"/SHA256SUMS"
	target, link := piStandaloneBin(), filepath.Join(dir, "pi")
	if dryRun {
		fmt.Fprintf(w, "  release  %s (verify SHA256SUMS); link %s -> %s\n", url, link, target)
		return nil
	}
	fmt.Fprintf(w, "  release  %s\n", url)
	sums, err := httpGet(ctx, sumsURL)
	if err != nil {
		return err
	}
	wantSum := parseSHA256Sums(sums, asset)
	if wantSum == "" {
		return fmt.Errorf("pi: %s missing from SHA256SUMS", asset)
	}
	archive, err := httpGet(ctx, url)
	if err != nil {
		return err
	}
	if got := sha256.Sum256(archive); !strings.EqualFold(wantSum, hex.EncodeToString(got[:])) {
		return fmt.Errorf("pi: %s %w against SHA256SUMS; nothing written", asset, errPiChecksum)
	}
	if err := stageAndSwapPi(asset, archive); err != nil {
		return err
	}
	return withBinLock(dir, func() error {
		fmt.Fprintf(w, "  link     %s -> %s\n", link, target)
		return paths.SwapSymlink(target, link)
	})
}

func stageAndSwapPi(asset string, archive []byte) error {
	root, dst := piStandaloneRoot(), piStandaloneDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(root, ".stage-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if err := extractPiArchive(asset, archive, stage); err != nil {
		return fmt.Errorf("pi: extract %s: %w", asset, err)
	}
	bin := filepath.Join(stage, "pi", filepath.Base(piStandaloneBin()))
	fi, err := os.Stat(bin)
	if err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("pi: archive %s missing %s", asset, filepath.Base(bin))
	}
	if goosOverride != "windows" {
		_ = os.Chmod(bin, fi.Mode()|0o111)
	}
	return swapPiReleaseDir(root, stage, dst)
}

func swapPiReleaseDir(root, stage, dst string) error {
	prev := dst + ".prev"
	_ = os.RemoveAll(prev)
	hadPrev := false
	if _, err := os.Stat(dst); err == nil {
		if err := os.Rename(dst, prev); err != nil {
			return err
		}
		hadPrev = true
	}
	if err := os.Rename(stage, dst); err != nil {
		if hadPrev {
			_ = os.Rename(prev, dst)
		}
		return err
	}
	_ = os.RemoveAll(prev)
	pruneOldPiStandalone(root, filepath.Base(dst))
	return nil
}

func pruneOldPiStandalone(root, keep string) {
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if n := e.Name(); strings.HasPrefix(n, "v") && n != keep {
			_ = os.RemoveAll(filepath.Join(root, n))
		}
	}
}

func parseSHA256Sums(raw []byte, filename string) string {
	for line := range strings.SplitSeq(string(raw), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && strings.TrimPrefix(f[1], "*") == filename {
			return f[0]
		}
	}
	return ""
}

func extractPiArchive(asset string, data []byte, dst string) error {
	if strings.HasSuffix(asset, ".zip") {
		return extractZipTree(data, dst)
	}
	return extractTarGzTree(data, dst)
}

func safeArchivePath(dst, name string) (string, error) {
	clean := path.Clean(strings.ReplaceAll(name, "\\", "/"))
	if clean == "." || clean == "" {
		return dst, nil
	}
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	return filepath.Join(dst, filepath.FromSlash(clean)), nil
}

func extractTarGzTree(data []byte, dst string) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer gz.Close()
	tr, total := tar.NewReader(gz), int64(0)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		out, err := safeArchivePath(dst, hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(out, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			n, err := writeArchiveFile(out, tr, os.FileMode(hdr.Mode)&0o777, maxDownload-total)
			total += n
			if err != nil {
				return err
			}
		}
	}
}

func extractZipTree(data []byte, dst string) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	var total int64
	for _, f := range zr.File {
		out, err := safeArchivePath(dst, f.Name)
		if err != nil {
			return err
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(out, 0o755); err != nil {
				return err
			}
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		n, werr := writeArchiveFile(out, rc, f.Mode()&0o777, maxDownload-total)
		_ = rc.Close()
		total += n
		if werr != nil {
			return werr
		}
	}
	return nil
}

func writeArchiveFile(dst string, r io.Reader, mode os.FileMode, budget int64) (int64, error) {
	if mode == 0 {
		mode = 0o644
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, io.LimitReader(r, budget+1))
	cerr := f.Close()
	if err != nil {
		return n, err
	}
	if n > budget {
		return n, fmt.Errorf("extracted archive exceeds %d bytes", maxDownload)
	}
	return n, cerr
}
