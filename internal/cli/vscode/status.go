package vscode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
)

type ideFlags struct {
	app    ideApp
	wire   string
	status bool
	format string
}

// takeIDEFlags parses --app, --wire, --status, and --format before "--", returning remaining args.
func takeIDEFlags(args []string) (ideFlags, []string, error) {
	vals := map[string]string{"--app": "vscode", "--wire": "", "--format": ""}
	status := false
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		if a == "--status" {
			status = true
			continue
		}
		next, matched, err := takeNamedFlag(args, i, vals)
		if err != nil {
			return ideFlags{}, nil, err
		}
		if matched {
			i = next
			continue
		}
		out = append(out, a)
	}
	return buildIDEFlags(vals["--app"], vals["--wire"], vals["--format"], status, out)
}

func takeNamedFlag(args []string, i int, vals map[string]string) (int, bool, error) {
	key, v, inline := strings.Cut(args[i], "=")
	if _, ok := vals[key]; !ok {
		return i, false, nil
	}
	if inline {
		vals[key] = v
		return i, true, nil
	}
	if i+1 >= len(args) {
		return i, false, fmt.Errorf("%s requires a value", key)
	}
	vals[key] = args[i+1]
	return i + 1, true, nil
}

func buildIDEFlags(appName, wireName, format string, status bool, out []string) (ideFlags, []string, error) {
	app, ok := ideApps[strings.ToLower(strings.TrimSpace(appName))]
	if !ok {
		return ideFlags{}, nil, fmt.Errorf("unknown --app %q (want vscode|antigravity)", appName)
	}
	wire, err := parseIDEWire(wireName)
	if err != nil {
		return ideFlags{}, nil, err
	}
	if format != "" && format != helptext.JSON && format != "table" {
		return ideFlags{}, nil, fmt.Errorf("unknown --format %q (want table|json)", format)
	}
	return ideFlags{app: app, wire: wire, status: status, format: format}, out, nil
}

func parseIDEWire(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case "openai":
		return providers.ProtocolOpenAI, nil
	case "gemini", "genai":
		return providers.ProtocolGemini, nil
	default:
		return "", fmt.Errorf("unknown --wire %q (want openai|gemini)", raw)
	}
}

// warmRoutedProfile warms a cold Databricks listing before LaunchPlan; errors are notes, never refusals (R40).
func warmRoutedProfile(ctx context.Context, name string, opts agent.LaunchOptions) {
	reg, err := providers.Load()
	if err != nil {
		return
	}
	p := reg.Row(routedProfileName(opts))
	if p == nil || p.Preset != providers.PresetDatabricks {
		return
	}
	if list, _ := gemini.AgyModels(ctx, p, false); len(list) > 0 {
		return
	}
	if err := catalog.Warm(ctx, p); err != nil {
		fmt.Fprintf(os.Stderr, "%s vscode: cold listing for %s not warmed (%v); continuing with base model\n", name, p.Name, err)
	}
}

func routedProfileName(opts agent.LaunchOptions) string {
	if opts.Route.Profile != "" {
		return opts.Route.Profile
	}
	if opts.Provider != "" {
		return opts.Provider
	}
	raw := strings.TrimSpace(opts.Overlay)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "{") {
		var ov struct {
			Profile string `json:"profile"`
		}
		if json.Unmarshal([]byte(raw), &ov) == nil && ov.Profile != "" {
			return ov.Profile
		}
	}
	return route.ParseLegacy(raw).Profile
}

type ideAppStatus struct {
	App       string `json:"app"`
	Label     string `json:"label"`
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
	MainPID   int    `json:"main_pid,omitempty"`
}

type proxyStatusInfo struct {
	Running  bool  `json:"running"`
	Port     int   `json:"port,omitempty"`
	PID      int   `json:"pid,omitempty"`
	Sessions int   `json:"sessions,omitempty"`
	Inflight int64 `json:"inflight,omitempty"`
}

type profileStatusInfo struct {
	Provider    string `json:"provider"`
	Profile     string `json:"profile"`
	Host        string `json:"host"`
	ReadyModels int    `json:"ready_models"`
	Fresh       bool   `json:"fresh"`
}

type wslStatusInfo struct {
	File   string `json:"file"`
	Active bool   `json:"active"`
}

type ideStatusReport struct {
	Apps        []ideAppStatus      `json:"apps"`
	Proxy       proxyStatusInfo     `json:"proxy"`
	GoogleLogin bool                `json:"google_login"`
	Profiles    []profileStatusInfo `json:"profiles"`
	WSL         *wslStatusInfo      `json:"wsl,omitempty"`
}

// vsCodeStatus prints live IDE, proxy, Google login, and Databricks profile state without reading stale state files.
func vsCodeStatus(name, format string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rep := collectIDEStatus(ctx)
	if format == helptext.JSON {
		if err := helptext.WriteJSON(os.Stdout, rep); err != nil {
			return helptext.Fail("%s vscode --status: %v", name, err)
		}
		return 0
	}
	if err := writeIDEStatusTable(rep); err != nil {
		return helptext.Fail("%s vscode --status: %v", name, err)
	}
	return 0
}

