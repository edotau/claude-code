package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/verb"
)

const (
	agyHubReadyTimeout   = 15 * time.Second
	agyHubPollInterval   = 150 * time.Millisecond
	vscodeDetachThresh   = 3 * time.Second
	vscodeConnectGrace   = 60 * time.Second
	vscodeIdleDisconnect = 90 * time.Second
)

type hubActivity struct {
	seen     atomic.Bool
	inflight atomic.Int64
	lastNano atomic.Int64
}

func vscodeGUIBinPath() (string, error) {
	bin, _, err := resolveVSCodeCLI()
	if err != nil {
		return "code", err
	}
	return bin, nil
}

// resolveVSCodeCLI locates the VS Code CLI across macOS, Linux, Remote-WSL, and Remote-SSH terminals.
func resolveVSCodeCLI() (codeBin, ipcSock string, err error) {
	if os.Getenv("VSCODE_IPC_HOOK_CLI") != "" {
		if p := newestVSCodeRemoteCLI(); p != "" {
			return p, "", nil
		}
		if p, lerr := lookVendor("code"); lerr == nil {
			return p, "", nil
		}
	}
	if runtime.GOOS == "darwin" {
		for _, p := range macAppBinCandidates("Visual Studio Code.app", "Contents/Resources/app/bin/code") {
			if isExecutableFile(p) {
				return p, "", nil
			}
		}
		if p, lerr := lookVendor("code"); lerr == nil {
			return p, "", nil
		}
		return "", "", errors.New("VS Code CLI (code) not found")
	}
	return resolveLinuxVSCodeCLI()
}

func resolveLinuxVSCodeCLI() (codeBin, ipcSock string, err error) {
	if p, lerr := lookVendor("code"); lerr == nil {
		return p, "", nil
	}
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		if p := wslWindowsCodeCLI(); p != "" {
			return p, "", nil
		}
	}
	if p := newestVSCodeRemoteCLI(); p != "" {
		if sock := liveVSCodeIPCSocket(); sock != "" {
			return p, sock, nil
		}
	}
	if p := wslWindowsCodeCLI(); p != "" {
		return p, "", nil
	}
	return "", "", errors.New("VS Code CLI (code) not found")
}

func newestVSCodeRemoteCLI() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	patterns := []string{
		filepath.Join(home, ".vscode-server", "bin", "*", "bin", "remote-cli", "code"),
		filepath.Join(home, ".vscode-server", "cli", "servers", "*", "server", "bin", "remote-cli", "code"),
	}
	return newestMatchingFile(patterns, isExecutableFile)
}

func wslWindowsCodeCLI() string {
	patterns := []string{
		"/mnt/c/Users/*/AppData/Local/Programs/Microsoft VS Code/bin/code",
		"/mnt/c/Program Files/Microsoft VS Code/bin/code",
	}
	return newestMatchingFile(patterns, isExecutableFile)
}

func liveVSCodeIPCSocket() string {
	patterns := []string{"/run/user/*/vscode-ipc-*.sock", "/tmp/vscode-ipc-*.sock"}
	var paths []string
	for _, pat := range patterns {
		matches, _ := filepath.Glob(pat)
		paths = append(paths, matches...)
	}
	sortByMtimeDesc(paths)
	for _, sock := range paths {
		conn, err := net.DialTimeout("unix", sock, 150*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return sock
		}
	}
	return ""
}

func newestMatchingFile(patterns []string, ok func(string) bool) string {
	var paths []string
	for _, pat := range patterns {
		matches, _ := filepath.Glob(pat)
		for _, m := range matches {
			if ok(m) {
				paths = append(paths, m)
			}
		}
	}
	if len(paths) == 0 {
		return ""
	}
	sortByMtimeDesc(paths)
	return paths[0]
}

func sortByMtimeDesc(paths []string) {
	slices.SortFunc(paths, func(a, b string) int {
		fa, ea := os.Stat(a)
		fb, eb := os.Stat(b)
		if ea != nil || eb != nil {
			if ea == nil {
				return -1
			}
			if eb == nil {
				return 1
			}
			return 0
		}
		return fb.ModTime().Compare(fa.ModTime())
	})
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func agyHubBinPath() (string, error) {
	return lookVendor("agy")
}

// newAgyHubBridge forwards loopback/webview Connect-RPC calls to agy --hub, injecting hub's CSRF token.
func newAgyHubBridge(hubURL *url.URL, hubCSRF string, act *hubActivity) http.Handler {
	rp := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(hubURL)
			pr.Out.Header.Set("x-codeium-csrf-token", hubCSRF)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !httpx.IsLoopbackHost(r.Host) || !allowedHubOrigin(r.Header.Get("Origin")) {
			http.Error(w, "forbidden origin or host", http.StatusForbidden)
			return
		}
		act.seen.Store(true)
		act.lastNano.Store(time.Now().UnixNano())
		act.inflight.Add(1)
		defer func() {
			act.inflight.Add(-1)
			act.lastNano.Store(time.Now().UnixNano())
		}()
		rp.ServeHTTP(w, r)
	})
}

