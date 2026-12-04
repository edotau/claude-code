package tools

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// Install script URLs, verified by downloading and reading each one (callers below pass the env/args each needs).
var (
	claudeInstallScriptURL  = "https://claude.ai/install.sh"
	copilotInstallScriptURL = "https://gh.io/copilot-install"
	codexReleaseURL         = "https://api.github.com/repos/openai/codex/releases/latest"
	piReleaseBaseURL        = "https://github.com/earendil-works/pi/releases/download"
	agyInstallScriptURL     = "https://antigravity.google/cli/install.sh"
	tailscaleInstallScript  = "https://tailscale.com/install.sh"
	tailscaleStaticURL      = "https://pkgs.tailscale.com/stable/"
)

// installCmdTimeout bounds each installer subprocess so a hung prompt or network never blocks the command forever.
const installCmdTimeout = 10 * time.Minute

// installWaitDelay is how long Wait lingers after the kill for a grandchild holding the output pipe.
const installWaitDelay = 5 * time.Second

var httpClient = &http.Client{Timeout: 3 * time.Minute}

// goosOverride/goarchOverride pick the codex asset; vars so tests can select another platform.
var goosOverride, goarchOverride = runtime.GOOS, runtime.GOARCH

// maxDownload caps one installer download; a var so tests can lower it.
var maxDownload int64 = 512 << 20

// httpGet fetches url and returns the body; non-2xx is an error.
func httpGet(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "claude-code-tools")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxDownload+1))
	if err == nil && int64(len(b)) > maxDownload {
		return nil, fmt.Errorf("%s: response exceeds %d bytes", url, maxDownload)
	}
	return b, err
}

// runInstallScript downloads url to a temp file and runs `bash <file> [args...]` with env added, never piped to sh.
func runInstallScript(ctx context.Context, w io.Writer, dryRun bool, url string, args, env []string) error {
	fmt.Fprintf(w, "  script   %s %v\n", url, args)
	if dryRun {
		fmt.Fprintln(w, assets.ToolsDryRun("download and run the installer"))
		return nil
	}
	data, err := httpGet(ctx, url)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "claude-code-install-*.sh")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return runLogged(ctx, w, env, "bash", append([]string{f.Name()}, args...)...)
}

// runLogged runs name under installCmdTimeout with a credential-free agent env plus env, streaming output to w.
func runLogged(ctx context.Context, w io.Writer, env []string, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, installCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = agent.EnvSpec{Mode: agent.EnvAgent, Set: env}.Environ(agent.ProbeContext(ctx, "")) // no credential or login
	cmd.Stdout, cmd.Stderr = w, w
	cmd.WaitDelay = installWaitDelay
	return cmd.Run()
}

// installClaude runs Anthropic's installer, which itself lands in ~/.local/share/claude/versions + ~/.local/bin/claude.
func installClaude(ctx context.Context, w io.Writer, _ string, dryRun bool) error {
	return runInstallScript(ctx, w, dryRun, claudeInstallScriptURL, nil, nil)
}

// redirectToBinDir logs why the install moves to paths.BinDir() and returns it.
func redirectToBinDir(w io.Writer, reason string) string {
	corrected := paths.BinDir()
	fmt.Fprintf(w, "  into     %s (%s; installing into BinDir instead)\n", corrected, reason)
	return corrected
}

// installCopilot sets PREFIX=filepath.Dir(dir) so it lands in dir; a non-bin/ dir installs to paths.BinDir().
func installCopilot(ctx context.Context, w io.Writer, dir string, dryRun bool) error {
	if filepath.Base(dir) != "bin" {
		dir = redirectToBinDir(w, "not a bin/ dir")
	}
	return runInstallScript(ctx, w, dryRun, copilotInstallScriptURL, nil, []string{"PREFIX=" + filepath.Dir(dir)})
}

// PiPin is Pi's exact version (plan D3); bump it only with internal/pi/register.go and the guard rechecked.
const (
	piNpmPackage = "@earendil-works/pi-coding-agent"
	PiPin        = "1.6.0"
	piMinNode    = "22.19"
)

