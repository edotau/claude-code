package gateway

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

// runVaultPush seals named local entries in each --to machine's vault; values travel only on ssh's stdin.
func runVaultPush(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault push", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, toRaw, format string
	fs.StringVar(&dbPath, "path", "", "source vault database path")
	fs.StringVar(&toRaw, "to", "", "comma-separated tailnet machines to seal the entries on")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault push <NAME>... --to <host,host> [--path <db>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	hosts := verb.SplitCSV(toRaw)
	if len(pos) == 0 || len(hosts) == 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code vault push: require <NAME>... and --to <host,host>")
		return verb.ExitUsage
	}
	entries, err := vaultPushEntries(ctx, dbPath, pos)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault push: %v\n", err)
		return verb.ExitRuntime
	}
	rep, err := remote.PushVaultEntries(ctx, remote.New(remote.Options{}), hosts, entries)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault push: %v\n", err)
		return verb.ExitRuntime
	}
	if format == "json" {
		if code := verb.WriteJSONExit(streams, rep); code != verb.ExitOK {
			return code
		}
	} else {
		writeVaultPushText(streams.Out, rep)
	}
	if rep.Failed() > 0 {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

// vaultPushEntries reads each name from the local secrets, else the env bucket, keeping the bucket it came from.
func vaultPushEntries(ctx context.Context, dbPath string, names []string) ([]remote.VaultEntry, error) {
	store, err := OpenVaultReadOnly(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	entries := make([]remote.VaultEntry, 0, len(names))
	for _, name := range names {
		val, err := store.GetSecret(ctx, name)
		if err == nil {
			entries = append(entries, remote.VaultEntry{Name: name, Value: []byte(val)})
			continue
		}
		if !errors.Is(err, vault.ErrNotFound) {
			return nil, err
		}
		env, ok, err := store.GetEnv(name)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%q is in neither the secrets nor the env bucket", name)
		}
		entries = append(entries, remote.VaultEntry{Name: name, Value: []byte(env), Env: true})
	}
	return entries, nil
}

// writeVaultPushText prints one line per machine: the names sealed there, why it was skipped, or its error.
func writeVaultPushText(w io.Writer, rep remote.PushReport) {
	for _, h := range rep.Hosts {
		switch {
		case h.Error != "":
			fmt.Fprintf(w, "%s: error: %s\n", h.Host, h.Error)
		case h.Skipped != "":
			fmt.Fprintf(w, "%s: skipped (%s)\n", h.Host, h.Skipped)
		default:
			fmt.Fprintf(w, "%s: pushed %s\n", h.Host, strings.Join(h.Pushed, ", "))
		}
	}
}

// runVaultPull fetches explicitly named entries from one tailnet machine and seals them locally in the same bucket.
func runVaultPull(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault pull", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, fromHost, format string
	fs.StringVar(&dbPath, "path", "", "destination vault database path")
	fs.StringVar(&fromHost, "from", "", "tailnet machine to fetch the named entries from")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault pull <NAME>... --from <host> [--path <db>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	fromHost = strings.TrimSpace(fromHost)
	if len(pos) == 0 || fromHost == "" || strings.Contains(fromHost, ",") || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code vault pull: require <NAME>... and a single --from <host>")
		return verb.ExitUsage
	}
	res, entries, err := remote.PullVaultEntries(ctx, remote.New(remote.Options{}), fromHost, pos)
	defer wipeVaultEntries(entries)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault pull: %v\n", err)
		return verb.ExitRuntime
	}
	if res.Error == "" && res.Skipped == "" && len(entries) > 0 {
		if saveErr := savePulledVaultEntries(ctx, dbPath, entries); saveErr != nil {
			res.Error = saveErr.Error()
			res.Pulled = nil
		}
	}
	return writeVaultPullOutcome(streams, format, res)
}

func wipeVaultEntries(entries []remote.VaultEntry) {
	for i := range entries {
		clear(entries[i].Value)
	}
}

func savePulledVaultEntries(ctx context.Context, dbPath string, entries []remote.VaultEntry) error {
	for _, e := range entries {
		if !e.Env {
			if err := setVaultSecret(ctx, dbPath, e.Name, string(e.Value)); err != nil {
				return err
			}
			continue
		}
		store, err := OpenVaultStore(ctx, dbPath)
		if err != nil {
			return err
		}
		err = store.SetEnv(e.Name, string(e.Value))
		_ = store.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func writeVaultPullOutcome(streams verb.IO, format string, res remote.PullHostResult) int {
	if format == "json" {
		if code := verb.WriteJSONExit(streams, res); code != verb.ExitOK {
			return code
		}
	} else {
		writeVaultPullText(streams.Out, res)
	}
	if res.Error != "" {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func writeVaultPullText(w io.Writer, res remote.PullHostResult) {
	switch {
	case res.Error != "":
		fmt.Fprintf(w, "%s: error: %s\n", res.Host, res.Error)
	case res.Skipped != "":
		fmt.Fprintf(w, "%s: skipped (%s)\n", res.Host, res.Skipped)
	default:
		fmt.Fprintf(w, "%s: pulled %s\n", res.Host, strings.Join(res.Pulled, ", "))
	}
}