func allowedHubOrigin(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return true
	}
	low := strings.ToLower(origin)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return true // permits vscode-webview:// origins from VS Code's Antigravity panel
	}
	u, err := url.Parse(origin)
	return err == nil && httpx.IsLoopbackHost(u.Host)
}

func startAgyHubSession(
	ctx context.Context, agyBin string, folders, baseEnv []string,
) (bridgeURL string, act *hubActivity, stop func(), err error) {
	hubPort, err := allocLoopbackPort()
	if err != nil {
		return "", nil, nil, err
	}
	bridgeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, nil, err
	}
	hubCSRF, err := randomHexToken(16)
	if err != nil {
		_ = bridgeLn.Close()
		return "", nil, nil, err
	}
	hubCtx, cancelHub := context.WithCancel(ctx)
	hubArgs := []string{"--hub", fmt.Sprintf("--hub-port=%d", hubPort), "--app_data_dir=antigravity"}
	for _, dir := range folders {
		hubArgs = append(hubArgs, "--add-dir="+dir)
	}
	hubEnv := append(proc.ScrubEnv(baseEnv, proc.EnvRules{DropNames: []string{"AGY_ENABLE_HUB", "ANTIGRAVITY_SERVER_CSRF_TOKEN"}}),
		"AGY_ENABLE_HUB=1", "ANTIGRAVITY_SERVER_CSRF_TOKEN="+hubCSRF)
	hubDone := make(chan struct{})
	var hubErr atomic.Pointer[error]
	go func() {
		defer close(hubDone)
		if _, runErr := proc.Run(hubCtx, proc.Spec{Name: agyBin, Args: hubArgs, Env: hubEnv, Grace: 2 * time.Second}); runErr != nil {
			hubErr.Store(&runErr)
		}
	}()
	if err := waitAgyHubReady(ctx, hubPort, hubCSRF, hubDone, &hubErr); err != nil {
		cancelHub()
		_ = bridgeLn.Close()
		<-hubDone
		return "", nil, nil, err
	}
	hubURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", hubPort))
	act = &hubActivity{}
	srv := &http.Server{Handler: newAgyHubBridge(hubURL, hubCSRF, act), ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = srv.Serve(bridgeLn) }()
	stop = func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(shutCtx)
		cancel()
		cancelHub()
		<-hubDone
	}
	return "http://" + bridgeLn.Addr().String(), act, stop, nil
}

func waitAgyHubReady(
	ctx context.Context, port int, csrf string, hubDone <-chan struct{}, hubErr *atomic.Pointer[error],
) error {
	deadline := time.NewTimer(agyHubReadyTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(agyHubPollInterval)
	defer tick.Stop()
	client := &http.Client{Timeout: 500 * time.Millisecond}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/exa.language_server_pb.LanguageServerService/GetAuthStatus", port)
	for {
		if probeAgyHub(ctx, client, endpoint, csrf) {
			return nil
		}
		select {
		case <-hubDone:
			if p := hubErr.Load(); p != nil {
				return fmt.Errorf("agy --hub exited before ready: %w", *p)
			}
			return errors.New("agy --hub exited before ready")
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("agy --hub did not answer on 127.0.0.1:%d within %s", port, agyHubReadyTimeout)
		case <-tick.C:
		}
	}
}

func probeAgyHub(ctx context.Context, client *http.Client, endpoint, csrf string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader("{}"))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-codeium-csrf-token", csrf)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func allocLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func randomHexToken(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func splitVSCodeArgs(args []string) (flags, folders []string, err error) {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			continue
		}
		abs, aerr := filepath.Abs(a)
		if aerr != nil {
			return nil, nil, aerr
		}
		folders = append(folders, abs)
	}
	if len(folders) == 0 {
		cwd, cerr := os.Getwd()
		if cerr != nil {
			return nil, nil, cerr
		}
		folders = []string{cwd}
	}
	return flags, folders, nil
}

