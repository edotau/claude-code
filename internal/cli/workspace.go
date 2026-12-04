package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	dbx "github.com/edotau/claude-code/internal/ops/databricks"
	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// dbxExitAuth is the api verb's exit code for a 401 or 403 answer.
const dbxExitAuth = 3

func runDbxAPI(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("databricks api", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var profile string
	fs.StringVar(&profile, "profile", "", "Databricks profile (default: the only one)")
	fs.StringVar(&profile, "p", "", "shorthand for --profile")
	vaultPath := fs.String("vault", "", "vault database path")
	pos, code := parseFlags(fs, args, streams, usageLine("claude-code databricks api /api/<path> [-p|--profile P]"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code databricks api: want exactly one /api/<path> argument")
		return ExitUsage
	}
	if err := dbx.ValidateAPIPath(pos[0]); err != nil {
		fmt.Fprintf(streams.Err, "claude-code databricks api: %v\n", err)
		return ExitUsage
	}
	env, err := openDbxEnv(ctx, *vaultPath, false)
	if err != nil {
		return failRuntime(streams, "databricks api", err)
	}
	defer env.close()
	res, err := dbx.APIGet(ctx, env.reg, auth.NewAcquirer(env.store, nil), profile, pos[0])
	if err != nil {
		return failRuntime(streams, "databricks api", err)
	}
	if res.Status >= http.StatusOK && res.Status < http.StatusMultipleChoices {
		_, _ = streams.Out.Write(res.Body)
		return ExitOK
	}
	fmt.Fprintf(streams.Err, "claude-code databricks api: HTTP %d\n", res.Status)
	if res.Status == http.StatusUnauthorized || res.Status == http.StatusForbidden {
		return dbxExitAuth
	}
	return ExitRuntime
}

func runDbxToken(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("databricks token", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var profile string
	fs.StringVar(&profile, "profile", "", "Databricks profile (default: the only one)")
	fs.StringVar(&profile, "p", "", "shorthand for --profile")
	kind := fs.String("auth", "", "credential kind: oauth|m2m|pat (default: the profile's own)")
	doCopy := fs.Bool("copy", false, "put the token on the clipboard")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code databricks token [-p|--profile P] [--auth oauth|m2m|pat] [--copy] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "databricks token", pos, *format); code != -1 {
		return code
	}
	env, err := openDbxEnv(ctx, *vaultPath, false)
	if err != nil {
		return failRuntime(streams, "databricks token", err)
	}
	defer env.close()
	rep, value, err := dbx.FetchToken(ctx, env.reg, auth.NewAcquirer(env.store, nil), profile, reach.AuthKind(*kind))
	if err != nil {
		return failRuntime(streams, "databricks token", err)
	}
	if *doCopy {
		if err := host.Copy(ctx, value); err != nil {
			return failRuntime(streams, "databricks token", err)
		}
	}
	if *format == "json" {
		return writeJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "profile: %s (%s)  auth: %s\n", rep.Profile, dbxOrDash(rep.Host), rep.Auth)
	if !rep.ExpiresAt.IsZero() {
		fmt.Fprintf(streams.Out, "expires: %s\n", rep.ExpiresAt.Local().Format("2006-01-02 15:04"))
	}
	fmt.Fprintf(streams.Out, "fingerprint: %s  length: %d\n", rep.Fingerprint, rep.Length)
	if *doCopy {
		fmt.Fprintln(streams.Out, "copied to the clipboard")
	}
	return ExitOK
}

func runDbxExport(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("databricks export", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfgPath := fs.String("config", "", "Databricks config path (default ~/.databrickscfg)")
	out := fs.String("out", "", "write to FILE (0600) instead of stdout")
	vaultPath := fs.String("vault", "", "vault database path")
	pos, code := parseFlags(fs, args, streams, usageLine("claude-code databricks export [--out FILE] [--config <path>]"))
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintf(streams.Err, "claude-code databricks export: unexpected arguments %q\n", pos)
		return ExitUsage
	}
	env, err := openDbxEnv(ctx, *vaultPath, false)
	if err != nil {
		return failRuntime(streams, "databricks export", err)
	}
	defer env.close()
	infos, err := dbx.ProfilesWith(*cfgPath, env.reg)
	if err != nil {
		return failRuntime(streams, "databricks export", err)
	}
	text := dbx.ExportConfig(infos)
	if *out == "" {
		_, _ = io.WriteString(streams.Out, text)
		return ExitOK
	}
	if err := os.WriteFile(*out, []byte(text), 0o600); err != nil {
		return failRuntime(streams, "databricks export", err)
	}
	fmt.Fprintf(streams.Out, "wrote %d profiles to %s\n", len(infos), *out)
	return ExitOK
}

func runDbxImport(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("databricks import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	apply := fs.Bool("apply", false, "write the profiles (default: print the plan)")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code databricks import <file> [--apply] [--format text|json]"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code databricks import: want exactly one config file argument")
		return ExitUsage
	}
	if *format != "text" && *format != "json" {
		fmt.Fprintf(streams.Err, "claude-code databricks import: invalid --format %q (want text|json)\n", *format)
		return ExitUsage
	}
	if _, err := os.Stat(pos[0]); err != nil {
		return failRuntime(streams, "databricks import", err)
	}
	cfg, err := auth.LoadDatabricksConfig(pos[0])
	if err != nil {
		return failRuntime(streams, "databricks import", err)
	}
	env, err := openDbxEnv(ctx, *vaultPath, *apply)
	if err != nil {
		return failRuntime(streams, "databricks import", err)
	}
	defer env.close()
	items := dbx.PlanImport(cfg, env.reg)
	if *apply {
		if err := applyDbxImport(env, items); err != nil {
			return failRuntime(streams, "databricks import", err)
		}
	}
	return renderDbxImport(streams, items, *apply, *format)
}

func applyDbxImport(env dbxEnv, items []dbx.ImportItem) error {
	overlay, _, err := env.store.GetOverlay(registry.OverlayName)
	if err != nil {
		return fmt.Errorf("read providers overlay: %w", err)
	}
	base, _ := env.reg.Provider(route.ProviderDatabricks)
	doc, err := dbx.MergeImport(overlay, base, items)
	if err != nil {
		return err
	}
	return env.store.SetOverlay(registry.OverlayName, doc)
}

func renderDbxImport(streams IO, items []dbx.ImportItem, applied bool, format string) int {
	if format == "json" {
		return writeJSONExit(streams, map[string]any{"schema": 1, "applied": applied, "items": nonNilSlice(items)})
	}
	added := 0
	for _, it := range items {
		if it.Action == dbx.ActionAdd {
			added++
		}
		note := ""
		if it.Reason != "" {
			note = "  (" + it.Reason + ")"
		}
		fmt.Fprintf(streams.Out, "%-7s %s  %s  %s%s\n", it.Action, it.Name, dbxOrDash(it.Host),
			dbxOrDash(string(it.Auth)), note)
	}
	switch {
	case applied:
		fmt.Fprintf(streams.Out, "added %d of %d sections\n", added, len(items))
	default:
		fmt.Fprintf(streams.Out, "would add %d of %d sections; rerun with --apply to write\n", added, len(items))
	}
	return ExitOK
}
