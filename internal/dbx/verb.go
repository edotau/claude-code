package dbx

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	provdbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/browser"
	"github.com/edotau/claude-code/internal/verb"
)

// NewVerb returns the top-level "databricks" verb for profile listing, checks and sign-in.
func NewVerb() verb.Verb {
	return verb.Verb{
		Name:    "databricks",
		Summary: "list, check and sign in to Databricks workspace profiles",
		Run:     runDatabricks,
	}
}

var valueFlags = []string{
	"profile", "p", "format", "port", "vault", "config", "remote", "out", "auth", "native", "host",
	"file", "warehouse", "param", "limit", "dep", "name", "workspace-path", "lang",
	"idempotency-key", "retries", "override", "tail", "retry", "node",
}

func runDatabricks(ctx context.Context, args []string, streams verb.IO) int {
	spec := verbSpec()
	// A first word that is no subcommand is the model of a launch: `databricks claude-opus-5-5`.
	sub, _, help := verb.ExtractSubcommand(args, valueFlags)
	if _, known := spec.Find(sub); sub != "" && sub != "help" && !help && !known {
		return runLaunch(ctx, args, streams)
	}
	return verb.Dispatch(ctx, args, streams, spec)
}

func verbSpec() verb.Spec {
	return verb.Spec{
		Name:       "databricks",
		Synopsis:   []string{"[MODEL] [flags] [-- claude args]", "<subcommand> [flags]", "<subcommand> -h"},
		ValueFlags: valueFlags,
		Commands: []verb.Command{
			{Name: "api", Group: "WORKSPACE", Args: "/api/<path>", Summary: "GET a workspace /api/ path as JSON", Run: runDbxAPI},
			{Name: "sql", Group: "WORKSPACE", Args: "[<query>]", Summary: "run SQL on a warehouse via Statement Execution", Run: runDbxSQL},
			{Name: "air", Group: "COMPUTE", Args: "<mode flag>", Summary: "submit, watch, cancel and pull AI Runtime GPU runs", Run: runDbxAir},
			{Name: "run", Group: "COMPUTE", Args: "<file.py|file.sql>", Summary: "run a script once on serverless compute", Run: runDbxRun},
			{Name: "check", Group: "AUTH", Summary: "auto-import config, probe credentials/listings, and verify models", Run: runDbxCheck},
			{Name: "credential", Group: "AUTH", Summary: "mint a Bearer JSON credential for a workspace host or profile", Run: runDbxCredential},
			{Name: "env", Group: "AUTH", Summary: "resolve or exec with in-memory DATABRICKS_HOST and DATABRICKS_TOKEN", Run: runDbxEnv},
			{Name: "login", Group: "AUTH", Summary: "sign in workspaces with M2M; --user requests U2M OAuth", Run: runDbxLogin},
			{Name: "open-url", Group: "AUTH", Args: "<url>", Summary: "open an https sign-in URL in this machine's browser", Run: runDbxOpenURL},
			{Name: "token", Group: "AUTH", Summary: "fetch a token, print its fingerprint and expiry", Run: runDbxToken},
			{Name: "export", Group: "PROFILES", Summary: "write known profiles as .databrickscfg text", Run: runDbxExport},
			{Name: "import", Group: "PROFILES", Args: "[<file>]", Summary: "group and seal ~/.databrickscfg into 3 workspace profiles", Run: runDbxImport},
			{Name: "profiles", Group: "PROFILES", Summary: "list profiles from ~/.databrickscfg and the registry", Run: runDbxProfiles},
		},
		Flags:    gateway.LaunchFlagRows(route.AgentClaude, true),
		Notes:    []string{"Bare, or with a MODEL, starts Claude Code on a Databricks profile."},
		Fallback: runLaunch,
	}
}

// runLaunch starts Claude Code on a Databricks profile; the help page is this verb's own.
func runLaunch(ctx context.Context, args []string, streams verb.IO) int {
	return gateway.RunDatabricksLaunch(ctx, args, streams, verbSpec().Help)
}

// Env is the vault (nil when unavailable and optional) and provider registry a subcommand needs.
type Env struct {
	Store     *vault.Store
	Reg       *registry.Registry
	VaultPath string
	writable  bool
}