func agyVSCodeBashPath(goos string) string {
	if goos == runtime.GOOS {
		if p := resolveAgyBash(); p != "" {
			return p
		}
	}
	if goos == "darwin" {
		return "/opt/homebrew/bin/bash"
	}
	return "/bin/bash"
}

func agyTerminalColorCustomizations() map[string]string {
	return map[string]string{
		"terminal.ansiBlack":           "#2e3436",
		"terminal.ansiBlue":            "#0b61e2",
		"terminal.ansiBrightBlack":     "#808080",
		"terminal.ansiBrightBlue":      "#0b61e2",
		"terminal.ansiBrightCyan":      "#72e1fa",
		"terminal.ansiBrightGreen":     "#15f306",
		"terminal.ansiBrightMagenta":   "#72e1fa",
		"terminal.ansiBrightRed":       "#ef2929",
		"terminal.ansiBrightWhite":     "#FFFFFF",
		"terminal.ansiBrightYellow":    "#FBF305",
		"terminal.ansiCyan":            "#02ABEA",
		"terminal.ansiGreen":           "#15f306",
		"terminal.ansiMagenta":         "#00d0ff",
		"terminal.ansiRed":             "#15f306",
		"terminal.ansiWhite":           "#C0C0C0",
		"terminal.ansiYellow":          "#FBF305",
		"terminal.background":          "#300a24",
		"terminal.foreground":          "#C0C0C0",
		"terminal.selectionBackground": "#5f5961",
		"terminal.selectionForeground": "#FFFFFF",
		"terminalCursor.background":    "#C0C0C0",
		"terminalCursor.foreground":    "#C0C0C0",
	}
}

func editorBashProfileOverrides() map[string]any {
	osxBash, linuxBash := agyVSCodeBashPath("darwin"), agyVSCodeBashPath("linux")
	return map[string]any{
		"terminal.integrated.automationProfile.linux": map[string]any{"path": linuxBash, "icon": "terminal-bash"},
		"terminal.integrated.automationProfile.osx":   map[string]any{"path": osxBash, "icon": "terminal-bash"},
		"terminal.integrated.defaultProfile.linux":    "bash",
		"terminal.integrated.defaultProfile.osx":      "bash",
		"terminal.integrated.profiles.linux":          map[string]any{"bash": map[string]any{"path": linuxBash, "args": []string{"-l"}, "icon": "terminal-bash"}},
		"terminal.integrated.profiles.osx":            map[string]any{"bash": map[string]any{"path": osxBash, "args": []string{"-l"}, "icon": "terminal-bash"}},
	}
}

func agyVSCodeWorkspaceSettings(bridgeURL string) map[string]any {
	out := map[string]any{
		"antigravity.serverUrl":                        bridgeURL,
		"terminal.explorerKind":                        "external",
		"terminal.external.linuxExec":                  "ghostty",
		"terminal.external.osxExec":                    "Ghostty.app",
		"terminal.integrated.copyOnSelection":          true,
		"terminal.integrated.cursorBlinking":           true,
		"terminal.integrated.cursorStyle":              "block",
		"terminal.integrated.fontFamily":               "Menlo",
		"terminal.integrated.fontSize":                 12.5,
		"terminal.integrated.macOptionIsMeta":          true,
		"terminal.integrated.rightClickBehavior":       "copyPaste",
		"terminal.integrated.scrollback":               2000,
		"terminal.integrated.sendKeybindingsToShell":   false,
		"terminal.integrated.shellIntegration.enabled": false,
		"terminal.integrated.showLinkHover":            false,
		"terminal.integrated.stickyScroll.enabled":     false,
		"terminal.integrated.tabs.description":         "${cwdFolder}",
		"terminal.integrated.tabs.title":               "${shellType}",
		"workbench.colorCustomizations":                agyTerminalColorCustomizations(),
	}
	for k, v := range editorBashProfileOverrides() {
		out[k] = v
	}
	return out
}

