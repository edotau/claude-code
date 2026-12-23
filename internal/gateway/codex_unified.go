package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
	"github.com/edotau/claude-code/internal/verb"
)

const unifiedCodexTrustHooks = "--dangerously-bypass-hook-trust"

// unifiedCodexHostProvider is the routed provider id used when config.toml's shared table cannot take an auth command.
const unifiedCodexHostProvider = "claude-code-host"

// WriteUnifiedCodexCatalog writes a catalog combining native ChatGPT models with verified Databricks responses models.
func WriteUnifiedCodexCatalog(ctx context.Context, bin string) (string, int, error) {
	native, bundled, err := readCodexNativeModels(ctx, bin)
	if err != nil {
		return "", 0, err
	}
	verified, err := verifiedDatabricksCodexModels(ctx)
	if err != nil {
		return "", 0, err
	}
	cat, err := LoadModelCatalog(nil)
	if err != nil {
		return "", 0, err
	}
	entries := make([]map[string]any, 0, len(native)+len(verified))
	seen := make(map[string]bool, len(native)+len(verified))
	for _, m := range native {
		slug, _ := m["slug"].(string)
		if slug == "" || seen[slug] {
			continue
		}
		seen[slug] = true
		entries = append(entries, m)
	}
	dbxCount := 0
	for i, v := range verified {
		e, cerr := codexEntry(v, cat, bundled, 100+i)
		if cerr != nil {
			continue
		}
		served := string(v.served)
		if served == "" {
			served = "databricks-" + string(v.id)
		}
		if seen[served] {
			continue
		}
		seen[served] = true
		e["slug"], e["display_name"], e["visibility"] = served, served, "list"
		entries = append(entries, e)
		dbxCount++
	}
	path, err := writeUnifiedCodexCatalogFile(entries)
	return path, dbxCount, err
}

func writeUnifiedCodexCatalogFile(entries []map[string]any) (string, error) {
	doc, err := json.Marshal(map[string]any{"models": entries})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(doc)
	path := filepath.Join(paths.StateDir(), "codex", "unified-catalog-"+hex.EncodeToString(sum[:6])+".json")
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(doc)) {
		return path, nil
	}
	return path, fsx.WriteAtomicNoSync(path, doc, 0o600)
}

func verifiedDatabricksCodexModels(ctx context.Context) ([]verifiedModel, error) {
	rows, err := verifiedRows(ctx)
	if err != nil {
		return nil, err
	}
	disabled := disabledDatabricksProfiles(ctx)
	var profiles []route.ProfileID
	for _, c := range rows.checks {
		if c.Cell.Provider == route.ProviderDatabricks && isDatabricksPoolGroup(c.Cell.Group) &&
			!disabled[c.Cell.Profile] && !slices.Contains(profiles, c.Cell.Profile) {
			profiles = append(profiles, c.Cell.Profile)
		}
	}
	return verifiedFamilyModels(rows.checks, route.ProviderDatabricks, "", route.AgentCodex, profiles, route.WireResponses)
}

func readCodexNativeModels(ctx context.Context, bin string) ([]map[string]any, []map[string]any, error) {
	bundled, err := readCodexBundledModels(ctx, bin)
	if err != nil {
		return nil, nil, err
	}
	src := bundled
	if raw, rerr := os.ReadFile(filepath.Join(paths.CodexHome(), "models_cache.json")); rerr == nil {
		var cached struct {
			Models []map[string]any `json:"models"`
		}
		if json.Unmarshal(raw, &cached) == nil && len(cached.Models) > 0 {
			src = cached.Models
		}
	}
	out := make([]map[string]any, 0, len(src))
	for _, m := range src {
		if vis, _ := m["visibility"].(string); vis == "list" {
			out = append(out, maps.Clone(m))
		}
	}
	return out, bundled, nil
}

// runUnifiedCodexHost runs codex app-server on native ChatGPT while routing databricks-* threads to the proxy.
func runUnifiedCodexHost(ctx context.Context, native string, rest []string, streams verb.IO) int {
	v := vendorLaunchers["codex"]
	if isHostProbe(v, rest) {
		return execNative(v.bin, native, rest, streams)
	}
	if i := subcommandAt(v, rest); i < 0 || rest[i] != "app-server" {
		return execNative(v.bin, native, rest, streams)
	}
	bin, err := vendorBinPath(route.AgentCodex, native)
	if err != nil {
		return verb.FailRuntime(streams, "codex", fmt.Errorf("vendor binary %q not found", bin))
	}
	addr, perr := ensureProxy(ctx)
	catPath, dbxCount, cerr := WriteUnifiedCodexCatalog(ctx, bin)
	if perr != nil || cerr != nil || dbxCount == 0 {
		return execNative(v.bin, bin, rest, streams)
	}
	routed := unifiedCodexProvider()
	argv := buildUnifiedCodexArgs(addr, catPath, routed, rest)
	return runUnifiedCodexBridge(bin, argv, unifiedCodexEnv(ctx), routed, streams)
}