func collectIDEStatus(ctx context.Context) ideStatusReport {
	rep := ideStatusReport{
		Apps:        collectIDEApps(),
		Proxy:       collectProxyStatus(ctx),
		GoogleLogin: googleLoginPresent(),
		Profiles:    collectProfileStatus(ctx),
	}
	if wsl := collectWSLStatus(); wsl != nil {
		rep.WSL = wsl
	}
	return rep
}

func collectIDEApps() []ideAppStatus {
	order := []string{"vscode", "antigravity"}
	out := make([]ideAppStatus, 0, len(order))
	for _, key := range order {
		app := ideApps[key]
		_, err := os.Stat(app.bundle)
		st := ideAppStatus{App: app.name, Label: app.label, Installed: err == nil}
		if runtime.GOOS == "darwin" && st.Installed {
			if pid := ideMain(app, ""); pid > 0 {
				st.Running, st.MainPID = true, pid
			}
		}
		out = append(out, st)
	}
	return out
}

func collectProxyStatus(ctx context.Context) proxyStatusInfo {
	st, ok := proxy.Running(ctx)
	if !ok {
		return proxyStatusInfo{}
	}
	info := proxyStatusInfo{Running: true, Port: st.Port, PID: st.PID}
	if h, ok := proxy.Holder(ctx, st.Port); ok {
		info.Sessions, info.Inflight = h.Sessions, h.Inflight
	}
	return info
}

func googleLoginPresent() bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	for _, p := range gemini.AgyLoginMarkers(home) {
		if st, err := os.Stat(p); err == nil && st.Size() > 0 {
			return true
		}
	}
	return false
}

func collectProfileStatus(ctx context.Context) []profileStatusInfo {
	reg, err := providers.Load()
	if err != nil {
		return []profileStatusInfo{}
	}
	names := reg.ProfilesOf(providers.GroupDatabricks)
	entries, _ := catalog.Inventory(ctx, reg, catalog.Query{Profiles: names, Source: catalog.SourceServedCache})
	ready := map[string]int{}
	fresh := map[string]bool{}
	for _, e := range entries {
		if e.State == catalog.StateReady && e.PickerOK() {
			ready[e.Profile]++
		}
		if e.Fresh {
			fresh[e.Profile] = true
		}
	}
	out := make([]profileStatusInfo, 0, len(names))
	for _, n := range names {
		p := reg.Row(n)
		if p == nil {
			continue
		}
		out = append(out, profileStatusInfo{
			Provider: p.Provider, Profile: p.Name, Host: p.EndpointHost(),
			ReadyModels: ready[p.Name], Fresh: fresh[p.Name],
		})
	}
	return out
}

func collectWSLStatus() *wslStatusInfo {
	file := serverEnvFile()
	data, err := os.ReadFile(file)
	if err != nil {
		if onWSL() {
			return &wslStatusInfo{File: file}
		}
		return nil
	}
	active := strings.Contains(string(data), serverEnvBegin)
	if !active && !onWSL() {
		return nil
	}
	return &wslStatusInfo{File: file, Active: active}
}

func writeIDEStatusTable(rep ideStatusReport) error {
	var b strings.Builder
	for _, a := range rep.Apps {
		fmt.Fprintf(&b, "ide          %-15s %s\n", a.Label, formatAppState(a))
	}
	fmt.Fprintf(&b, "proxy        %s\n", formatProxyState(rep.Proxy))
	fmt.Fprintf(&b, "google login %s\n", boolText(rep.GoogleLogin, "signed in", "not signed in"))
	for _, p := range rep.Profiles {
		fmt.Fprintf(&b, "profile      %-15s %s (%d ready chat models, %s)\n",
			p.Profile, p.Host, p.ReadyModels, boolText(p.Fresh, "fresh", "cold"))
	}
	if rep.WSL != nil {
		fmt.Fprintf(&b, "wsl          %s: %s\n",
			rep.WSL.File, boolText(rep.WSL.Active, "databricks gateway block active", "google login (no managed block)"))
	}
	_, err := os.Stdout.WriteString(b.String())
	if errors.Is(err, os.ErrClosed) {
		return err
	}
	return err
}

func formatAppState(a ideAppStatus) string {
	switch {
	case a.Running:
		return fmt.Sprintf("running (pid %d)", a.MainPID)
	case a.Installed:
		return "installed (not running)"
	default:
		return "not installed"
	}
}

func formatProxyState(p proxyStatusInfo) string {
	if !p.Running {
		return "stopped"
	}
	return fmt.Sprintf("running on :%d (pid %d, %d session(s), %d in-flight)", p.Port, p.PID, p.Sessions, p.Inflight)
}

func boolText(v bool, yes, no string) string {
	if v {
		return yes
	}
	return no
}
