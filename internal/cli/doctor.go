package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/ops/remote"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/proxy/daemon"
)

const (
	// hookBinaryLimit is the harness-hook size budget (27 MiB).
	hookBinaryLimit = 27 << 20
	// doctorSSHTimeout is the ssh connect timeout of the tailnet probe; a probe is bounded by twice this.
	doctorSSHTimeout = 2 * time.Second
	maskProbeTimeout = time.Second
)

// NewDoctorVerb returns the top-level "doctor" verb: read-only health checks that report and never fix.
func NewDoctorVerb() Verb {
	return Verb{
		Name:    "doctor",
		Summary: "run read-only health checks (paths, vault, proxy, mask, remote)",
		Run:     runDoctor,
	}
}

func printDoctorUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code doctor [<check|group>...] [--timeout 5s] [--format text|json]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  With no argument every check runs; a name or group runs only those")
	fmt.Fprintln(w, "  (for example: doctor mask, doctor paths vault, doctor network).")
	fmt.Fprintln(w, "  'doctor list' prints the check names and groups.")
}

func runDoctor(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeout := fs.Duration("timeout", 5*time.Second, "time limit of each check")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printDoctorUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "doctor", nil, *format); code != -1 {
		return code
	}
	checks := doctorChecks(ctx)
	if len(pos) == 1 && pos[0] == "list" {
		return listDoctorChecks(streams, checks, *format)
	}
	selected, unknown := selectChecks(checks, pos)
	if len(unknown) > 0 {
		fmt.Fprintf(streams.Err, "claude-code doctor: unknown check or group %q (see 'claude-code doctor list')\n", unknown)
		return ExitUsage
	}
	report := doctor.Run(ctx, selected, *timeout)
	exit := ExitOK
	if report.Totals[doctor.StatusFail] > 0 {
		exit = ExitRuntime
	}
	if *format == "json" {
		if jsonCode := writeJSONExit(streams, report); jsonCode != ExitOK {
			return jsonCode
		}
		return exit
	}
	formatDoctorText(streams.Out, report)
	return exit
}

// doctorChecks is doctor.Default plus the checks that live above the ops layer's reach: mask and remote.
func doctorChecks(ctx context.Context) []doctor.Check {
	opts := doctor.Options{
		ConfigDir: paths.ConfigDir(),
		StateDir:  paths.StateDir(),
		Binaries:  installedBinaries(),
	}
	if cwd, err := os.Getwd(); err == nil {
		if repo, err := paths.RepoRoot(cwd); err == nil {
			opts.RepoRoot = repo
		}
	}
	if store, err := openVaultStore(ctx, ""); err == nil {
		opts.VaultEnv, _ = store.AllEnv()
		_ = store.Close()
	}
	// ProxyURL stays empty: doctor.Proxy asks /health, the daemon answers /healthz, so checkDaemon reports it.
	return append(doctor.Default(opts),
		doctor.NewCheck("daemon", "proxy", checkDaemon),
		doctor.NewCheck("mask", "proxy", checkMask),
		doctor.NewCheck("remote", "network", checkRemote),
	)
}

// installedBinaries lists the three binaries under their installed names; only .hookd has a size budget.
func installedBinaries() []doctor.Binary {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	dir := filepath.Dir(exe)
	return []doctor.Binary{
		{Path: filepath.Join(dir, "claude-code")},
		{Path: filepath.Join(dir, ".hookd"), MaxBytes: hookBinaryLimit},
		{Path: filepath.Join(dir, ".rtkwrap")},
	}
}

func listDoctorChecks(streams IO, checks []doctor.Check, format string) int {
	type row struct {
		Name  string `json:"name"`
		Group string `json:"group"`
	}
	rows := make([]row, 0, len(checks))
	for _, c := range checks {
		rows = append(rows, row{Name: c.Name(), Group: c.Group()})
	}
	if format == "json" {
		return writeJSONExit(streams, rows)
	}
	for _, r := range rows {
		fmt.Fprintf(streams.Out, "%-14s %s\n", r.Name, r.Group)
	}
	return ExitOK
}

// selectChecks keeps checks whose name or group was asked for; no names keeps all.
func selectChecks(checks []doctor.Check, names []string) (selected []doctor.Check, unknown []string) {
	if len(names) == 0 {
		return checks, nil
	}
	matched := map[string]bool{}
	for _, c := range checks {
		byName, byGroup := slices.Contains(names, c.Name()), slices.Contains(names, c.Group())
		if byName || byGroup {
			selected = append(selected, c)
		}
		matched[c.Name()], matched[c.Group()] = true, true
	}
	for _, n := range names {
		if !matched[n] {
			unknown = append(unknown, n)
		}
	}
	return selected, unknown
}

