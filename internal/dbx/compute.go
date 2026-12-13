package dbx

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/ops/install"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	provdbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/verb"
)

// runFlags is the parsed command line of databricks run.
type runFlags struct {
	opts      provdbx.RunOpts
	file      string
	vaultPath string
	format    string
}

func runDbxRun(ctx context.Context, args []string, streams verb.IO) int {
	f, code := parseDbxRun(args, streams)
	if code != -1 {
		return code
	}
	src, err := os.ReadFile(f.file)
	if err != nil {
		return verb.FailRuntime(streams, "databricks run", err)
	}
	f.opts.Source = src
	reg, acq, err := loadRegistryAndAcquirer(ctx, f.vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks run", err)
	}
	res, runErr := provdbx.SubmitOneShotRun(ctx, reg, acq, f.opts)
	if res.RunID == 0 && runErr != nil {
		return verb.FailRuntime(streams, "databricks run", runErr)
	}
	if f.format == "json" {
		if code := verb.WriteJSONExit(streams, res); code != verb.ExitOK || runErr == nil {
			return code
		}
	} else {
		renderRunResult(streams.Out, res)
	}
	if runErr != nil {
		return verb.FailRuntime(streams, "databricks run", runErr)
	}
	return verb.ExitOK
}

func parseDbxRun(args []string, streams verb.IO) (runFlags, int) {
	fs := flag.NewFlagSet("databricks run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var f runFlags
	var deps repeatFlag
	fs.StringVar(&f.opts.Profile, "profile", "", "Databricks workspace profile (default: the only one, else dev)")
	fs.StringVar(&f.opts.Profile, "p", "", "shorthand for --profile")
	fs.Var(&deps, "dep", "pip dependency for the serverless environment (repeatable)")
	fs.StringVar(&f.opts.Name, "name", "", "run slug (default: the file's base name)")
	fs.StringVar(&f.opts.WorkspacePath, "workspace-path", "", "notebook path (default: ~/.claude-code/runs/<slug>)")
	fs.StringVar(&f.opts.Language, "lang", "", "python|sql (default: from the file extension)")
	fs.BoolVar(&f.opts.NoWait, "no-wait", false, "return after submit without polling")
	fs.StringVar(&f.vaultPath, "vault", "", "vault database path")
	fs.StringVar(&f.format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks run <file.py|file.sql> [-p|--profile P] [--dep pkg]... [--name slug]\n"+
			"       [--workspace-path P] [--lang python|sql] [--no-wait] [--format text|json]"))
	if code != -1 {
		return f, code
	}
	if code := verb.CheckTextJSON(streams, "databricks run", nil, f.format); code != -1 {
		return f, code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code databricks run: want exactly one <file.py|file.sql> argument")
		return f, verb.ExitUsage
	}
	f.file, f.opts.Dependencies = pos[0], deps
	ext := strings.ToLower(filepath.Ext(f.file))
	if f.opts.Language == "" && ext == ".sql" {
		f.opts.Language = "sql"
	}
	if f.opts.Name == "" {
		f.opts.Name = strings.TrimSuffix(filepath.Base(f.file), filepath.Ext(f.file))
	}
	return f, -1
}

func renderRunResult(w io.Writer, res provdbx.RunResult) {
	state := res.LifeCycleState
	if res.ResultState != "" {
		state += "/" + res.ResultState
	}
	fmt.Fprintf(w, "run %d  %s  profile=%s\n", res.RunID, state, res.Profile)
	fmt.Fprintf(w, "notebook: %s\n", res.WorkspacePath)
	for _, kv := range [][2]string{
		{"url", res.RunPageURL}, {"output", res.Output}, {"error", res.Error}, {"trace", res.ErrorTrace},
	} {
		if kv[1] != "" {
			fmt.Fprintf(w, "%s: %s\n", kv[0], strings.TrimRight(kv[1], "\n"))
		}
	}
}

// nativeCLI runs the vendor databricks binary with in-memory vault credentials and no profile file lookup.
type nativeCLI struct {
	bin string
	env []string
}