// OpenEnv opens the vault (read-write only when needWrite, else read-only) and loads the provider registry.
func OpenEnv(ctx context.Context, vaultPath string, needWrite bool) (Env, error) {
	open := gateway.OpenVaultReadOnly
	if needWrite {
		open = gateway.OpenVaultStore
	}
	store, err := open(ctx, vaultPath)
	if err != nil {
		if needWrite {
			return Env{}, fmt.Errorf("open vault: %w", err)
		}
		store = nil
	}
	reg, err := gateway.LoadProviderRegistry(store)
	if err != nil {
		if store != nil {
			_ = store.Close()
		}
		return Env{}, err
	}
	return Env{Store: store, Reg: reg, VaultPath: vaultPath, writable: needWrite && store != nil}, nil
}

// loadRegistryAndAcquirer reads the registry and drops the vault lock before any network or browser wait begins.
func loadRegistryAndAcquirer(ctx context.Context, vaultPath string, needWrite bool) (*registry.Registry, *auth.Acquirer, error) {
	env, err := OpenEnv(ctx, vaultPath, needWrite)
	if err != nil {
		return nil, nil, err
	}
	reg := env.Reg
	env.Close()
	return reg, gateway.NewVaultAcquirer(vaultPath), nil
}

// Close releases the vault handle, if any.
func (e Env) Close() {
	if e.Store != nil {
		_ = e.Store.Close()
	}
}

func servedCache() *inventory.ServedCache {
	return inventory.NewServedCache(filepath.Join(paths.StateDir(), "providers", "served-cache.json"), 0)
}

func runDbxProfiles(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks profiles", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfgPath := fs.String("config", "", "Databricks config path (default ~/.databrickscfg)")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks profiles [--config <path>] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "databricks profiles", pos, *format); code != -1 {
		return code
	}
	env, err := OpenEnv(ctx, *vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks profiles", err)
	}
	defer env.Close()
	infos, err := provdbx.ProfilesWith(*cfgPath, env.Reg)
	if err != nil {
		return verb.FailRuntime(streams, "databricks profiles", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"schema": 1, "profiles": verb.NonNilSlice(infos)})
	}
	verb.WriteLine(streams.Out, FormatProfiles(infos, ansi.ThemeFor(streams.Out)))
	return verb.ExitOK
}

// FormatProfiles renders profile rows as a table; an empty list is a one-line hint.
func FormatProfiles(infos []provdbx.ProfileInfo, theme ansi.Theme) string {
	if len(infos) == 0 {
		return "no Databricks profiles (add one to ~/.databrickscfg)"
	}
	rows := make([][]string, 0, len(infos))
	for _, p := range infos {
		state := theme.OK("on")
		if p.Disabled {
			state = theme.Dim("off")
		}
		rows = append(rows, []string{
			p.Name, OrDash(p.Host), OrDash(p.AuthSummary()), OrDash(string(p.Billing)),
			dbxProfileSource(p), state,
		})
	}
	tbl := ansi.Table{
		Columns:  []string{"PROFILE", "HOST", "AUTH", "BILLING", "SOURCE", "STATE"},
		Rows:     rows,
		MaxWidth: 80,
		Keep:     []int{0},
		Theme:    theme,
	}
	return tbl.Render()
}

func dbxProfileSource(p provdbx.ProfileInfo) string {
	switch {
	case p.InConfig && p.InRegistry:
		return "both"
	case p.InRegistry:
		return "registry"
	}
	return "config"
}

// OrDash trims a URL scheme and stands "-" in for an empty cell.
func OrDash(s string) string {
	s = strings.TrimSpace(strings.TrimPrefix(s, "https://"))
	if s == "" {
		return "-"
	}
	return s
}

// ExecCheck checks every workspace (or one profile) with a fresh Acquirer over env's vault.
func ExecCheck(ctx context.Context, env Env, profile string) ([]provdbx.ProfileCheck, error) {
	return ExecCheckWith(ctx, env, profile, nil, provdbx.CheckOptions{})
}

// ExecCheckWith checks through acq when non-nil, so a following discovery reuses its in-memory tokens.
// A one-profile check retries a cooling-down OAuth hold only when opts asks for it or forces a refresh.
func ExecCheckWith(
	ctx context.Context, env Env, profile string, acq *auth.Acquirer, opts provdbx.CheckOptions,
) ([]provdbx.ProfileCheck, error) {
	if acq == nil {
		if env.writable && env.Store != nil {
			acq = auth.NewAcquirer(env.Store, nil)
		} else {
			acq = gateway.NewVaultAcquirer(env.VaultPath)
		}
	}
	cache := servedCache()
	if profile == "" {
		return provdbx.CheckAllWith(ctx, env.Reg, acq, cache, opts)
	}
	prov, prof, err := provdbx.ResolveProfile(env.Reg, route.ProfileID(profile))
	if err != nil {
		return nil, err
	}
	opts.CooldownRetry = opts.CooldownRetry || opts.ForceRefresh
	return []provdbx.ProfileCheck{provdbx.CheckProfileWith(ctx, prov, prof, acq, cache, opts)}, nil
}