func writeTempVSCodeWorkspace(folders []string, bridgeURL string) (tmpDir, wsPath string, err error) {
	tmpDir, err = os.MkdirTemp("", "claude-code-agy-vscode-*")
	if err != nil {
		return "", "", err
	}
	type wsFolder struct {
		Path string `json:"path"`
	}
	doc := struct {
		Folders  []wsFolder     `json:"folders"`
		Settings map[string]any `json:"settings"`
	}{
		Folders:  make([]wsFolder, 0, len(folders)),
		Settings: agyVSCodeWorkspaceSettings(bridgeURL),
	}
	for _, f := range folders {
		doc.Folders = append(doc.Folders, wsFolder{Path: f})
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", "", err
	}
	name := filepath.Base(folders[0])
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = "workspace"
	}
	wsPath = filepath.Join(tmpDir, name+"-gateway.code-workspace")
	if err := os.WriteFile(wsPath, append(raw, '\n'), 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", "", err
	}
	return tmpDir, wsPath, nil
}

func cleanVSCodeCLIEnv(ipcSock string) []string {
	drop := []string{
		"AGY_LLM_GATEWAY_URL", "AGY_LLM_GATEWAY_WIRE_PROTOCOL", "AGY_LLM_GATEWAY_MODELS",
		"AGY_LLM_GATEWAY_API_KEY", "AGY_LLM_GATEWAY_CA_CERT", "AGY_LLM_GATEWAY_HEADERS",
	}
	env := proc.ScrubEnv(os.Environ(), proc.EnvRules{DropNames: drop})
	if ipcSock != "" && os.Getenv("VSCODE_IPC_HOOK_CLI") == "" {
		env = append(env, "VSCODE_IPC_HOOK_CLI="+ipcSock)
	}
	return env
}

// runGeminiVSCodeSession opens a one-time VS Code window wired to an isolated agy --hub via a temp workspace file.
func runGeminiVSCodeSession(ctx context.Context, verbName string, routed bool, plan launch.Plan, streams verb.IO) int {
	codeBin, ipcSock, err := resolveVSCodeCLI()
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	flags, folders, err := splitVSCodeArgs(plan.Argv[1:])
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	codeEnv := cleanVSCodeCLIEnv(ipcSock)
	if !routed {
		return runVSCodeOpen(sigCtx, verbName, codeBin, flags, folders, codeEnv, nil, plan.Label, streams)
	}
	agyBin, err := agyHubBinPath()
	if err != nil {
		return verb.FailRuntime(streams, verbName, fmt.Errorf("agy binary not found for VS Code hub: %w", err))
	}
	bridgeURL, act, stopHub, err := startAgyHubSession(sigCtx, agyBin, folders, plan.Env)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	defer stopHub()
	tmpDir, wsPath, err := writeTempVSCodeWorkspace(folders, bridgeURL)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	return runVSCodeOpen(sigCtx, verbName, codeBin, flags, []string{wsPath}, codeEnv, act, plan.Label, streams)
}

func runVSCodeOpen(
	ctx context.Context, verbName, codeBin string, flags, targets, env []string, act *hubActivity, label string, streams verb.IO,
) int {
	args := make([]string, 0, len(flags)+len(targets)+2)
	if !hasArgPrefix(flags, "--new-window") && !hasArgPrefix(flags, "-n") {
		args = append(args, "--new-window")
	}
	if !hasArgPrefix(flags, "--wait") && !hasArgPrefix(flags, "-w") {
		args = append(args, "--wait")
	}
	args = append(args, flags...)
	args = append(args, targets...)
	fmt.Fprintf(streams.Out, "%s — one-time VS Code window; close window (or Ctrl-C) to return to default sign-in\n", label)
	start := time.Now()
	cmd := exec.CommandContext(ctx, codeBin, args...)
	cmd.Env, cmd.Stderr = env, streams.Err
	err := cmd.Run()
	if err == nil && act != nil && time.Since(start) < vscodeDetachThresh && ctx.Err() == nil {
		waitHubDisconnect(ctx, act, streams.Err)
	}
	fmt.Fprintln(streams.Out, "Session closed; default sign-in restored.")
	if err != nil && ctx.Err() == nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	return verb.ExitOK
}

// waitHubDisconnect keeps the bridge alive if `code --wait` returns early, exiting on idle or Ctrl-C.
func waitHubDisconnect(ctx context.Context, act *hubActivity, errOut io.Writer) {
	fmt.Fprintln(errOut, "note: VS Code window opened in background; press Ctrl-C to end session (or close window to auto-end)")
	started := time.Now()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if !act.seen.Load() {
				if time.Since(started) > vscodeConnectGrace {
					return
				}
				continue
			}
			last := time.Unix(0, act.lastNano.Load())
			if act.inflight.Load() <= 0 && time.Since(last) > vscodeIdleDisconnect {
				return
			}
		}
	}
}
