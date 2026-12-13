package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

func runRemoteSync(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("remote sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	statusOnly := fs.Bool("status", false, "inspect hosts without pulling or installing")
	noPull := fs.Bool("no-pull", false, "skip git pull --ff-only on hosts")
	noInstall := fs.Bool("no-install", false, "skip make install on hosts")
	checkDBX := fs.Bool("check", false, "run databricks check --no-discover --no-import on each host")
	timeout := fs.Duration("timeout", 0, "ssh connect timeout (default 5s)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, remoteSpec().Usage("sync"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "remote sync", nil, *format); code != -1 {
		return code
	}
	c := remote.New(remote.Options{ConnectTimeout: *timeout})
	rep, err := remote.SyncFleet(ctx, c, remote.FleetSyncOptions{
		Hosts: splitCommaHosts(pos), StatusOnly: *statusOnly,
		NoPull: *noPull, NoInstall: *noInstall, CheckDBX: *checkDBX,
	})
	if err != nil {
		return verb.FailRuntime(streams, "remote sync", err)
	}
	return writeFleetSyncReport(streams, *format, rep)
}

func splitCommaHosts(pos []string) []string {
	var out []string
	for _, p := range pos {
		for item := range strings.SplitSeq(p, ",") {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func writeFleetSyncReport(streams verb.IO, format string, rep remote.FleetSyncReport) int {
	if format == "json" {
		if jc := verb.WriteJSONExit(streams, rep); jc != verb.ExitOK {
			return jc
		}
	} else {
		renderFleetSyncText(streams.Out, rep)
	}
	if !rep.Passed {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func renderFleetSyncText(w io.Writer, rep remote.FleetSyncReport) {
	fmt.Fprintf(w, "%-20s %-10s %-10s %-8s %-10s %-15s %s\n",
		"HOST", "HEAD", "PULL", "INSTALL", "PROXY", "DBX", "STATUS")
	for _, h := range rep.Hosts {
		head := h.Head
		if h.Dirty > 0 {
			head = fmt.Sprintf("%s*%d", head, h.Dirty)
		}
		dbx := h.Databricks
		if dbx == "" {
			dbx = "-"
		}
		line := fmt.Sprintf("%-20s %-10s %-10s %-8s %-10s %-15s %s (%dms)",
			h.Host, head, h.Pull, h.Install, h.Proxy, dbx, h.Status, h.DurationMS)
		fmt.Fprintln(w, textx.Truncate(strings.TrimRight(line, " "), 110))
		if h.Detail != "" && h.Status == "failed" {
			fmt.Fprintf(w, "  %s\n", textx.Truncate(strings.ReplaceAll(h.Detail, "\n", " | "), 106))
		}
	}
	for _, s := range rep.Skipped {
		fmt.Fprintf(w, "skipped: %s\n", s)
	}
	if rep.DurationMS > 0 {
		fmt.Fprintf(w, "fleet %s: %d host(s) in %s\n", rep.Mode, len(rep.Hosts), time.Duration(rep.DurationMS)*time.Millisecond)
	}
}
