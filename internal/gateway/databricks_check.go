package gateway

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	dbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/verb"
)

const dbxCheckUsage = "claude-code databricks check [-p|--profile P] [--full] [--all] [--no-discover] [--no-import]\n" +
	"       [--stream] [--config <path>] [--format text|json]"

type dbxCheckFlags struct {
	profile    string
	cfgPath    string
	vaultPath  string
	format     string
	full       bool
	all        bool
	noDiscover bool
	noImport   bool
	stream     bool
}

func parseDbxCheckFlags(args []string, streams verb.IO) (dbxCheckFlags, int) {
	fs := flag.NewFlagSet("databricks check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var f dbxCheckFlags
	fs.StringVar(&f.profile, "profile", "", "profile to check (omit to check all workspaces)")
	fs.StringVar(&f.profile, "p", "", "shorthand for --profile")
	fs.StringVar(&f.cfgPath, "config", "", "Databricks config path for auto-import (default ~/.databrickscfg)")
	fs.BoolVar(&f.full, "full", false, "verify all workspace endpoints, not only catalog models")
	fs.BoolVar(&f.all, "all", false, "re-probe every model cell even when reach.db is fresh")
	fs.BoolVar(&f.noDiscover, "no-discover", false, "skip model reachability discovery (check auth and listings only)")
	fs.BoolVar(&f.noImport, "no-import", false, "skip automatic ~/.databrickscfg import and cleanup")
	fs.BoolVar(&f.stream, "stream", false, "stream per-cell discovery progress to stderr")
	fs.StringVar(&f.vaultPath, "vault", "", "vault database path")
	fs.StringVar(&f.format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(dbxCheckUsage))
	if code != -1 {
		return f, code
	}
	if code := verb.CheckTextJSON(streams, "databricks check", pos, f.format); code != -1 {
		return f, code
	}
	return f, -1
}

func withDatabricksConfigEnv(cfgPath string) func() {
	if cfgPath == "" {
		return func() {}
	}
	prev, had := os.LookupEnv("DATABRICKS_CONFIG_FILE")
	_ = os.Setenv("DATABRICKS_CONFIG_FILE", cfgPath)
	return func() {
		if had {
			_ = os.Setenv("DATABRICKS_CONFIG_FILE", prev)
		} else {
			_ = os.Unsetenv("DATABRICKS_CONFIG_FILE")
		}
	}
}

func runDbxCheck(ctx context.Context, args []string, streams verb.IO) int {
	f, code := parseDbxCheckFlags(args, streams)
	if code != -1 {
		return code
	}
	restoreCfg := withDatabricksConfigEnv(f.cfgPath)
	defer restoreCfg()
	env, err := OpenDbxEnv(ctx, f.vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks check", err)
	}
	var importRep dbx.ImportReport
	var imported bool
	if !f.noImport {
		importRep, imported, err = maybeAutoImportDbx(ctx, &env, f.cfgPath, f.vaultPath)
		if err != nil && f.cfgPath != "" {
			env.Close()
			return verb.FailRuntime(streams, "databricks check", err)
		}
		if err != nil {
			fmt.Fprintf(streams.Err, "warning: databricks auto-import skipped: %v\n", err)
		}
	}
	checks, err := ExecDbxCheck(ctx, env, f.profile)
	// Release the exclusive vault lock before discovery opens the vault.
	env.Close()
	if err != nil {
		return verb.FailRuntime(streams, "databricks check", err)
	}
	discRows, discCounts, discRan := runDbxCheckDiscovery(ctx, f, checks, streams.Err)
	return renderDbxCheckOutput(streams, f.format, importRep, imported, checks, discRows, discCounts, discRan)
}

func runDbxCheckDiscovery(
	ctx context.Context, f dbxCheckFlags, checks []dbx.ProfileCheck, errW io.Writer,
) ([]reach.Check, map[string]*callCounts, bool) {
	if f.noDiscover {
		return nil, nil, false
	}
	allowed := healthyDbxPrincipals(checks)
	if len(allowed) == 0 {
		return nil, nil, false
	}
	mode := discoverSubset
	if f.full {
		mode = discoverFull
	}
	opt := discoverOpts{
		mode: mode, all: f.all, vaultPath: f.vaultPath, allowedPrincipals: allowed,
	}
	if verb.StreamEnabled(f.stream) {
		opt.progress = errW
	}
	rows, counts, err := discoverTargetRows(
		ctx, errW, route.ProviderDatabricks, route.ProfileID(f.profile), discoverAll, opt,
	)
	if err != nil {
		fmt.Fprintf(errW, "warning: model discovery skipped: %v\n", err)
		return nil, nil, false
	}
	return rows, counts, true
}

func maybeAutoImportDbx(
	ctx context.Context, env *DbxEnv, explicitCfgPath, vaultPath string,
) (dbx.ImportReport, bool, error) {
	if env == nil || env.Store == nil {
		return dbx.ImportReport{}, false, nil
	}
	cfgPath := explicitCfgPath
	if cfgPath == "" {
		var err error
		cfgPath, err = auth.DatabricksConfigPath()
		if err != nil {
			return dbx.ImportReport{}, false, nil
		}
	}
	if _, err := os.Stat(cfgPath); err != nil {
		if explicitCfgPath != "" {
			return dbx.ImportReport{}, false, err
		}
		return dbx.ImportReport{}, false, nil
	}
	cfg, err := auth.LoadDatabricksConfig(cfgPath)
	if err != nil {
		return dbx.ImportReport{}, false, err
	}
	preview, err := dbx.ImportAndSeal(ctx, cfg, env.Store, env.Reg, false)
	if err != nil || !needsDbxAutoImport(cfg, preview, env.Store, env.Reg) {
		return preview, false, err
	}
	applied, err := dbx.ImportAndSeal(ctx, cfg, env.Store, env.Reg, true)
	if err != nil {
		return dbx.ImportReport{}, false, err
	}
	resetOverlayCache()
	if reg, regErr := LoadProviderRegistry(env.Store); regErr == nil {
		env.Reg = reg
	}
	if vaultPath == "" {
		_ = os.RemoveAll(filepath.Join(paths.StateDir(), "databricks"))
	}
	return applied, true, nil
}

func needsDbxAutoImport(
	cfg auth.DBXConfig, preview dbx.ImportReport, store *vault.Store, reg *registry.Registry,
) bool {
	if len(preview.Workspaces) == 0 {
		return false
	}
	if reg == nil || len(reg.DatabricksProfiles()) == 0 ||
		len(preview.PurgedProfiles) > 0 || len(preview.PurgedSecrets) > 0 {
		return true
	}
	secrets := map[string]bool{}
	if store != nil {
		if names, err := store.ListSecrets(); err == nil {
			for _, n := range names {
				secrets[n] = true
			}
		}
	}
	for _, ws := range preview.Workspaces {
		if ws.Action == dbx.ActionAdd || workspaceNeedsSync(cfg, ws, reg, secrets) {
			return true
		}
	}
	return false
}

func workspaceNeedsSync(
	cfg auth.DBXConfig, ws dbx.ImportWorkspace, reg *registry.Registry, secrets map[string]bool,
) bool {
	_, existing, ok := reg.Profile(route.ProviderDatabricks, ws.Profile)
	if !ok || dbx.WorkspaceHost(existing, auth.DBXSection{}) != ws.Host {
		return true
	}
	if ws.ClientID != "" {
		if existing.AuthSpec.M2M == nil || strings.TrimSpace(existing.AuthSpec.M2M.ClientID) != ws.ClientID {
			return true
		}
		if configHasSecret(cfg, ws.Sections, true) && missingVaultSecret(ws.Spec.AuthSpec.M2M.ClientSecretRef, secrets) {
			return true
		}
	}
	if ws.Spec.AuthSpec.PAT != nil {
		if existing.AuthSpec.PAT == nil ||
			(configHasSecret(cfg, ws.Sections, false) && missingVaultSecret(ws.Spec.AuthSpec.PAT.SecretRef, secrets)) {
			return true
		}
	}
	return false
}

func configHasSecret(cfg auth.DBXConfig, sections []string, m2m bool) bool {
	for _, name := range sections {
		sec, ok := cfg.Section(name)
		if !ok {
			continue
		}
		if m2m && strings.TrimSpace(sec.ClientSecret) != "" {
			return true
		}
		if !m2m && strings.TrimSpace(sec.Token) != "" {
			return true
		}
	}
	return false
}

func missingVaultSecret(secretRef string, secrets map[string]bool) bool {
	name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(secretRef), "@secret:"))
	return name != "" && !secrets[name]
}

