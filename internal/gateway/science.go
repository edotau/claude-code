package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

// sciencePort is the default app port; 8000 belongs to local Django, and the sandbox preview takes port+1.
const sciencePort = 3000

// scienceWipePrefixes keep the app on its own OAuth: no route, proxy token or harness state reaches it.
var scienceWipePrefixes = []string{"ANTHROPIC_", "CLAUDE_", "CLAUDECODE", "HARNESS_", "GEMINI_"}

// scienceGlobalValueFlags are claude-science's global flags that take a separate value, skipped to find the verb.
var scienceGlobalValueFlags = []string{"--config", "--data-dir", "--assets-root"}

// sciencePlan is one claude-science exec: binary, argv after it, env names dropped, and the config to write first.
type sciencePlan struct {
	bin    string
	argv   []string
	unset  []string
	config string
}

// runScience is `anthropic science [--port N] [--dry-run] [claude-science args...]`.
func runScience(_ context.Context, args []string, streams verb.IO) int {
	port, dryRun, rest, help, err := scienceFlags(args)
	if help {
		printScienceUsage(streams.Out)
		return verb.ExitOK
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code anthropic science: %v\n", err)
		printScienceUsage(streams.Err)
		return verb.ExitUsage
	}
	plan, err := buildSciencePlan(rest, port, os.Environ(), portBusy)
	if err != nil {
		return verb.FailRuntime(streams, "anthropic science", err)
	}
	if dryRun {
		fmt.Fprintf(streams.Out, "bin: %s\nargv: %s\nconfig: %s\nenv unset: %s\n",
			plan.bin, strings.Join(plan.argv, " "), cmpDash(plan.config), namesOrDash(plan.unset))
		return verb.ExitOK
	}
	if plan.config != "" {
		if err := writeIfChanged(plan.config, assets.ScienceConfig()); err != nil {
			return verb.FailRuntime(streams, "anthropic science", err)
		}
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { k, _, _ := strings.Cut(kv, "="); return scienceWiped(k) })
	argv := append([]string{plan.bin}, plan.argv...)
	return verb.FailRuntime(streams, "anthropic science", syscall.Exec(plan.bin, argv, env))
}

// scienceFlags takes the launcher's leading --port and --dry-run; everything from the first other argument passes on.
func scienceFlags(args []string) (port int, dryRun bool, rest []string, help bool, err error) {
	port = sciencePort
	for i := 0; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		switch name {
		case "-h", "--help":
			return port, dryRun, nil, true, nil
		case "--dry-run":
			dryRun = true
		case "--port":
			if !inline {
				if i+1 >= len(args) {
					return 0, false, nil, false, errors.New("--port needs a value")
				}
				i++
				value = args[i]
			}
			if port, err = strconv.Atoi(value); err != nil || port <= 0 || port >= 65535 {
				return 0, false, nil, false, fmt.Errorf("--port %q: want a port number below 65535", value)
			}
		case "--":
			return port, dryRun, args[i+1:], false, nil
		default:
			return port, dryRun, args[i:], false, nil
		}
	}
	return port, dryRun, nil, false, nil
}

// buildSciencePlan adds --config when the user has no config.toml and pins serve's ports; a busy pin is an error.
func buildSciencePlan(args []string, port int, environ []string, busy func(int) bool) (sciencePlan, error) {
	bin, err := lookVendor("claude-science")
	if err != nil {
		return sciencePlan{}, errors.New("claude-science not found on PATH; install the Claude Science app")
	}
	plan := sciencePlan{bin: bin, argv: slices.Clone(args)}
	home, err := os.UserHomeDir()
	if err != nil {
		return sciencePlan{}, err
	}
	if _, err := os.Stat(filepath.Join(home, ".claude-science", "config.toml")); errors.Is(err, os.ErrNotExist) &&
		!hasArg(args, "--config") {
		plan.config = filepath.Join(paths.StateDir(), "harness", "science", "science.toml")
		plan.argv = append(plan.argv, "--config", plan.config)
	}
	if isScienceServe(args) && !hasArg(args, "--port") && !hasArg(args, "--sandbox-port") {
		for _, p := range []int{port, port + 1} {
			if busy(p) {
				return sciencePlan{}, fmt.Errorf("port %d is in use: `claude-science stop` the running daemon, "+
					"or pick another with `claude-code anthropic science --port N serve`", p)
			}
		}
		plan.argv = append(plan.argv, "--port", strconv.Itoa(port), "--sandbox-port", strconv.Itoa(port+1))
	}
	for _, kv := range environ {
		if k, _, _ := strings.Cut(kv, "="); scienceWiped(k) {
			plan.unset = append(plan.unset, k)
		}
	}
	slices.Sort(plan.unset)
	return plan, nil
}

// scienceWiped reports whether key must not reach claude-science; its own CLAUDE_SCIENCE_* settings pass.
func scienceWiped(key string) bool {
	if strings.HasPrefix(key, "CLAUDE_SCIENCE_") {
		return false
	}
	return slices.ContainsFunc(scienceWipePrefixes, func(p string) bool { return strings.HasPrefix(key, p) })
}

// isScienceServe reports whether the claude-science verb is serve, skipping global flags and their values.
func isScienceServe(args []string) bool {
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") {
			return args[i] == "serve"
		}
		if slices.Contains(scienceGlobalValueFlags, args[i]) {
			i++
		}
	}
	return false
}

func hasArg(args []string, flag string) bool {
	return slices.ContainsFunc(args, func(a string) bool { return a == flag || strings.HasPrefix(a, flag+"=") })
}

// portBusy reports whether a loopback TCP port is taken; a failed bind is the only reliable probe.
func portBusy(port int) bool {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return true
	}
	_ = ln.Close()
	return false
}

// writeIfChanged writes data to path only when it differs, so an unchanged config keeps its mtime.
func writeIfChanged(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func cmpDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func printScienceUsage(w io.Writer) {
	verb.WriteHelpPage(w, "anthropic science", []string{"[--port N] [--dry-run] [--] [claude-science args...]"},
		verb.FlagItems([]verb.HelpRow{
			{Name: "--dry-run", Summary: "print the binary, argv, config path and env names it drops; start nothing"},
			{Name: "--port", Summary: "app port for serve (default 3000); the sandbox preview gets port+1"},
		}), []string{
			"Runs claude-science on its own login: ANTHROPIC_*, CLAUDE_*, HARNESS_* and GEMINI_* are dropped,",
			"CLAUDE_SCIENCE_* is kept. Without ~/.claude-science/config.toml the embedded settings are passed",
			"as --config. serve gets --port N --sandbox-port N+1 unless you pass either; a busy port is an error.",
		})
}