func runDbxLogin(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks login", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts provdbx.LoginOpts
	fs.StringVar(&opts.Profile, "profile", "", "profile to sign in (omit to sign in all workspaces)")
	fs.StringVar(&opts.Profile, "p", "", "shorthand for --profile")
	fs.BoolVar(&opts.User, "user", false, "force the user OAuth (PKCE) flow")
	fs.BoolVar(&opts.NoBrowser, "no-browser", false, "print the sign-in URL instead of opening a browser")
	fs.IntVar(&opts.Port, "port", 0, "local OAuth redirect port")
	paste := fs.Bool("paste", false, "also accept the redirected URL or code pasted on stdin")
	remote := fs.String("remote", "", "open the sign-in URL in this ssh host's browser (default: REMOTE_HOST)")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks login [--profile P] [--user] [--port N] [--format text|json]\n"+
			"       [--no-browser | --paste | --remote HOST]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "databricks login", pos, *format); code != -1 {
		return code
	}
	if opts.Port < 0 || opts.Port > 65535 {
		fmt.Fprintf(streams.Err, "claude-code databricks login: invalid --port %d\n", opts.Port)
		return verb.ExitUsage
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	closeOpener := configureDbxLoginOpener(ctx, &opts, *paste, *remote, *vaultPath, streams)
	defer closeOpener()
	reg, acq, err := loadRegistryAndAcquirer(ctx, *vaultPath, true)
	if err != nil {
		return verb.FailRuntime(streams, "databricks login", err)
	}
	clearProgress := attachDbxLoginProgress(&opts, *format, streams.Err)
	started := time.Now()
	results, err := provdbx.LoginAll(ctx, reg, acq, opts)
	clearProgress()
	if err != nil && len(results) == 0 {
		return verb.FailRuntime(streams, "databricks login", err)
	}
	code = renderDbxLoginResults(streams, results, time.Since(started), *format)
	if err != nil {
		return verb.ExitRuntime
	}
	return code
}

func renderDbxLoginResults(streams verb.IO, results []provdbx.LoginResult, elapsed time.Duration, format string) int {
	if format == "json" {
		data, err := provdbx.FormatLoginResultsJSON(results)
		if err != nil {
			return verb.FailRuntime(streams, "databricks login", err)
		}
		_, _ = streams.Out.Write(data)
		return verb.ExitOK
	}
	verb.WriteLine(streams.Out, provdbx.FormatLoginReportWithTheme(results, elapsed, ansi.ThemeFor(streams.Out)))
	return verb.ExitOK
}

// attachDbxLoginProgress paints an in-place progress line on TTY stderr (or milestone notes on non-TTY stderr).
func attachDbxLoginProgress(opts *provdbx.LoginOpts, format string, errW io.Writer) func() {
	if format == "json" || errW == nil {
		return func() {}
	}
	tty := ansi.IsTTY(errW)
	theme := ansi.ThemeFor(errW)
	okCount, failCount, dirty := 0, 0, false
	clearLine := func() {
		if tty && dirty {
			_, _ = io.WriteString(errW, "\r\033[K")
			dirty = false
		}
	}
	prevOpen := opts.OpenURL
	if prevOpen != nil {
		opts.OpenURL = func(authURL string) error {
			clearLine()
			return prevOpen(authURL)
		}
	}
	opts.OnProgress = func(p provdbx.LoginProgress) {
		switch p.Stage {
		case "ok":
			okCount++
		case "failed":
			failCount++
			if !tty {
				fmt.Fprintf(errW, "[%d/%d] %s: failed\n", p.Index, p.Total, p.Profile)
			}
		case "start", "browser":
			writeLoginStepProgress(errW, theme, tty, &dirty, p, okCount, failCount)
		}
	}
	return clearLine
}