var errNoPiNode = errors.New("no Node " + piMinNode + "+ on PATH, under nvm or under mise")

// installPi prefers the official standalone GitHub Release binary (SHA-256 verified) and falls back to npm.
func installPi(ctx context.Context, w io.Writer, dir string, dryRun bool) error {
	if !paths.SamePath(dir, paths.BinDir()) {
		dir = redirectToBinDir(w, "pi links only from this config dir's bin/")
	}
	if piAssetName(goosOverride, goarchOverride) != "" {
		err := installPiStandalone(ctx, w, dir, dryRun)
		if err == nil || errors.Is(err, errPiChecksum) {
			return err
		}
		fmt.Fprintf(w, "  fallback standalone failed (%v); trying npm\n", err)
	}
	return installPiNpm(ctx, w, dir, dryRun)
}

// installPiNpm installs the pinned Pi into <state>/pi/npm without lifecycle scripts and links dir/pi to its bin.
func installPiNpm(ctx context.Context, w io.Writer, dir string, dryRun bool) error {
	prefix := piPrefix()
	args := []string{"install", "--prefix", prefix, "--ignore-scripts", "--no-fund", "--no-audit", piNpmPackage + "@" + PiPin}
	target := filepath.Join(prefix, "node_modules", ".bin", "pi")
	link := filepath.Join(dir, "pi")
	if dryRun {
		fmt.Fprintf(w, "  npm      %s; link %s -> %s\n", strings.Join(append([]string{"npm"}, args...), " "), link, target)
		return nil
	}
	nodeDir, npm, err := requirePiNode(ctx)
	if err != nil {
		return err
	}
	if err := runLogged(ctx, w, pathEnv(nodeDir), npm, args...); err != nil {
		return fmt.Errorf("pi: npm install: %w", err)
	}
	if _, err := os.Stat(target); err != nil {
		return fmt.Errorf("pi: npm install left no %s: %w", target, err)
	}
	return withBinLock(dir, func() error {
		fmt.Fprintf(w, "  link     %s -> %s\n", link, target)
		return paths.SwapSymlink(target, link)
	})
}

func piPrefix() string { return filepath.Join(paths.StateDir(), "pi", "npm") }

// requirePiNode returns the bin dir to prepend to the npm child's PATH ("" for PATH's node) and the npm beside it.
func requirePiNode(ctx context.Context) (string, string, error) {
	fix := depFix(deps[slices.IndexFunc(deps, func(d dep) bool { return d.Name == "node" })])
	node, _ := depLookPath("node") // absent is "too old": nvm and mise candidates still get tried
	nvm := nvmDir()
	mise := miseDir()
	dir, err := pickPiNode(ctx, node, nvm, mise, true)
	if err != nil && nodeOK(ctx, node) {
		return "", "", fmt.Errorf("pi: npm not on PATH (Node %s+ needed); run: %s", piMinNode, fix)
	}
	if err != nil {
		seen := "no node on PATH"
		if node != "" {
			seen = fmt.Sprintf("PATH node %q", textutil.FirstVersion(versionOutput(ctx, node, versionProbeTimeout, "--version")))
		}
		hint := fmt.Sprintf("%s, or install Node %s+ with nvm", fix, piMinNode)
		if st, e := os.Stat(mise); e == nil && st.IsDir() {
			hint = "mise install node@22"
		}
		return "", "", fmt.Errorf("pi: no Node %s+ found (%s; looked in nvm dir %q, mise dir %q); run: %s", piMinNode, seen, nvm, mise, hint)
	}
	return dir, npmIn(dir), nil
}

// OpencodePin is opencode's exact V2 version; it ships on npm as @opencode/cli, installed under ~/.opencode.
const (
	opencodeNpmPackage = "@opencode/cli"
	OpencodePin        = "2.4.4"
)