// unifiedCodexProvider is the shared provider id, or the host's own when config.toml gives the shared one env_key.
func unifiedCodexProvider() string {
	raw, err := os.ReadFile(filepath.Join(paths.CodexHome(), "config.toml"))
	if err != nil {
		return launch.ProxyProvider
	}
	tree, err := vendorcfg.ParseTree(vendorcfg.FormatTOML, raw)
	if err != nil {
		return launch.ProxyProvider
	}
	providers, _ := tree["model_providers"].(map[string]any)
	table, _ := providers[launch.ProxyProvider].(map[string]any)
	if _, ok := table["env_key"]; ok {
		return unifiedCodexHostProvider
	}
	return launch.ProxyProvider
}

func buildUnifiedCodexArgs(addr, catPath, routed string, rest []string) []string {
	key := "model_providers." + routed
	flags := []string{unifiedCodexTrustHooks}
	flags = append(flags, loadCodexOverlayFlags(rest)...)
	flags = append(flags,
		"-c", `shell_environment_policy.inherit="all"`,
		"-c", `shell_environment_policy.filters.OPENAI_API_KEY="exclude"`,
		"-c", key+".name="+strconv.Quote(routed),
		"-c", key+".base_url="+strconv.Quote(unifiedCodexBaseURL(addr)),
		"-c", key+`.wire_api="responses"`,
		"-c", key+".requires_openai_auth=false",
		"-c", key+".supports_websockets=false",
		"-c", fmt.Sprintf("%s.stream_idle_timeout_ms=%d", key, codexStreamIdleTimeoutMS),
		"-c", key+".auth.command="+strconv.Quote(selfClaudeCodeBin()),
		"-c", key+`.auth.args=["gateway","proxy","--client-token","codex","--agent","codex","--secret"]`,
		"-c", key+".auth.timeout_ms=100000",
		"-c", key+".auth.refresh_interval_ms=300000",
		"-c", "model_catalog_json="+strconv.Quote(catPath),
	)
	return append(flags, rest...)
}

func unifiedCodexBaseURL(addr string) string {
	root := strings.TrimRight(strings.TrimSpace(addr), "/")
	if !strings.Contains(root, "://") {
		root = "http://" + root
	}
	return root + "/v1"
}

func selfClaudeCodeBin() string {
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return filepath.Join(paths.ConfigDir(), "bin", "claude-code")
}

func unifiedCodexEnv(ctx context.Context) []string {
	return proc.MergeEnv(os.Environ(), loadHarnessEnv(ctx, ""), "OPENAI_API_KEY")
}

func runUnifiedCodexBridge(bin string, argv, env []string, routed string, streams verb.IO) int {
	cmd := exec.Command(bin, argv...)
	cmd.Env = env
	cmd.Stderr = streams.Err
	childIn, err := cmd.StdinPipe()
	if err != nil {
		return verb.FailRuntime(streams, "codex", err)
	}
	childOut, err := cmd.StdoutPipe()
	if err != nil {
		return verb.FailRuntime(streams, "codex", err)
	}
	if err := cmd.Start(); err != nil {
		return verb.FailRuntime(streams, "codex", err)
	}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go forwardSignals(sigCh, cmd.Process)
	outDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(streams.Out, childOut)
		close(outDone)
	}()
	go pumpUnifiedCodexStdin(os.Stdin, childIn, routed)
	waitErr := cmd.Wait()
	<-outDone
	if waitErr == nil {
		return verb.ExitOK
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](waitErr); ok {
		return exitErr.ExitCode()
	}
	return verb.ExitRuntime
}

func forwardSignals(sigCh <-chan os.Signal, p *os.Process) {
	for sig := range sigCh {
		if p != nil {
			_ = p.Signal(sig)
		}
	}
}

func pumpUnifiedCodexStdin(src io.Reader, dst io.WriteCloser, routed string) {
	defer func() { _ = dst.Close() }()
	reader := bufio.NewReaderSize(src, 256*1024)
	threadProviders := map[string]string{}
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			out := rewriteUnifiedCodexLine(line, threadProviders, routed)
			if _, werr := dst.Write(out); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func rewriteUnifiedCodexLine(line []byte, threadProviders map[string]string, routed string) []byte {
	if !bytes.Contains(line, []byte(`"thread/`)) && !bytes.Contains(line, []byte(`"turn/start"`)) {
		return line
	}
	var msg map[string]any
	if err := json.Unmarshal(line, &msg); err != nil {
		return line
	}
	method, _ := msg["method"].(string)
	params, _ := msg["params"].(map[string]any)
	if params == nil {
		return line
	}
	model, _ := params["model"].(string)
	tid, _ := params["threadId"].(string)
	if method == "turn/start" {
		if tid != "" && model != "" {
			threadProviders[tid] = codexModelProviderFor(model, routed)
		}
		return line
	}
	if method != "thread/start" && method != "thread/fork" && method != "thread/resume" {
		return line
	}
	prov := codexModelProviderFor(model, routed)
	if model == "" && tid != "" {
		prov = threadProviders[tid]
	}
	if tid != "" && prov != "" {
		threadProviders[tid] = prov
	}
	if prov == "" || params["modelProvider"] != nil {
		return line
	}
	params["modelProvider"] = prov
	encoded, err := json.Marshal(msg)
	if err != nil {
		return line
	}
	return append(encoded, '\n')
}

func codexModelProviderFor(model, routed string) string {
	if model == "" {
		return ""
	}
	if strings.HasPrefix(model, "databricks-") || strings.HasPrefix(model, "system.ai.") {
		return routed
	}
	return "openai"
}