// resolveNativeDatabricksBin is the --native path, else the vendor binary on PATH outside the harness shim.
func resolveNativeDatabricksBin(native string) (string, error) {
	if bin := strings.TrimSpace(native); bin != "" {
		return bin, nil
	}
	home, _ := os.UserHomeDir()
	if bin := install.FindNativeDatabricks(home, filepath.Join(paths.ConfigDir(), "bin")); bin != "" {
		return bin, nil
	}
	return "", errors.New("vendor databricks CLI not found on PATH")
}

// buildChildEnv drops conflicting Unified Auth variables and injects host, token and the telemetry opt-out.
func buildChildEnv(res provdbx.EnvResolution) []string {
	drop := append(slices.Clone(res.Unset), "DATABRICKS_HOST", "DATABRICKS_TOKEN")
	telemetry := os.Getenv("DATABRICKS_CLI_DISABLE_TELEMETRY")
	if telemetry == "" {
		drop = append(drop, "DATABRICKS_CLI_DISABLE_TELEMETRY")
		telemetry = res.Env["DATABRICKS_CLI_DISABLE_TELEMETRY"]
	}
	env := proc.ScrubEnv(os.Environ(), proc.EnvRules{DropNames: drop})
	return append(env,
		"DATABRICKS_HOST="+res.Env["DATABRICKS_HOST"],
		"DATABRICKS_TOKEN="+res.Env["DATABRICKS_TOKEN"],
		"DATABRICKS_CLI_DISABLE_TELEMETRY="+telemetry,
	)
}

// openNativeCLI resolves credentials and the binary; it takes no local training hold since the work runs remotely.
func openNativeCLI(ctx context.Context, c airCommon, cmdName string, streams verb.IO) (nativeCLI, int) {
	bin, err := resolveNativeDatabricksBin(c.native)
	if err != nil {
		return nativeCLI{}, verb.FailRuntime(streams, cmdName, err)
	}
	res, code := resolveDbxEnvForVerb(ctx, c.vaultPath, c.profile, c.auth, cmdName, streams)
	if code != -1 {
		return nativeCLI{}, code
	}
	return nativeCLI{bin: bin, env: buildChildEnv(res)}, -1
}

// run streams argv's output; the int is the child's exit code, or -1 when it could not start.
func (n nativeCLI) run(ctx context.Context, argv []string, stdout, stderr io.Writer) (int, error) {
	cmd := exec.CommandContext(ctx, n.bin, argv...)
	cmd.Env = n.env
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	return -1, err
}

func (n nativeCLI) capture(ctx context.Context, argv []string, stderr io.Writer) ([]byte, int, error) {
	var out bytes.Buffer
	exit, err := n.run(ctx, argv, &out, stderr)
	return out.Bytes(), exit, err
}

// airEnvelope is the native CLI's -o json shape; error.kind is PERMANENT, NOT_FOUND, CONFLICT or TRANSIENT.
type airEnvelope struct {
	V     int             `json:"v"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error *struct {
		Code      string `json:"code"`
		Kind      string `json:"kind"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	} `json:"error,omitempty"`
}

// renderAirJSON prints a -o json reply: raw for --format json, indented data for text, a one-line error on failure.
func renderAirJSON(streams verb.IO, cmdName string, out []byte, exit int, format string) int {
	var env airEnvelope
	parsed := json.Unmarshal(out, &env) == nil
	if format == "json" || !parsed {
		_, _ = streams.Out.Write(out)
	}
	if parsed && env.Error != nil {
		e := env.Error
		fmt.Fprintf(streams.Err, "claude-code %s: %s %s: %s (retryable=%t)\n", cmdName, e.Kind, e.Code, e.Message, e.Retryable)
		return max(exit, verb.ExitRuntime)
	}
	if parsed && format != "json" && len(env.Data) > 0 {
		var pretty bytes.Buffer
		if json.Indent(&pretty, env.Data, "", "  ") == nil {
			verb.WriteLine(streams.Out, pretty.String())
		}
	}
	if exit != 0 {
		fmt.Fprintf(streams.Err, "claude-code %s: databricks exited %d\n", cmdName, exit)
	}
	return exit
}