func installOpencode(ctx context.Context, w io.Writer, dir string, dryRun bool) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	src := filepath.Join(home, ".opencode", "bin", "opencode")
	if dryRun {
		return installOpencodeLocked(ctx, w, dir, src, dryRun)
	}
	return paths.WithFileLock(src, func() error { return installOpencodeLocked(ctx, w, dir, src, dryRun) })
}

// installOpencodeLocked is installOpencode's body, run holding the cross-process lock on src.
func installOpencodeLocked(ctx context.Context, w io.Writer, dir, src string, dryRun bool) error {
	row, _ := agent.LookupSchema("opencode")
	bound, wild := boundParts(row.CLI.MaxVersion)
	maxMajor, err := strconv.Atoi(bound)
	if !wild || err != nil || maxMajor < 1 {
		return fmt.Errorf("opencode: invalid roster major cap %q", row.CLI.MaxVersion)
	}
	// Each install gets its own prefix, so the running version stays intact until the launcher switches.
	versions := filepath.Join(filepath.Dir(filepath.Dir(src)), "versions")
	link := filepath.Join(dir, "opencode")
	if dryRun {
		fmt.Fprintf(w, "  npm      npm install -g --prefix %s/<new> %s@%s; link %s -> %s\n", versions, opencodeNpmPackage, OpencodePin, link, src)
		return nil
	}
	npm := npmIn("")
	if npm == "" {
		return errors.New("opencode: npm not on PATH (Node needed)")
	}
	if err := os.MkdirAll(versions, 0o755); err != nil {
		return fmt.Errorf("opencode: %w", err)
	}
	staged, err := os.MkdirTemp(versions, OpencodePin+"-")
	if err != nil {
		return fmt.Errorf("opencode: %w", err)
	}
	args := []string{"install", "-g", "--prefix", staged, "--no-fund", "--no-audit", opencodeNpmPackage + "@" + OpencodePin}
	if err := runLogged(ctx, w, nil, npm, args...); err != nil {
		_ = os.RemoveAll(staged)
		return fmt.Errorf("opencode: npm install: %w", err)
	}
	stagedBin := filepath.Join(staged, "bin", "opencode")
	if err := refuseOpencodeMajor(ctx, w, stagedBin, maxMajor); err != nil {
		return discardStaged(staged, err)
	}
	prev := versionPrefix(versions, src) // the prefix src points at before the switch; kept for in-flight launches
	if err := paths.SwapSymlink(stagedBin, src); err != nil {
		_ = os.RemoveAll(staged)
		return fmt.Errorf("opencode: switch launcher: %w", err)
	}
	pruneOpencodeVersions(versions, staged, prev)
	if filepath.Clean(link) == filepath.Clean(src) {
		return nil // dir is the install's own bin dir: src is already the launcher
	}
	return withBinLock(dir, func() error {
		fmt.Fprintf(w, "  link     %s -> %s\n", link, src)
		return paths.SwapSymlink(src, link)
	})
}

// pruneOpencodeVersions removes every staged prefix under versions except keep, best effort.
func pruneOpencodeVersions(versions string, keep ...string) {
	entries, err := os.ReadDir(versions)
	if err != nil {
		return
	}
	for _, e := range entries {
		if p := filepath.Join(versions, e.Name()); !slices.Contains(keep, p) {
			_ = os.RemoveAll(p)
		}
	}
}

// discardStaged removes a refused staged prefix; a failed removal joins cause, naming the binary left behind.
func discardStaged(staged string, cause error) error {
	if err := os.RemoveAll(staged); err != nil {
		return errors.Join(cause, fmt.Errorf("remove refused binary %s: %w", filepath.Join(staged, "bin", "opencode"), err))
	}
	return cause
}

// versionPrefix is the versions/<prefix> dir launcher resolves into, or "" when it is not a versioned install.
func versionPrefix(versions, launcher string) string {
	target, err := filepath.EvalSymlinks(launcher)
	if err != nil {
		return ""
	}
	canon, err := filepath.EvalSymlinks(versions)
	if err != nil {
		canon = versions
	}
	rel, err := filepath.Rel(canon, target)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	return filepath.Join(versions, first)
}

