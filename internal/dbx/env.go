package dbx

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/ops/install"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/auth"
	provdbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/verb"
)

func runDbxEnv(ctx context.Context, args []string, streams verb.IO) int {
	ownArgs, execArgs, hasDashDash := splitDashDash(args)
	fs := flag.NewFlagSet("databricks env", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var profile string
	fs.StringVar(&profile, "profile", "", "Databricks workspace profile (dev|qa|prod)")
	fs.StringVar(&profile, "p", "", "shorthand for --profile")
	kind := fs.String("auth", "", "credential kind: m2m|oauth|pat (default: m2m then oauth)")
	native := fs.String("native", "", "path to vendor databricks binary for --exec")
	doExec := fs.Bool("exec", false, "exec vendor databricks with in-memory credentials")
	doExport := fs.Bool("export", false, "include raw DATABRICKS_TOKEN in shell output")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "sh", "output format (sh|json)")
	pos, code := verb.ParseFlags(fs, ownArgs, streams, verb.UsageLine(
		"claude-code databricks env [-p|--profile P] [--auth m2m|oauth|pat] [--export] [--format sh|json]\n"+
			"       claude-code databricks env [-p|--profile P] [--auth m2m|oauth|pat] [--native PATH] --exec -- <args...>"))
	if code != -1 {
		return code
	}
	if !*doExec && (len(pos) > 0 || hasDashDash) {
		fmt.Fprintln(streams.Err, "claude-code databricks env: unexpected arguments (pass --exec -- <args...> to run databricks)")
		return verb.ExitUsage
	}
	if *format != "sh" && *format != "text" && *format != "json" {
		fmt.Fprintf(streams.Err, "claude-code databricks env: invalid --format %q (want sh|json)\n", *format)
		return verb.ExitUsage
	}
	if *doExec {
		execArgs = append(slices.Clone(pos), execArgs...)
		var stripped string
		execArgs, stripped = consumeDatabricksProfileArgs(execArgs)
		profile = cmp.Or(profile, stripped)
	}
	res, code := resolveDbxEnvForVerb(ctx, *vaultPath, profile, *kind, "databricks env", streams)
	if code != -1 {
		return code
	}
	if *doExec {
		return execNativeDatabricks(ctx, *native, res, execArgs, streams)
	}
	return renderDbxEnv(streams, res, *format, *doExport)
}

func resolveDbxEnvForVerb(
	ctx context.Context, vaultPath, profile, kind, cmdName string, streams verb.IO,
) (provdbx.EnvResolution, int) {
	env, err := OpenEnv(ctx, vaultPath, false)
	if err != nil {
		return provdbx.EnvResolution{}, verb.FailRuntime(streams, cmdName, err)
	}
	defer env.Close()
	res, err := provdbx.ResolveEnv(ctx, env.Reg, auth.NewAcquirer(env.Store, nil), profile, reach.AuthKind(kind))
	if err != nil {
		return provdbx.EnvResolution{}, verb.FailRuntime(streams, cmdName, err)
	}
	return res, -1
}

func renderDbxEnv(streams verb.IO, res provdbx.EnvResolution, format string, doExport bool) int {
	tok := res.Env["DATABRICKS_TOKEN"]
	if format == "json" {
		shownEnv := map[string]string{
			"DATABRICKS_HOST":                  res.Env["DATABRICKS_HOST"],
			"DATABRICKS_CLI_DISABLE_TELEMETRY": res.Env["DATABRICKS_CLI_DISABLE_TELEMETRY"],
		}
		if doExport {
			shownEnv["DATABRICKS_TOKEN"] = tok
		}
		doc := map[string]any{
			"schema":      1,
			"profile":     res.Profile,
			"host":        res.Host,
			"auth":        res.Auth,
			"expires_at":  res.ExpiresAt,
			"fingerprint": auth.Fingerprint(tok),
			"unset":       res.Unset,
			"env":         shownEnv,
		}
		return verb.WriteJSONExit(streams, doc)
	}
	for _, u := range res.Unset {
		fmt.Fprintf(streams.Out, "unset %s\n", u)
	}
	fmt.Fprintf(streams.Out, "export DATABRICKS_HOST=%s\n", shellSingleQuote(res.Env["DATABRICKS_HOST"]))
	fmt.Fprintf(streams.Out, "export DATABRICKS_CLI_DISABLE_TELEMETRY=%s\n",
		shellSingleQuote(res.Env["DATABRICKS_CLI_DISABLE_TELEMETRY"]))
	if doExport {
		fmt.Fprintf(streams.Out, "export DATABRICKS_TOKEN=%s\n", shellSingleQuote(tok))
	} else {
		fmt.Fprintf(streams.Out, "# DATABRICKS_TOKEN redacted (fingerprint %s); pass --export or --exec\n",
			auth.Fingerprint(tok))
	}
	return verb.ExitOK
}