func healthyDbxPrincipals(checks []dbx.ProfileCheck) map[route.ProfileID]map[reach.AuthKind]bool {
	allowed := map[route.ProfileID]map[reach.AuthKind]bool{}
	for _, c := range checks {
		if c.Health != reach.HealthOK ||
			(len(c.Models) == 0 && len(c.GatewayModels) == 0 && c.ReadyEndpoints == 0 && c.GatewayReady == 0) {
			continue
		}
		lanes := allowed[c.Profile]
		if lanes == nil {
			lanes = map[reach.AuthKind]bool{}
			allowed[c.Profile] = lanes
		}
		if c.SP.Health == reach.HealthOK {
			lanes[reach.AuthM2M] = true
		}
		if c.UserOAuth.Health == reach.HealthOK {
			lanes[reach.AuthOAuth] = true
		}
		if c.Account.Auth.Health == reach.HealthOK && c.Account.Auth.Kind != "" {
			lanes[c.Account.Auth.Kind] = true
		}
	}
	return allowed
}

func renderDbxCheckOutput(
	streams verb.IO, format string, importRep dbx.ImportReport, imported bool,
	checks []dbx.ProfileCheck, discRows []reach.Check, discCounts map[string]*callCounts, discRan bool,
) int {
	if format == "json" {
		data, err := dbx.FormatCheckJSON(checks)
		if err != nil {
			return verb.FailRuntime(streams, "databricks check", err)
		}
		_, _ = streams.Out.Write(data)
		return verb.ExitOK
	}
	theme := ansi.ThemeFor(streams.Out)
	if imported {
		verb.WriteLine(streams.Out, theme.Dim(formatAutoImportNote(importRep)))
	}
	verb.WriteLine(streams.Out, dbx.FormatCheckTableWithTheme(checks, theme))
	if discRan {
		renderDbxDiscoverNote(streams.Out, theme, discRows, discCounts)
	}
	return verb.ExitOK
}