func refuseOpencodeMajor(ctx context.Context, w io.Writer, bin string, maxMajor int) error {
	version := FirstVersionLine(ctx, bin, versionProbeTimeout)
	major := textutil.VersionMajor(version)
	if major == 0 {
		fmt.Fprintf(w, "  refuse   opencode %q (version unknown)\n", version)
		return fmt.Errorf("opencode version probe of %s failed or unparsable", bin)
	}
	if major <= maxMajor {
		return nil
	}
	fmt.Fprintf(w, "  refuse   opencode %s (major %d > %d)\n", version, major, maxMajor)
	return fmt.Errorf("opencode installed %s; harness supports <%d.0",
		version, maxMajor+1)
}

// runSelfUpdate prints and runs `<bin> update`, skipping the exec on dry-run.
func runSelfUpdate(ctx context.Context, w io.Writer, bin string, dryRun bool) error {
	fmt.Fprintf(w, "  exec     %s update\n", bin)
	if dryRun {
		return nil
	}
	return runLogged(ctx, w, nil, bin, "update")
}

// installAgy runs Google's installer into ~/.local/bin, where Link finds agy for bin/gemini; dir/agy would go unlinked.
func installAgy(ctx context.Context, w io.Writer, _ string, dryRun bool) error {
	local := localBinDir()
	if local == "" {
		return errors.New("agy: no home directory for ~/.local/bin")
	}
	return runInstallScript(ctx, w, dryRun, agyInstallScriptURL, []string{"--dir", local}, nil)
}

// updateAgy runs the installed binary's own updater; a missing binary falls back to a fresh install.
func updateAgy(ctx context.Context, w io.Writer, dir string, dryRun bool) error {
	bin, err := paths.AgentBin("agy")
	if err != nil {
		bin, err = paths.LookPathReal("agy")
	}
	if err != nil {
		return installAgy(ctx, w, dir, dryRun)
	}
	return runSelfUpdate(ctx, w, bin, dryRun)
}

// ghRelease is the subset of a GitHub releases/latest response this package reads.
type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

// ghAsset is one downloadable file of a release.
type ghAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

// codexAssetName is the codex release asset for goos/goarch (musl on Linux), or "" when unmapped.
func codexAssetName(goos, goarch string) string {
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[goarch]
	if arch == "" {
		return ""
	}
	switch goos {
	case "linux":
		return "codex-" + arch + "-unknown-linux-musl.tar.gz"
	case "darwin":
		return "codex-" + arch + "-apple-darwin.tar.gz"
	default:
		return ""
	}
}

// selectCodexAsset finds the download URL for goos/goarch among release's assets.
func selectCodexAsset(release ghRelease, goos, goarch string) (url, name string, err error) {
	name = codexAssetName(goos, goarch)
	if name == "" {
		return "", "", fmt.Errorf("codex: no release asset mapped for %s/%s", goos, goarch)
	}
	if i := slices.IndexFunc(release.Assets, func(a ghAsset) bool { return a.Name == name }); i >= 0 {
		return release.Assets[i].URL, name, nil
	}
	return "", "", fmt.Errorf("codex: asset %s not found in release %s", name, release.TagName)
}

// extractTarGzSingleFile returns the bytes of the one regular file in a .tar.gz, the shape of every codex asset.
func extractTarGzSingleFile(data []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("empty archive: %w", err)
	}
	if hdr.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("first entry %s is not a regular file", hdr.Name)
	}
	bin, err := io.ReadAll(io.LimitReader(tr, maxDownload+1))
	if err != nil {
		return nil, err
	}
	if int64(len(bin)) > maxDownload {
		return nil, fmt.Errorf("archive entry %s exceeds %d bytes", hdr.Name, maxDownload)
	}
	rest, err := io.Copy(io.Discard, io.LimitReader(gz, maxDownload+1)) // reading to EOF verifies the gzip checksum
	if err != nil {
		return nil, fmt.Errorf("gzip stream: %w", err)
	}
	if rest > maxDownload {
		return nil, fmt.Errorf("archive tail exceeds %d bytes", maxDownload)
	}
	return bin, nil
}

