package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
)

const (
	dispatchIDEnv = "CLAUDE_CODE_DISPATCH_ID"
	bgRecordWait  = 2 * time.Second
)

// dispatchRun is one supervised task: the plan's hops in order, in workdir, with this process's environment.
type dispatchRun struct {
	plan         route.RoutePlan
	abilities    []subagents.AbilityPlan
	workdir      string
	prompt       string
	role         subagents.BriefRole
	parent       ids.DispatchID
	sessionID    string
	dispatchID   ids.DispatchID
	timeout      time.Duration
	tools        bool
	outputSchema []byte
}

func runDispatch(ctx context.Context, reg *drivers.Registry, run dispatchRun) (dispatchexec.Result, error) {
	hops := make([]route.Resolved, 0, len(run.plan.Hops))
	for _, hop := range run.plan.Hops {
		hops = append(hops, hop.Route)
	}
	if len(hops) == 0 {
		return dispatchexec.Result{}, fmt.Errorf("no route: %s", firstNonEmpty(run.plan.Reason, "no hop"))
	}
	id := run.dispatchID
	if id == "" {
		id = newDispatchID(hops[0].Agent, time.Now())
	}
	parent := run.parent
	if parent == "" {
		parent = ids.DispatchID(strings.TrimSpace(os.Getenv(dispatchIDEnv)))
	}
	env := append(os.Environ(), dispatchIDEnv+"="+string(id))
	spec := subagents.LaunchSpec{
		Trace: subagents.Trace{Dispatch: id, Parent: parent}, Route: hops[0],
		Prompt: run.prompt, Workdir: run.workdir, Env: env, Tools: run.tools,
		Abilities: run.abilities, Role: run.role, SessionID: run.sessionID,
		OutputSchema: run.outputSchema,
		Budget:       meter.BudgetSpec{Deadline: run.timeout},
	}
	return dispatchexec.New(dispatchDir(), reg, nil).WithPrepare(prepareDispatchHop).Run(ctx, spec, hops)
}

func readDispatchTask(pos []string, in io.Reader) (string, error) {
	if len(pos) == 1 && pos[0] == "-" {
		raw, err := io.ReadAll(in)
		if err != nil {
			return "", fmt.Errorf("read stdin task: %w", err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return strings.TrimSpace(strings.Join(pos, " ")), nil
}

func resolveDispatchWorkdir(dir string) (string, error) {
	if dir != "" {
		return dir, nil
	}
	return os.Getwd()
}

type bgDispatchReport struct {
	ID      ids.DispatchID `json:"id"`
	Agent   route.AgentID  `json:"agent"`
	Model   route.ModelID  `json:"model"`
	Status  string         `json:"status"`
	PID     int            `json:"pid"`
	LogPath string         `json:"log_path"`
}

// launchBackgroundDispatch forks a detached foreground dispatch with a pre-assigned ID and waits for its record.
func launchBackgroundDispatch(streams IO, preview dispatchPreview, df dispatchFlags) int {
	primary, _ := preview.Plan.Primary()
	id := newDispatchID(primary.Route.Agent, time.Now())
	workdir, err := resolveDispatchWorkdir(df.workdir)
	if err != nil {
		return failRuntime(streams, "agents dispatch", err)
	}
	dir := dispatchDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return failRuntime(streams, "agents dispatch", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return failRuntime(streams, "agents dispatch", err)
	}
	logPath := filepath.Join(dir, string(id)+".log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return failRuntime(streams, "agents dispatch", err)
	}
	defer func() { _ = logFile.Close() }()
	cmd := exec.Command(exe, buildChildDispatchArgs(df, id, workdir)...)
	cmd.Dir, cmd.Stdin = workdir, strings.NewReader(df.rf.task)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return failRuntime(streams, "agents dispatch", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	waitForDispatchRecord(filepath.Join(dir, string(id)+".json"), bgRecordWait)
	rep := bgDispatchReport{
		ID: id, Agent: primary.Route.Agent, Model: primary.Route.Model,
		Status: "running", PID: pid, LogPath: logPath,
	}
	if df.rf.format == "json" {
		return writeJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "dispatch: %s  status: running  agent: %s  model: %s  pid: %d\n",
		rep.ID, rep.Agent, rep.Model, rep.PID)
	return ExitOK
}

func buildChildDispatchArgs(df dispatchFlags, id ids.DispatchID, workdir string) []string {
	args := []string{"agents", "dispatch", "--dispatch-id", string(id), "--agent", df.agent, "--workdir", workdir}
	pairs := [][2]string{
		{"--provider", df.rf.provider}, {"--profile", df.rf.profile}, {"--model", df.rf.model},
		{"--runner", df.rf.runner}, {"--tier", df.rf.tier}, {"--effort", df.rf.effort},
		{"--pool", df.rf.pool}, {"--fallback", df.rf.fallback}, {"--vault", df.rf.vaultPath},
		{"--role", df.role}, {"--parent", firstNonEmpty(df.parent, os.Getenv(dispatchIDEnv))},
		{"--session", df.session},
	}
	for _, p := range pairs {
		if p[1] != "" {
			args = append(args, p[0], p[1])
		}
	}
	if df.rf.direct {
		args = append(args, "--direct")
	}
	if !df.tools {
		args = append(args, "--tools=false")
	}
	if df.timeout > 0 {
		args = append(args, "--timeout", df.timeout.String())
	}
	for _, a := range df.abilities {
		v := string(a.Ability)
		if a.Via != "" {
			v += "=" + string(a.Via)
		}
		args = append(args, "--ability", v)
	}
	return append(args, "--", "-")
}

func waitForDispatchRecord(path string, maxWait time.Duration) {
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}
