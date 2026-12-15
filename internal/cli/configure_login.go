package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/ops/configure"
	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/verb"
)

const configureLoginUsage = "claude-code configure login [<agent>] [--check] [--format text|json]\n" +
	"       claude-code configure login --provider P [--profile ID] [--remote HOST] [--peers H1,H2] [--no-browser] [--paste] [--port N] [--vault V]"

// ownLoginProvider is the provider whose login each agent's own CLI holds; opencode keeps several, so it has none.
var ownLoginProvider = map[route.AgentID]route.ProviderID{
	route.AgentClaude: route.ProviderAnthropic, route.AgentCodex: route.ProviderOpenAI,
	route.AgentCopilot: route.ProviderGitHub, route.AgentGemini: route.ProviderGoogle,
}

// loginCheck is one agent's --check outcome.
type loginCheck struct {
	Agent  route.AgentID `json:"agent"`
	Status string        `json:"status"`
	Detail string        `json:"detail"`
}

// loginReport is the JSON shape of the bare page and of --check.
type loginReport struct {
	Agents []subagents.SignIn `json:"agents"`
	Checks []loginCheck       `json:"checks,omitempty"`
}

type loginFlags struct {
	format    string
	check     bool
	provider  string
	profile   string
	remote    string
	peers     string
	vaultPath string
	noBrowser bool
	paste     bool
	port      int
}

func parseConfigureLogin(args []string, streams verb.IO) (loginFlags, []string, int) {
	fs := flag.NewFlagSet("configure login", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var f loginFlags
	fs.StringVar(&f.format, "format", "text", "output format (text|json)")
	fs.BoolVar(&f.check, "check", false, "verify each signed-in agent with one prompt")
	fs.StringVar(&f.provider, "provider", "", "provider id for direct-to-vault or Tailscale login")
	fs.StringVar(&f.profile, "profile", "", "profile id under --provider")
	fs.StringVar(&f.profile, "p", "", "shorthand for --profile")
	fs.StringVar(&f.remote, "remote", "", "tailnet ssh host whose browser opens the sign-in URL")
	fs.StringVar(&f.peers, "peers", "", "comma-separated tailnet peers to receive the sealed secret via stdin")
	fs.BoolVar(&f.noBrowser, "no-browser", false, "print the sign-in URL instead of opening a browser")
	fs.BoolVar(&f.paste, "paste", false, "accept the redirected URL or code pasted on stdin")
	fs.IntVar(&f.port, "port", 0, "local OAuth redirect port")
	fs.StringVar(&f.vaultPath, "vault", "", "vault database path")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(configureLoginUsage))
	if code != -1 {
		return f, nil, code
	}
	if f.format != "text" && f.format != "json" {
		fmt.Fprintf(streams.Err, "claude-code configure login: invalid --format %q (want text|json)\n", f.format)
		return f, nil, verb.ExitUsage
	}
	return f, pos, -1
}

func runConfigureLogin(ctx context.Context, args []string, streams verb.IO) int {
	f, pos, code := parseConfigureLogin(args, streams)
	if code != -1 {
		return code
	}
	if strings.TrimSpace(f.provider) != "" {
		if len(pos) > 0 {
			verb.PaintUsage(streams.Err, verb.UsageLine(configureLoginUsage))
			return verb.ExitUsage
		}
		return runVaultProviderLogin(ctx, f, streams)
	}
	if len(pos) > 1 {
		verb.PaintUsage(streams.Err, verb.UsageLine(configureLoginUsage))
		return verb.ExitUsage
	}
	reg, closeReg, err := agents.NewDriverRegistry()
	if err != nil {
		return verb.FailRuntime(streams, "configure login", err)
	}
	defer closeReg()
	if len(pos) == 1 && !f.check {
		return execLogin(reg, route.AgentID(pos[0]), streams)
	}
	return reportAgentLogins(ctx, reg, f, pos, streams)
}