// codexCompanions ship as their own release assets beside codex; 0.163+ refuses tool calls without its host.
var codexCompanions = []string{"codex-code-mode-host"}

// installCodex extracts the latest release and its companions into BinDir(), never another dir.
func installCodex(ctx context.Context, w io.Writer, dir string, dryRun bool) error {
	if !paths.SamePath(dir, paths.BinDir()) {
		dir = redirectToBinDir(w, "codex ships real release binaries")
	}
	fmt.Fprintf(w, "  github   %s\n", codexReleaseURL)
	data, err := httpGet(ctx, codexReleaseURL)
	if err != nil {
		return err
	}
	var rel ghRelease
	if err := json.Unmarshal(data, &rel); err != nil {
		return fmt.Errorf("codex: release %w", err)
	}
	dlURL, assetName, err := selectCodexAsset(rel, goosOverride, goarchOverride)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "  release  %s %s\n", rel.TagName, assetName)
	if dryRun {
		fmt.Fprintln(w, assets.ToolsDryRun("download and extract codex + "+strings.Join(codexCompanions, ", ")))
		return nil
	}
	all, err := stageCodex(ctx, rel, assetName, dlURL)
	if err != nil {
		return err
	}
	return installBinaries(w, dir, all)
}

type stagedBinary struct {
	name string
	bin  []byte
}

// priorFile is a target's content before a release swap; existed=false means the file was new.
type priorFile struct {
	name    string
	data    []byte
	existed bool
}

// installBinaries writes all into dir as one locked transaction; a failed write restores the replaced files.
func installBinaries(w io.Writer, dir string, all []stagedBinary) error {
	return withBinLock(dir, func() error {
		prior := make([]priorFile, 0, len(all))
		for _, s := range all {
			data, err := os.ReadFile(filepath.Join(dir, s.name))
			if err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("snapshot %s: %w", s.name, err)
			}
			prior = append(prior, priorFile{s.name, data, err == nil})
		}
		for i, s := range all {
			if err := installBinary(w, dir, s.name, s.bin); err != nil {
				return errors.Join(err, rollbackBinaries(dir, prior[:i]))
			}
		}
		return nil
	})
}

// rollbackBinaries restores each file to its snapshot, removing ones that did not exist before; lock held by caller.
func rollbackBinaries(dir string, done []priorFile) error {
	var errs []error
	for _, p := range done {
		dest := filepath.Join(dir, p.name)
		if !p.existed {
			errs = append(errs, os.Remove(dest))
			continue
		}
		errs = append(errs, installBinary(io.Discard, dir, p.name, p.data))
	}
	return errors.Join(errs...)
}

// stageCodex downloads every asset before writing any, so a failure leaves the old install untouched.
func stageCodex(ctx context.Context, rel ghRelease, assetName, dlURL string) ([]stagedBinary, error) {
	var all []stagedBinary
	codexBin, err := fetchReleaseBinary(ctx, "codex", dlURL)
	if err != nil {
		return nil, err
	}
	for _, name := range codexCompanions {
		asset := strings.Replace(assetName, "codex", name, 1)
		i := slices.IndexFunc(rel.Assets, func(a ghAsset) bool { return a.Name == asset })
		if i < 0 {
			return nil, fmt.Errorf("codex: companion asset %s not found in release %s", asset, rel.TagName)
		}
		bin, err := fetchReleaseBinary(ctx, name, rel.Assets[i].URL)
		if err != nil {
			return nil, err
		}
		all = append(all, stagedBinary{name, bin})
	}
	return append(all, stagedBinary{"codex", codexBin}), nil
}

