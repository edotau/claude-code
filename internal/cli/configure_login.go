package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/verb"
)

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

func runConfigureLogin(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("login", args, streams)
	if code != -1 {
		return code
	}
	if len(pos) > 1 {
		fmt.Fprintln(streams.Err, "usage: claude-code configure login [<agent>] [--check] [--format text|json]")
		return verb.ExitUsage
	}
	reg, closeReg, err := agents.NewDriverRegistry()
	if err != nil {
		return verb.FailRuntime(streams, "configure login", err)
	}
	defer closeReg()
	if len(pos) == 1 {
		return execLogin(reg, route.AgentID(pos[0]), streams)
	}
	rep := loginReport{Agents: reg.SignIns(ctx)}
	if a.check {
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
	if a.format == "json" {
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