func writeLoginStepProgress(
	errW io.Writer, theme ansi.Theme, tty bool, dirty *bool, p provdbx.LoginProgress, okCount, failCount int,
) {
	note := fmt.Sprintf("signing in [%d/%d] %s", p.Index, p.Total, p.Profile)
	if p.Stage == "browser" {
		note += " (waiting for browser)"
	}
	if tty {
		line := theme.Dim(note + "...")
		if okCount > 0 || failCount > 0 {
			counts := theme.Dim(fmt.Sprintf(" · %d ok", okCount))
			if failCount > 0 {
				counts += theme.Dim(", ") + theme.Err(fmt.Sprintf("%d failed", failCount))
			}
			line = theme.Dim(note) + counts + theme.Dim("...")
		}
		_, _ = io.WriteString(errW, "\r\033[K"+line)
		*dirty = true
		return
	}
	if p.Index == 1 && p.Stage == "start" && p.Total > 1 {
		fmt.Fprintf(errW, "signing in %d workspaces...\n", p.Total)
	} else if p.Stage == "browser" {
		fmt.Fprintf(errW, "%s...\n", note)
	}
}

// runDbxOpenURL opens an https sign-in URL in this machine's browser; it is what login --remote runs on the host.
func runDbxOpenURL(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks open-url", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, code := verb.ParseFlags(fs, args, streams,
		verb.UsageLine("claude-code databricks open-url <https-url>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code databricks open-url: want exactly one https URL")
		return verb.ExitUsage
	}
	if !strings.HasPrefix(strings.ToLower(pos[0]), "https://") {
		return verb.FailRuntime(streams, "databricks open-url", errors.New("only https:// URLs are opened"))
	}
	if err := browser.OpenURL(ctx, pos[0], ""); err != nil {
		return verb.FailRuntime(streams, "databricks open-url", err)
	}
	return verb.ExitOK
}

// dbxLoginPort is the callback port the browser will be sent to: the flag, else the vendor client's fixed port.
func dbxLoginPort(flagPort int) int {
	if flagPort > 0 {
		return flagPort
	}
	return auth.DatabricksCLIPort
}

// dbxExitAuth is the api verb's exit code for a 401 or 403 answer.
const dbxExitAuth = 3

func runDbxAPI(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks api", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var profile string
	fs.StringVar(&profile, "profile", "", "Databricks workspace profile (uses default when omitted)")
	fs.StringVar(&profile, "p", "", "shorthand for --profile")
	vaultPath := fs.String("vault", "", "vault database path")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code databricks api /api/<path> [-p|--profile P]"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code databricks api: want exactly one /api/<path> argument")
		return verb.ExitUsage
	}
	if err := provdbx.ValidateAPIPath(pos[0]); err != nil {
		fmt.Fprintf(streams.Err, "claude-code databricks api: %v\n", err)
		return verb.ExitUsage
	}
	reg, acq, err := loadRegistryAndAcquirer(ctx, *vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks api", err)
	}
	res, err := provdbx.APIGet(ctx, reg, acq, profile, pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "databricks api", err)
	}
	if res.Status >= http.StatusOK && res.Status < http.StatusMultipleChoices {
		_, _ = streams.Out.Write(res.Body)
		return verb.ExitOK
	}
	fmt.Fprintf(streams.Err, "claude-code databricks api: HTTP %d\n", res.Status)
	if res.Status == http.StatusUnauthorized || res.Status == http.StatusForbidden {
		return dbxExitAuth
	}
	return verb.ExitRuntime
}

func runDbxToken(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks token", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var profile string
	fs.StringVar(&profile, "profile", "", "Databricks workspace profile (uses default when omitted)")
	fs.StringVar(&profile, "p", "", "shorthand for --profile")
	kind := fs.String("auth", "", "credential kind: oauth|m2m|pat (default: the profile's own)")
	doCopy := fs.Bool("copy", false, "put the token on the clipboard")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks token [-p|--profile P] [--auth oauth|m2m|pat] [--copy] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "databricks token", pos, *format); code != -1 {
		return code
	}
	reg, acq, err := loadRegistryAndAcquirer(ctx, *vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks token", err)
	}
	rep, value, err := provdbx.FetchToken(ctx, reg, acq, profile, reach.AuthKind(*kind))
	if err != nil {
		return verb.FailRuntime(streams, "databricks token", err)
	}
	if *doCopy {
		if err := host.Copy(ctx, value); err != nil {
			return verb.FailRuntime(streams, "databricks token", err)
		}
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	theme := ansi.ThemeFor(streams.Out)
	fmt.Fprintf(streams.Out, "profile: %s (%s)  auth: %s  status: %s\n",
		rep.Profile, OrDash(rep.Host), rep.Auth, theme.OK("ok"))
	if !rep.ExpiresAt.IsZero() {
		fmt.Fprintf(streams.Out, "expires: %s\n", theme.Dim(rep.ExpiresAt.Local().Format("2006-01-02 15:04")))
	}
	fmt.Fprintf(streams.Out, "fingerprint: %s  length: %d\n", theme.Dim(rep.Fingerprint), rep.Length)
	if *doCopy {
		fmt.Fprintln(streams.Out, "copied to the clipboard")
	}
	return verb.ExitOK
}