// airValueFlags are the air subcommands' flags that take a value, so dispatch skips their values.
var airValueFlags = []string{
	"profile", "p", "auth", "vault", "native", "format", "file", "idempotency-key", "retries", "override",
	"tail", "retry", "node",
}

func runDbxAir(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, airSpec())
}

// airSpec sits one level below databricks, so its actions are mode flags (--submit, --status, ...), not words.
func airSpec() verb.Spec {
	return verb.Spec{
		Name:       "air",
		ValueFlags: airValueFlags,
		Commands: []verb.Command{
			{Name: "submit", Group: "RUNS", Summary: "dry-run then submit an AI Runtime workload YAML", Run: runAirSubmit},
			{Name: "status", Group: "RUNS", Args: "[<run-id>]", Summary: "show one run, or list runs", Run: runAirStatus},
			{Name: "logs", Group: "RUNS", Args: "<run-id>", Summary: "fetch or follow a run's logs", Run: runAirLogs},
			{Name: "cancel", Group: "RUNS", Args: "<run-id>", Summary: "cancel a run", Run: runAirCancel},
			{Name: "pull", Group: "DATA", Args: "<volume-path> <local-dest>", Summary: "copy a UC Volume path to local disk",
				Run: runAirPull},
		},
		Notes: []string{"Credentials come from the vault in memory; no local training hold is taken."},
	}.Under("databricks")
}

// airCommon is the flags every air subcommand shares.
type airCommon struct {
	profile, auth, vaultPath, native, format string
}

func addAirCommon(fs *flag.FlagSet, withFormat bool) *airCommon {
	c := &airCommon{format: "text"}
	fs.StringVar(&c.profile, "profile", "", "Databricks workspace profile (default: the only one, else dev)")
	fs.StringVar(&c.profile, "p", "", "shorthand for --profile")
	fs.StringVar(&c.auth, "auth", "", "credential kind: m2m|oauth|pat (default: m2m then oauth)")
	fs.StringVar(&c.vaultPath, "vault", "", "vault database path")
	fs.StringVar(&c.native, "native", "", "path to the vendor databricks binary")
	if withFormat {
		fs.StringVar(&c.format, "format", "text", "output format (text|json)")
	}
	return c
}

// parseAir parses one air subcommand and checks its positional count and --format.
func parseAir(fs *flag.FlagSet, c *airCommon, args []string, streams verb.IO, usage string, minPos, maxPos int) ([]string, int) {
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(usage))
	if code != -1 {
		return nil, code
	}
	if c.format != "text" && c.format != "json" {
		fmt.Fprintf(streams.Err, "claude-code %s: invalid --format %q (want text|json)\n", fs.Name(), c.format)
		return nil, verb.ExitUsage
	}
	if len(pos) < minPos || len(pos) > maxPos {
		fmt.Fprintf(streams.Err, "claude-code %s: unexpected arguments %q\n\n", fs.Name(), pos)
		verb.UsageLine(usage)(streams.Err)
		return nil, verb.ExitUsage
	}
	return pos, -1
}

// airSubmitFlags is the parsed command line of databricks air --submit.
type airSubmitFlags struct {
	common            *airCommon
	file, key         string
	retries           int
	watch, skipDryRun bool
	overrides         repeatFlag
}

