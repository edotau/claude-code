package vscode

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// The WSL extension sources server-env-setup in the shell that waits on the VS Code server; nothing secret is written.
const (
	serverEnvBegin = "# >>> claude-code gemini vscode >>>"
	serverEnvEnd   = "# <<< claude-code gemini vscode <<<"
	serverEnvFlag  = "--server-env" // hidden: `--server-env <pid> [launch flags]` prints the exports bound to pid
)

// serverEnvFile is the WSL extension's per-server setup script; a var so tests point it at a temp dir.
var serverEnvFile = func() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".vscode-server", "server-env-setup")
}

// onWSL gates the server-env path; a var so tests run it off WSL.
var onWSL = proc.OnWSL

// vsCodeServer is `<agent> vscode` off macOS: route the WSL VS Code server through its startup script.
func vsCodeServer(name, wire string, args []string, opts agent.LaunchOptions) int {
	if !onWSL() { // a Remote-SSH host has ~/.vscode-server too, but its server never reads server-env-setup
		return helptext.Fail("%s vscode: macOS, or WSL with VS Code's WSL extension", name)
	}
	file := serverEnvFile()
	if _, err := os.Stat(filepath.Dir(file)); err != nil {
		return helptext.Fail("%s vscode: no VS Code server at %s; open a WSL window from VS Code once, then "+
			"rerun", name, filepath.Dir(file))
	}
	block := ""
	if typedRoute(opts) { // the macOS rule: no typed route means the vendor login
		var err error
		if block, err = routedServerEnv(name, wire, args, opts); err != nil {
			return helptext.Fail("%s vscode: %v", name, err)
		}
	}
	if opts.PrintEnv {
		fmt.Printf("file     %s\n%s", file, block)
		return 0
	}
	changed, err := writeServerEnv(file, block)
	if err != nil {
		return helptext.Fail("%s vscode: %v", name, err)
	}
	if !changed {
		state := "already holds this route"
		if block == "" {
			state = "has no gateway route"
		}
		fmt.Printf("%s vscode: %s %s; nothing changed\n", name, file, state)
		return 0
	}
	vsCodeServerNote(name, file, block != "")
	return 0
}

// routedServerEnv checks the route resolves now, then is the block that re-resolves it at each server start.
func routedServerEnv(name, wire string, args []string, opts agent.LaunchOptions) (string, error) {
	if _, err := agent.LaunchPlan(routedIDECtx(wire, name, opts), name, opts, nil); err != nil {
		return "", err
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(paths.StateDir(), 0o700); err != nil { // the block's 2>> fails without its directory
		return "", err
	}
	return serverEnvBlock(self, name, launchFlagArgs(args), filepath.Join(paths.StateDir(), name+"-vscode.log")), nil
}

// launchFlagArgs keeps the route flags (profile, overlay, model and values) before any `--` for the startup line.
func launchFlagArgs(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		key, _, inline := strings.Cut(a, "=")
		switch key {
		case "--profile", "--overlay", "--model", "--provider", "--wire": // --provider replays only beside a typed route
			out = append(out, a)
			if !inline && i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
		case "--direct", "--keep-env":
			out = append(out, a)
		}
	}
	return out
}

// serverEnvBlock is the managed lines: eval `<self> <agent> vscode --server-env $$ <flags>` only when it exits 0.
func serverEnvBlock(self, name string, flags []string, log string) string {
	words := append([]string{self, name, "vscode", serverEnvFlag}, flags...)
	cmd := textutil.ShellJoin(words[:4]) + ` "$$"`
	if len(flags) > 0 {
		cmd += " " + textutil.ShellJoin(flags)
	}
	qlog := textutil.ShellQuote(log)
	fail := "echo " + textutil.ShellQuote(name+" vscode: gateway route failed; see "+log) + " >&2"
	return serverEnvBegin + "\n" +
		"# `" + name + " vscode --profile …` wrote this; `" + name + " vscode` with no route removes it.\n" +
		`if _cc_env="$(` + cmd + " 2>>" + qlog + `)"; then eval "$_cc_env"; unset _cc_env; else unset _cc_env; ` +
		fail + "; fi\n" + serverEnvEnd + "\n" // no `return`: lines the user adds after the block must still run
}

// writeServerEnv replaces (or with block "" removes) the managed block, keeping the user's lines and the mode.
func writeServerEnv(file, block string) (changed bool, err error) {
	mode := os.FileMode(0o644)
	data, err := os.ReadFile(file)
	switch {
	case err == nil:
		if st, serr := os.Stat(file); serr == nil {
			mode = st.Mode().Perm()
		}
	case !os.IsNotExist(err):
		return false, err
	}
	next, err := textutil.ReplaceBlock(string(data), serverEnvBegin, serverEnvEnd, block)
	if err != nil {
		return false, fmt.Errorf("%s: %w", file, err)
	}
	if next == string(data) {
		return false, nil
	}
	return true, paths.AtomicWrite(file, []byte(next), mode)
}

// vsCodeServerNote says the route lands when the WSL server next starts; Remote-SSH servers do not read the file.
func vsCodeServerNote(name, file string, routed bool) {
	what := "removed the gateway route (Antigravity uses its Google login)"
	if routed {
		what = "set the gateway route for Antigravity"
	}
	fmt.Printf("%s vscode: %s in %s\n", name, what, file)
	fmt.Println("  takes effect when the WSL VS Code server restarts: close every WSL window, then in Windows run " +
		"`wsl --shutdown` (or kill ~/.vscode-server/bin/*/node) and reopen")
	fmt.Println("  VS Code over Remote-SSH does not read this file")
}

// vsCodeServerEnv prints `export AGY_…` lines for the route in args, the token bound to the server shell pid.
func vsCodeServerEnv(name, pidArg string, args []string) int {
	pid, err := strconv.Atoi(pidArg)
	if err != nil || pid <= 0 {
		return helptext.FailUsage("%s vscode %s: want a pid, got %q", name, serverEnvFlag, pidArg)
	}
	flags, restArgs, err := takeIDEFlags(args)
	if err != nil {
		return helptext.FailUsage("%s vscode: %v", name, err)
	}
	opts, _, err := agent.ParseLaunchArgs(restArgs, false)
	if err != nil {
		return helptext.FailUsage("%v", err)
	}
	plan, err := agent.LaunchPlan(routedIDECtx(flags.wire, name, opts), name, opts, nil)
	if err != nil {
		return helptext.Fail("%s vscode: %v", name, err)
	}
	if plan.Set["AGY_LLM_GATEWAY_API_KEY"] != "" {
		if err := gemini.RebindGatewayToken(plan.Set, pid); err != nil {
			return helptext.Fail("%s vscode: %v", name, err)
		}
	}
	fmt.Print(gatewayExports(plan.Set))
	return 0
}

// gatewayExports is one sorted `export K='v'` line per AGY_LLM_GATEWAY_ key of set.
func gatewayExports(set map[string]string) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(set)) {
		if strings.HasPrefix(k, "AGY_LLM_GATEWAY_") {
			fmt.Fprintf(&b, "export %s=%s\n", k, textutil.ShellQuote(set[k]))
		}
	}
	return b.String()
}