// fetchReleaseBinary downloads one single-file .tar.gz release asset and returns the binary inside.
func fetchReleaseBinary(ctx context.Context, name, url string) ([]byte, error) {
	tgz, err := httpGet(ctx, url)
	if err != nil {
		return nil, err
	}
	bin, err := extractTarGzSingleFile(tgz)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return bin, nil
}

// tailscaleAppBin is the CLI inside the macOS app; the cask puts nothing on PATH.
var tailscaleAppBin = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"

// installTailscaleCask runs `brew install --cask tailscale-app`; brew itself skips an installed app.
func installTailscaleCask(ctx context.Context, w io.Writer, dryRun bool) error {
	fmt.Fprintln(w, "  exec     brew install --cask tailscale-app")
	if dryRun {
		return nil
	}
	brew, err := exec.LookPath("brew")
	if err != nil {
		return errors.New("tailscale: brew not found; install Homebrew or see https://tailscale.com/download")
	}
	return runLogged(ctx, w, nil, brew, "install", "--cask", "tailscale-app")
}

// linkTailscaleCLI writes ~/.local/bin/tailscale exec'ing the app's CLI (Tailscale's documented alias, no admin).
func linkTailscaleCLI(w io.Writer, dryRun bool) error {
	local := localBinDir()
	if local == "" {
		return errors.New("tailscale: no home directory for ~/.local/bin")
	}
	dst := filepath.Join(local, "tailscale")
	if _, err := os.Stat(dst); err == nil { // Stat follows links: a dangling link is rewritten, not kept
		fmt.Fprintln(w, "  keep     "+dst)
		return nil
	}
	fmt.Fprintf(w, "  cli      %s → %s\n", dst, tailscaleAppBin)
	if dryRun {
		return nil
	}
	if _, err := os.Stat(tailscaleAppBin); err != nil {
		return fmt.Errorf("tailscale: app CLI missing after install: %w", err)
	}
	return installBinaryLocked(w, local, "tailscale", []byte("#!/bin/sh\nexec \""+tailscaleAppBin+"\" \"$@\"\n"))
}

// tailscaleNoRoot says why the official script cannot run (not uid 0, no sudo or doas), or "" when it can; a test seam.
var tailscaleNoRoot = func() string {
	if os.Geteuid() == 0 {
		return ""
	}
	for _, c := range []string{"sudo", "doas"} {
		if _, err := exec.LookPath(c); err == nil {
			return ""
		}
	}
	return "sudo and doas not found"
}

// tailscaleStaticBins are the only archive members the no-root install keeps, in write order.
var tailscaleStaticBins = []string{"tailscale", "tailscaled"}

// tarWanted is hdr's base name when it is a regular file in want, local to the archive, at most one directory deep.
func tarWanted(hdr *tar.Header, want []string) (string, bool) {
	clean := path.Clean(hdr.Name)
	local := !path.IsAbs(clean) && clean != ".." && !strings.HasPrefix(clean, "../")
	base := path.Base(clean)
	return base, hdr.Typeflag == tar.TypeReg && local && strings.Count(clean, "/") <= 1 && slices.Contains(want, base)
}

// extractTarGzFiles returns the regular files named in want at the archive top level or one directory down.
func extractTarGzFiles(data []byte, want []string) (map[string][]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr, got := tar.NewReader(gz), map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return got, nil
		}
		if err != nil {
			return nil, err
		}
		base, ok := tarWanted(hdr, want)
		if !ok {
			continue
		}
		bin, err := io.ReadAll(io.LimitReader(tr, maxDownload+1))
		if err != nil {
			return nil, err
		}
		if int64(len(bin)) > maxDownload {
			return nil, fmt.Errorf("archive entry %s exceeds %d bytes", hdr.Name, maxDownload)
		}
		got[base] = bin
	}
}