func formatAutoImportNote(rep dbx.ImportReport) string {
	names := make([]string, 0, len(rep.Workspaces))
	for _, ws := range rep.Workspaces {
		names = append(names, string(ws.Profile))
	}
	msg := fmt.Sprintf("imported %d workspace profile(s) (%s)", len(rep.Workspaces), strings.Join(names, ", "))
	if len(rep.PurgedProfiles) > 0 {
		msg += fmt.Sprintf("; purged %d legacy profile(s)", len(rep.PurgedProfiles))
	}
	if len(rep.PurgedSecrets) > 0 {
		msg += fmt.Sprintf("; purged %d duplicate secret(s)", len(rep.PurgedSecrets))
	}
	return msg
}

func renderDbxDiscoverNote(w io.Writer, theme ansi.Theme, rows []reach.Check, counts map[string]*callCounts) {
	called, skipped := 0, 0
	for _, c := range counts {
		if c != nil {
			called += c.called
			skipped += c.skipped
		}
	}
	if called > 0 {
		writeDiscoverSummary(w, rows, counts)
		return
	}
	okCount := 0
	for _, r := range rows {
		if r.Status == reach.CheckOK {
			okCount++
		}
	}
	if skipped > 0 || okCount > 0 {
		verb.WriteLine(w, theme.Dim(fmt.Sprintf(
			"models: %d verified cells fresh (%d skipped; pass --all to re-probe, --full for all endpoints)",
			okCount, skipped,
		)))
	}
}