func execNativeDatabricks(
	ctx context.Context, nativePath string, res provdbx.EnvResolution, argv []string, streams verb.IO,
) int {
	bin := strings.TrimSpace(nativePath)
	if bin == "" {
		home, _ := os.UserHomeDir()
		bin = install.FindNativeDatabricks(home, filepath.Join(paths.ConfigDir(), "bin"))
	}
	if bin == "" {
		return verb.FailRuntime(streams, "databricks env --exec",
			errors.New("vendor databricks CLI not found on PATH"))
	}
	drop := append(slices.Clone(res.Unset), "DATABRICKS_HOST", "DATABRICKS_TOKEN")
	telemetry := os.Getenv("DATABRICKS_CLI_DISABLE_TELEMETRY")
	if telemetry == "" {
		drop = append(drop, "DATABRICKS_CLI_DISABLE_TELEMETRY")
		telemetry = res.Env["DATABRICKS_CLI_DISABLE_TELEMETRY"]
	}
	childEnv := proc.ScrubEnv(os.Environ(), proc.EnvRules{DropNames: drop})
	childEnv = append(childEnv,
		"DATABRICKS_HOST="+res.Env["DATABRICKS_HOST"],
		"DATABRICKS_TOKEN="+res.Env["DATABRICKS_TOKEN"],
		"DATABRICKS_CLI_DISABLE_TELEMETRY="+telemetry,
	)
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Env = childEnv
	cmd.Stdin = streams.In
	cmd.Stdout = streams.Out
	cmd.Stderr = streams.Err
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		return verb.FailRuntime(streams, "databricks env --exec", err)
	}
	return verb.ExitOK
}

func runDbxCredential(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks credential", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var profile string
	fs.StringVar(&profile, "profile", "", "Databricks workspace profile (dev|qa|prod)")
	fs.StringVar(&profile, "p", "", "shorthand for --profile")
	hostFlag := fs.String("host", "", "Databricks workspace host URL")
	kind := fs.String("auth", "", "credential kind: m2m|oauth|pat")
	vaultPath := fs.String("vault", "", "vault database path")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks credential [--host <url>] [-p|--profile P] [--auth m2m|oauth|pat]"))
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintf(streams.Err, "claude-code databricks credential: unexpected arguments %q\n", pos)
		return verb.ExitUsage
	}
	env, err := OpenEnv(ctx, *vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks credential", err)
	}
	defer env.Close()
	raw, err := provdbx.CredentialJSON(ctx, env.Reg, auth.NewAcquirer(env.Store, nil), cmp.Or(*hostFlag, profile), reach.AuthKind(*kind))
	if err != nil {
		return verb.FailRuntime(streams, "databricks credential", err)
	}
	_, _ = streams.Out.Write(raw)
	return verb.ExitOK
}

func splitDashDash(args []string) (before, after []string, found bool) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:], true
		}
	}
	return args, nil, false
}

// consumeDatabricksProfileArgs strips -p/--profile from vendor CLI args so Unified Auth sees only env credentials.
func consumeDatabricksProfileArgs(args []string) ([]string, string) {
	out := make([]string, 0, len(args))
	var profile string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		if (arg == "-p" || arg == "--profile") && i+1 < len(args) {
			profile = args[i+1]
			i++
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--profile="); ok {
			profile = val
			continue
		}
		out = append(out, arg)
	}
	return out, strings.TrimSpace(profile)
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