func runVaultProviderLogin(ctx context.Context, f loginFlags, streams verb.IO) int {
	rep, err := configure.RunVaultLogin(ctx, configure.VaultLoginRequest{
		Provider: f.provider, Profile: f.profile, Remote: f.remote,
		Peers: splitCommaHosts([]string{f.peers}), NoBrowser: f.noBrowser,
		Paste: f.paste, Port: f.port, VaultPath: f.vaultPath,
	}, streams.In, streams.Err)
	if err != nil {
		return verb.FailRuntime(streams, "configure login", err)
	}
	if f.format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "sealed %s (%s·%s) via %s\n", rep.SecretName, rep.Provider, rep.Profile, rep.Mode)
	if rep.Peers != nil {
		fmt.Fprintf(streams.Out, "peers: %d hosts (%d failed)\n", len(rep.Peers.Hosts), rep.Peers.Failed())
	}
	return verb.ExitOK
}

func reportAgentLogins(ctx context.Context, reg *registry.Registry, f loginFlags, only []string, streams verb.IO) int {
	var err error
	rep := loginReport{Agents: reg.SignIns(ctx)}
	if len(only) == 1 {
		rep.Agents = slices.DeleteFunc(rep.Agents, func(s subagents.SignIn) bool { return string(s.Agent) != only[0] })
		if len(rep.Agents) == 0 {
			fmt.Fprintf(streams.Err, "claude-code configure login: no sign-in for agent %q\n", only[0])
			return verb.ExitUsage
		}
	}
	if f.check {
		if rep.Checks, err = checkLogins(ctx, rep.Agents); err != nil {
			return verb.FailRuntime(streams, "configure login", err)
		}
	}
	exit := verb.ExitOK
	for _, c := range rep.Checks {
		if c.Status == "fail" {
			exit = verb.ExitRuntime
		}
	}
	if f.format == "json" {
		return max(exit, verb.WriteJSONExit(streams, rep))
	}
	writeLoginText(streams.Out, rep)
	return exit
}

// execLogin replaces this process with the agent's login command so the terminal belongs to it.
func execLogin(reg *registry.Registry, agent route.AgentID, streams verb.IO) int {
	sd, ok := reg.SignInDriver(agent)
	if !ok {
		fmt.Fprintf(streams.Err, "claude-code configure login: no sign-in for agent %q\n", agent)
		return verb.ExitUsage
	}
	argv := sd.LoginArgv()
	return verb.FailRuntime(streams, "configure login", syscall.Exec(argv[0], argv, os.Environ()))
}

// checkLogins sends one tiny prompt through each signed-in agent's own login via doctor live's cell runner.
func checkLogins(ctx context.Context, rows []subagents.SignIn) ([]loginCheck, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var out []loginCheck
	for _, r := range rows {
		if r.Status != subagents.SignedIn {
			continue
		}
		provider, ok := ownLoginProvider[r.Agent]
		if !ok {
			out = append(out, loginCheck{Agent: r.Agent, Status: "skip", Detail: "no single own-login provider"})
			continue
		}
		f := doctor.LiveFinding(ctx, self, doctor.LiveCell{Agent: r.Agent, Provider: provider, Runner: route.RunnerCLI})
		st := "fail"
		switch f.Status {
		case doctor.StatusOK:
			st = "ok"
		case doctor.StatusSkip:
			st = "skip"
		}
		out = append(out, loginCheck{Agent: r.Agent, Status: st, Detail: f.Summary})
	}
	return out, nil
}

func writeLoginText(w io.Writer, rep loginReport) {
	rows := make([][]string, 0, len(rep.Agents))
	for _, s := range rep.Agents {
		rows = append(rows, []string{string(s.Agent), string(s.Status), s.Method, s.Account, s.Binary})
	}
	writeTable(w, []string{"AGENT", "STATUS", "METHOD", "ACCOUNT", "BINARY"}, rows)
	for _, c := range rep.Checks {
		fmt.Fprintf(w, "%-8s %-5s %s\n", c.Agent, c.Status, c.Detail)
	}
}