func runDbxExport(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks export", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfgPath := fs.String("config", "", "Databricks config path (default ~/.databrickscfg)")
	out := fs.String("out", "", "write to FILE (0600) instead of stdout")
	vaultPath := fs.String("vault", "", "vault database path")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code databricks export [--out FILE] [--config <path>]"))
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintf(streams.Err, "claude-code databricks export: unexpected arguments %q\n", pos)
		return verb.ExitUsage
	}
	env, err := OpenEnv(ctx, *vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks export", err)
	}
	defer env.Close()
	infos, err := provdbx.ProfilesWith(*cfgPath, env.Reg)
	if err != nil {
		return verb.FailRuntime(streams, "databricks export", err)
	}
	text := provdbx.ExportConfig(infos)
	if *out == "" {
		_, _ = io.WriteString(streams.Out, text)
		return verb.ExitOK
	}
	if err := os.WriteFile(*out, []byte(text), 0o600); err != nil {
		return verb.FailRuntime(streams, "databricks export", err)
	}
	fmt.Fprintf(streams.Out, "wrote %d profiles to %s\n", len(infos), *out)
	return verb.ExitOK
}

func runDbxImport(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	apply := fs.Bool("apply", false, "write the profiles and seal secrets (default: print the plan)")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks import [<file>] [--apply] [--format text|json]"))
	if code != -1 {
		return code
	}
	if len(pos) > 1 {
		fmt.Fprintln(streams.Err, "claude-code databricks import: want at most one config file argument")
		return verb.ExitUsage
	}
	if *format != "text" && *format != "json" {
		fmt.Fprintf(streams.Err, "claude-code databricks import: invalid --format %q (want text|json)\n", *format)
		return verb.ExitUsage
	}
	var cfgPath string
	if len(pos) == 1 {
		cfgPath = pos[0]
	} else {
		var err error
		cfgPath, err = auth.DatabricksConfigPath()
		if err != nil {
			return verb.FailRuntime(streams, "databricks import", err)
		}
	}
	if _, err := os.Stat(cfgPath); err != nil {
		return verb.FailRuntime(streams, "databricks import", err)
	}
	cfg, err := auth.LoadDatabricksConfig(cfgPath)
	if err != nil {
		return verb.FailRuntime(streams, "databricks import", err)
	}
	env, err := OpenEnv(ctx, *vaultPath, *apply)
	if err != nil {
		return verb.FailRuntime(streams, "databricks import", err)
	}
	defer env.Close()
	rep, err := provdbx.ImportAndSeal(ctx, cfg, env.Store, env.Reg, *apply)
	if err != nil {
		return verb.FailRuntime(streams, "databricks import", err)
	}
	return renderDbxImportReport(streams, rep, *format)
}

func renderDbxImportReport(streams verb.IO, rep provdbx.ImportReport, format string) int {
	if format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	for _, ws := range rep.Workspaces {
		cid := ws.ClientID
		if cid == "" {
			cid = "-"
		}
		refs := strings.Join(ws.SecretRefs, ", ")
		if refs == "" {
			refs = "-"
		}
		fmt.Fprintf(streams.Out, "%-7s %-6s  %s  sections=%s  client_id=%s  secrets=[%s]\n",
			ws.Action, ws.Profile, OrDash(ws.Host), strings.Join(ws.Sections, ","), cid, refs)
	}
	for _, sk := range rep.Skipped {
		note := ""
		if sk.Reason != "" {
			note = "  (" + sk.Reason + ")"
		}
		fmt.Fprintf(streams.Out, "%-7s %s  %s%s\n", sk.Action, sk.Name, OrDash(sk.Host), note)
	}
	if len(rep.PurgedSecrets) > 0 {
		verbWord := "would purge"
		if rep.Applied {
			verbWord = "purged"
		}
		fmt.Fprintf(streams.Out, "%s %d duplicate secrets: %s\n", verbWord, len(rep.PurgedSecrets), strings.Join(rep.PurgedSecrets, ", "))
	}
	if rep.Applied {
		fmt.Fprintf(streams.Out, "sealed %d workspace profiles\n", len(rep.Workspaces))
	} else {
		fmt.Fprintf(streams.Out, "would configure %d workspace profiles; rerun with --apply to seal and write\n", len(rep.Workspaces))
	}
	return verb.ExitOK
}