// checkDaemon reports the recorded proxy daemon: its process and its /healthz answer.
func checkDaemon(ctx context.Context) []doctor.Finding {
	life := &daemon.Lifecycle{StateDir: paths.StateDir()}
	st, err := life.Status(ctx)
	f := doctor.Finding{Status: doctor.StatusOK, Summary: strings.TrimPrefix(formatProxyStatus(st), "proxy: ")}
	switch {
	case err != nil:
		f = doctor.Finding{Status: doctor.StatusFail, Summary: "proxy state unreadable", Detail: err.Error()}
	case !st.Healthy:
		f.Status, f.FixCommand = doctor.StatusWarn, "claude-code gateway proxy --restart"
	}
	return []doctor.Finding{f}
}

// checkMask verifies the built-in scrubber and, when the proxy serves it, the mask.sock round trip.
func checkMask(ctx context.Context) []doctor.Finding {
	sample := "token ghp_" + strings.Repeat("a1B2", 9) // shaped like a GitHub token, built here so no literal exists
	out := make([]doctor.Finding, 0, 2)
	local := redact.NewScrubber().MatchCount(sample)
	builtin := doctor.Finding{Status: doctor.StatusOK, Summary: "built-in scrubber masks a token-shaped sample"}
	if local == 0 {
		builtin = doctor.Finding{Status: doctor.StatusFail, Summary: "built-in scrubber left a token-shaped sample unmasked"}
	}
	out = append(out, builtin)
	sock := maskSockPath()
	if _, err := os.Stat(sock); err != nil {
		return append(out, doctor.Finding{
			Status: doctor.StatusWarn, Summary: "mask.sock is absent; hooks fall back to built-in patterns",
			Detail: sock, FixCommand: "claude-code gateway proxy --restart",
		})
	}
	client := redact.NewMaskClient(sock, maskProbeTimeout)
	defer client.CloseIdleConnections()
	res, err := client.Mask(ctx, sample)
	f := doctor.Finding{Status: doctor.StatusOK, Summary: "mask.sock masks a token-shaped sample", Detail: sock}
	switch {
	case err != nil:
		f = doctor.Finding{Status: doctor.StatusFail, Summary: "mask.sock did not answer", Detail: err.Error()}
	case res.Masked == 0:
		f = doctor.Finding{Status: doctor.StatusWarn, Summary: "mask.sock answered but masked nothing", Detail: sock}
	}
	if f.Status != doctor.StatusOK {
		f.FixCommand = "claude-code gateway proxy --restart"
	}
	return append(out, f)
}

// checkRemote probes ssh on every online tailnet peer; no tailscale is a skip, never a fail.
func checkRemote(ctx context.Context) []doctor.Finding {
	client := remote.New(remote.Options{ConnectTimeout: doctorSSHTimeout})
	machines, err := client.Machines(ctx)
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusSkip, Summary: "tailnet machines unavailable", Detail: err.Error()}}
	}
	targets, _ := probeTargets(machines, nil)
	if len(targets) == 0 {
		return []doctor.Finding{{Status: doctor.StatusOK, Summary: "no online tailnet peer to probe"}}
	}
	results := probeMachines(ctx, client, targets)
	out := make([]doctor.Finding, 0, len(results))
	for _, r := range results {
		f := doctor.Finding{Status: doctor.StatusOK,
			Summary: fmt.Sprintf("ssh %s answered in %dms", r.Machine, r.Elapsed.Milliseconds())}
		if !r.OK {
			f = doctor.Finding{Status: doctor.StatusWarn, Summary: "ssh " + r.Machine + " did not answer", Detail: r.Reason,
				FixCommand: "claude-code remote probe " + r.Machine}
		}
		out = append(out, f)
	}
	return out
}

func formatDoctorText(w io.Writer, report doctor.Report) {
	for _, f := range report.Findings {
		fmt.Fprintln(w, truncate80(fmt.Sprintf("%-4s %-11s %s", f.Status, f.Check, f.Summary), 80))
		if f.Detail != "" {
			writeLine(w, textx.WrapIndent(f.Detail, 80, 17))
		}
		if f.FixCommand != "" {
			fmt.Fprintln(w, truncate80(strings.Repeat(" ", 17)+"fix: "+f.FixCommand, 80))
		}
	}
	t := report.Totals
	fmt.Fprintf(w, "ok: %d  warn: %d  fail: %d  skip: %d  (%d checks, %s)\n",
		t[doctor.StatusOK], t[doctor.StatusWarn], t[doctor.StatusFail], t[doctor.StatusSkip],
		len(report.Runs), report.Elapsed.Round(time.Millisecond))
}