func parseAirSubmit(args []string, streams verb.IO) (airSubmitFlags, int) {
	fs := flag.NewFlagSet("databricks air --submit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := airSubmitFlags{common: addAirCommon(fs, true)}
	fs.StringVar(&f.file, "file", "", "workload YAML config")
	fs.StringVar(&f.key, "idempotency-key", "", "dedupe key (default: cc-<file slug>-<YYYYMMDD>-<digest>)")
	fs.IntVar(&f.retries, "retries", 0, "max_retries for the run (default 0: a failed GPU run is not rerun)")
	fs.BoolVar(&f.watch, "watch", false, "stream logs until the run completes")
	fs.BoolVar(&f.skipDryRun, "skip-dry-run", false, "submit without the --dry-run preflight")
	fs.Var(&f.overrides, "override", "override a YAML field k=v (repeatable)")
	_, code := parseAir(fs, f.common, args, streams,
		"claude-code databricks air --submit --file <workload.yaml> [-p P] [--idempotency-key K] [--retries N]\n"+
			"       [--watch] [--skip-dry-run] [--override k=v]... [--format text|json]", 0, 0)
	if code != -1 {
		return f, code
	}
	if strings.TrimSpace(f.file) == "" {
		fmt.Fprintln(streams.Err, "claude-code databricks air --submit: --file <workload.yaml> is required")
		return f, verb.ExitUsage
	}
	if f.key == "" {
		f.key = airIdempotencyKey(f.file, f.overrides, f.retries, time.Now())
	}
	return f, -1
}

// airIdempotencyKey hashes the YAML bytes and overrides per UTC day so identical reruns dedupe while edits resubmit.
func airIdempotencyKey(file string, overrides []string, retries int, now time.Time) string {
	base := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	var b strings.Builder
	for _, r := range strings.ToLower(base) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	slug := cmp.Or(strings.Trim(b.String(), "-"), "run")
	h := sha256.New()
	if raw, err := os.ReadFile(file); err == nil {
		_, _ = h.Write(raw)
	}
	for _, o := range overrides {
		_, _ = io.WriteString(h, "\x00"+o)
	}
	_, _ = io.WriteString(h, "\x00retries="+strconv.Itoa(retries))
	sum := hex.EncodeToString(h.Sum(nil))[:6]
	return "cc-" + slug + "-" + now.UTC().Format("20060102") + "-" + sum
}

// airRunArgs is `air run --file F --override ...`, adding max_retries=<--retries> unless an override sets it.
func airRunArgs(f airSubmitFlags) []string {
	argv := []string{"air", "run", "--file", f.file}
	hasRetries := false
	for _, o := range f.overrides {
		key, _, _ := strings.Cut(o, "=")
		hasRetries = hasRetries || strings.TrimSpace(key) == "max_retries"
		argv = append(argv, "--override", o)
	}
	if !hasRetries {
		argv = append(argv, "--override", "max_retries="+strconv.Itoa(f.retries))
	}
	return argv
}

func runAirSubmit(ctx context.Context, args []string, streams verb.IO) int {
	const name = "databricks air --submit"
	f, code := parseAirSubmit(args, streams)
	if code != -1 {
		return code
	}
	n, code := openNativeCLI(ctx, *f.common, name, streams)
	if code != -1 {
		return code
	}
	base := airRunArgs(f)
	if !f.skipDryRun {
		out, exit, err := n.capture(ctx, slices.Concat(base, []string{"--dry-run", "-o", "json"}), streams.Err)
		if err != nil {
			return verb.FailRuntime(streams, name, err)
		}
		if exit != 0 {
			return renderAirJSON(streams, name+" --dry-run", out, exit, f.common.format)
		}
	}
	argv := slices.Concat(base, []string{"--idempotency-key", f.key})
	if f.watch {
		return n.stream(ctx, slices.Concat(argv, []string{"--watch"}), name, streams)
	}
	return n.captureJSON(ctx, slices.Concat(argv, []string{"-o", "json"}), name, f.common.format, streams)
}

func (n nativeCLI) stream(ctx context.Context, argv []string, cmdName string, streams verb.IO) int {
	exit, err := n.run(ctx, argv, streams.Out, streams.Err)
	if err != nil {
		return verb.FailRuntime(streams, cmdName, err)
	}
	return exit
}

func (n nativeCLI) captureJSON(ctx context.Context, argv []string, cmdName, format string, streams verb.IO) int {
	out, exit, err := n.capture(ctx, argv, streams.Err)
	if err != nil {
		return verb.FailRuntime(streams, cmdName, err)
	}
	return renderAirJSON(streams, cmdName, out, exit, format)
}

func runAirStatus(ctx context.Context, args []string, streams verb.IO) int {
	const name = "databricks air --status"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	c := addAirCommon(fs, true)
	all := fs.Bool("all", false, "list runs in all states (default: active only)")
	pos, code := parseAir(fs, c, args, streams,
		"claude-code databricks air --status [<run-id>] [-p P] [--all] [--format text|json]", 0, 1)
	if code != -1 {
		return code
	}
	argv := []string{"air", "list", "-o", "json"}
	if len(pos) == 1 {
		argv = []string{"air", "get", pos[0], "-o", "json"}
	} else if *all {
		argv = append(argv, "--all-status")
	}
	n, code := openNativeCLI(ctx, *c, name, streams)
	if code != -1 {
		return code
	}
	return n.captureJSON(ctx, argv, name, c.format, streams)
}

// airLogsWindow bounds a non --follow logs call, since the vendor CLI follows an active run until it ends.
const airLogsWindow = 20 * time.Second

func runAirLogs(ctx context.Context, args []string, streams verb.IO) int {
	const name = "databricks air --logs"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	c := addAirCommon(fs, false)
	tail := fs.Int("tail", 0, "print the last N lines (0 = vendor default)")
	retry := fs.Int("retry", -1, "retry attempt to read (-1 = latest)")
	node := fs.Int("node", -1, "node to read (-1 = vendor default)")
	follow := fs.Bool("follow", false, "keep streaming an active run until it completes")
	pos, code := parseAir(fs, c, args, streams,
		"claude-code databricks air --logs <run-id> [-p P] [--tail N] [--retry N] [--node N] [--follow]", 1, 1)
	if code != -1 {
		return code
	}
	argv := []string{"air", "logs", pos[0], "--retry", strconv.Itoa(*retry)}
	if *tail > 0 {
		argv = append(argv, "--tail", strconv.Itoa(*tail))
	}
	if *node >= 0 {
		argv = append(argv, "--node", strconv.Itoa(*node))
	}
	n, code := openNativeCLI(ctx, *c, name, streams)
	if code != -1 {
		return code
	}
	if *follow {
		return n.stream(ctx, argv, name, streams)
	}
	return n.streamWindow(ctx, argv, name, streams)
}

func (n nativeCLI) streamWindow(ctx context.Context, argv []string, cmdName string, streams verb.IO) int {
	winCtx, cancel := context.WithTimeout(ctx, airLogsWindow)
	defer cancel()
	exit := n.stream(winCtx, argv, cmdName, streams)
	if ctx.Err() == nil && errors.Is(winCtx.Err(), context.DeadlineExceeded) {
		fmt.Fprintf(streams.Err, "claude-code %s: stopped after %s; pass --follow to keep streaming\n", cmdName, airLogsWindow)
		return verb.ExitOK
	}
	return exit
}

func runAirCancel(ctx context.Context, args []string, streams verb.IO) int {
	const name = "databricks air --cancel"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	c := addAirCommon(fs, true)
	pos, code := parseAir(fs, c, args, streams, "claude-code databricks air --cancel <run-id> [-p P] [--format text|json]", 1, 1)
	if code != -1 {
		return code
	}
	n, code := openNativeCLI(ctx, *c, name, streams)
	if code != -1 {
		return code
	}
	return n.captureJSON(ctx, []string{"air", "cancel", pos[0], "-o", "json"}, name, c.format, streams)
}

func runAirPull(ctx context.Context, args []string, streams verb.IO) int {
	const name = "databricks air --pull"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	c := addAirCommon(fs, false)
	pos, code := parseAir(fs, c, args, streams, "claude-code databricks air --pull <volume-path> <local-dest> [-p P]", 2, 2)
	if code != -1 {
		return code
	}
	src, err := volumeURI(pos[0])
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code %s: %v\n", name, err)
		return verb.ExitUsage
	}
	n, code := openNativeCLI(ctx, *c, name, streams)
	if code != -1 {
		return code
	}
	return n.stream(ctx, []string{"fs", "cp", "-r", src, pos[1]}, name, streams)
}

// volumeURI maps /Volumes/... to the dbfs:/Volumes/... form `databricks fs cp` reads.
func volumeURI(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if strings.HasPrefix(p, "dbfs:/Volumes/") {
		return p, nil
	}
	if strings.HasPrefix(p, "/Volumes/") {
		return "dbfs:" + p, nil
	}
	return "", fmt.Errorf("volume path %q must start with /Volumes/ or dbfs:/Volumes/", raw)
}