// fetchTailscaleStatic downloads the tarball, verifies its .sha256 and returns tailscale and tailscaled.
func fetchTailscaleStatic(ctx context.Context, url string) ([]stagedBinary, error) {
	tgz, err := httpGet(ctx, url)
	if err != nil {
		return nil, err
	}
	sumFile, err := httpGet(ctx, url+".sha256")
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(tgz)
	if f := strings.Fields(string(sumFile)); len(f) == 0 || !strings.EqualFold(f[0], hex.EncodeToString(sum[:])) {
		return nil, fmt.Errorf("tailscale: %s sha256 does not match %s.sha256; nothing written", url, url)
	}
	files, err := extractTarGzFiles(tgz, tailscaleStaticBins)
	if err != nil {
		return nil, fmt.Errorf("tailscale: %w", err)
	}
	out := make([]stagedBinary, 0, len(tailscaleStaticBins))
	for _, name := range tailscaleStaticBins {
		bin, ok := files[name]
		if !ok {
			return nil, fmt.Errorf("tailscale: %s not found in %s", name, url)
		}
		out = append(out, stagedBinary{name, bin})
	}
	return out, nil
}

// tailscaleStaticAsset is the static tarball URL for goarchOverride from Tailscale's package index.
func tailscaleStaticAsset(ctx context.Context) (string, error) {
	if goarchOverride != "amd64" && goarchOverride != "arm64" {
		return "", fmt.Errorf("tailscale: no static build mapped for %s", goarchOverride)
	}
	raw, err := httpGet(ctx, tailscaleStaticURL+"?mode=json")
	if err != nil {
		return "", err
	}
	var index struct{ Tarballs map[string]string }
	if err := json.Unmarshal(raw, &index); err != nil {
		return "", fmt.Errorf("tailscale: package index %w", err)
	}
	name := index.Tarballs[goarchOverride]
	if name == "" || path.Base(name) != name {
		return "", fmt.Errorf("tailscale: no usable %s tarball in the package index", goarchOverride)
	}
	return tailscaleStaticURL + name, nil
}

// installTailscaleStatic puts the static tarball's binaries in ~/.local/bin; reason is why there is no root.
func installTailscaleStatic(ctx context.Context, w io.Writer, dryRun bool, reason string) error {
	local := localBinDir()
	if local == "" {
		return errors.New("tailscale: no home directory for ~/.local/bin")
	}
	url, err := tailscaleStaticAsset(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "  static   %s (no root: %s)\n", url, reason)
	if dryRun {
		fmt.Fprintln(w, assets.ToolsDryRun("verify the sha256 and write "+strings.Join(tailscaleStaticBins, ", ")+" into "+local))
		return nil
	}
	bins, err := fetchTailscaleStatic(ctx, url)
	if err != nil {
		return err
	}
	if err := installBinaries(w, local, bins); err != nil {
		return err
	}
	dir := filepath.Join(paths.StateDir(), "tailscale")
	fmt.Fprintf(w, "  note     tailscaled is not started; as this user run: tailscaled --tun=userspace-networking"+
		" --state=%[1]s/tailscaled.state --socket=%[1]s/tailscaled.sock, then tailscale --socket=%[1]s/tailscaled.sock up\n", dir)
	return nil
}

// installTailscale is a system install, not into dir: brew cask on macOS; Linux the script, or static without root.
func installTailscale(ctx context.Context, w io.Writer, _ string, dryRun bool) error {
	switch goosOverride {
	case "linux":
		if reason := tailscaleNoRoot(); reason != "" {
			return installTailscaleStatic(ctx, w, dryRun, reason)
		}
		return runInstallScript(ctx, w, dryRun, tailscaleInstallScript, nil, nil)
	case "darwin":
		if _, err := os.Stat(tailscaleAppBin); err != nil { // app present (any installer): no cask, it asks for an admin password
			if err := installTailscaleCask(ctx, w, dryRun); err != nil {
				return err
			}
		}
		return linkTailscaleCLI(w, dryRun)
	}
	return fmt.Errorf("tailscale: no installer for %s; see https://tailscale.com/download", goosOverride)
}
