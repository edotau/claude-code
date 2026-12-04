package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/tools/browser"
	"github.com/edotau/claude-code/internal/tools/web"
)

// tavilyKeyName is both the environment variable and the vault secret that hold the search key.
const tavilyKeyName = "TAVILY_API_KEY"

// NewNetworkVerb returns the top-level "network" verb for web search, page fetch and browsers.
func NewNetworkVerb() Verb {
	return Verb{
		Name:    "network",
		Summary: "web search, page fetch and browser open/status",
		Run:     runNetwork,
	}
}

var networkValueFlags = []string{"format", "max", "browser", "port"}

func runNetwork(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "network",
		valueFlags: networkValueFlags,
		subs: map[string]subVerbHandler{
			"websearch": runNetworkSearch,
			"search":    runNetworkSearch,
			"fetch":     runNetworkFetch,
			"browser":   runNetworkBrowser,
		},
		usage: printNetworkUsage,
	})
}

func printNetworkUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code network <subcommand> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  websearch <query> [--max N]   search the web (alias: search)")
	fmt.Fprintln(w, "  fetch <url>                   fetch a page as plain text")
	fmt.Fprintln(w, "  browser open <url> [--browser <path>]  open a URL in a browser")
	fmt.Fprintln(w, "  browser status                list installed browsers")
	fmt.Fprintln(w, "  browser probe [--port N]      check the local DevTools endpoint")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Flags: [--format text|json]")
	fmt.Fprintln(w, "websearch reads "+tavilyKeyName+" from the environment, then the vault.")
}

// networkFlags builds a flag set carrying the --format flag every network subcommand shares.
func networkFlags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("network "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs, fs.String("format", "text", "output format (text|json)")
}

// tavilyKey prefers the environment so a one-off key never needs a vault write.
func tavilyKey(ctx context.Context) (string, error) {
	if key := strings.TrimSpace(os.Getenv(tavilyKeyName)); key != "" {
		return key, nil
	}
	store, err := openVaultStore(ctx, "")
	if err != nil {
		return "", fmt.Errorf("%s is not set and the vault did not open: %w", tavilyKeyName, err)
	}
	defer func() { _ = store.Close() }()
	key, err := store.GetSecret(ctx, tavilyKeyName)
	if err != nil || strings.TrimSpace(key) == "" {
		return "", fmt.Errorf("%s is not set (run 'claude-code vault set %s')", tavilyKeyName, tavilyKeyName)
	}
	return key, nil
}

func runNetworkSearch(ctx context.Context, args []string, streams IO) int {
	fs, format := networkFlags("websearch")
	maxResults := fs.Int("max", web.DefaultMaxResults, "maximum results")
	pos, code := parseFlags(fs, args, streams, printNetworkUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "network websearch", nil, *format); code != -1 {
		return code
	}
	query := strings.TrimSpace(strings.Join(pos, " "))
	if query == "" || *maxResults <= 0 {
		fmt.Fprintln(streams.Err, "claude-code network websearch: need a <query> and --max above 0")
		return ExitUsage
	}
	key, err := tavilyKey(ctx)
	if err != nil {
		return failRuntime(streams, "network websearch", err)
	}
	resp, err := web.NewClient(key).Search(ctx, web.SearchRequest{Query: query, MaxResults: *maxResults})
	if err != nil {
		return failRuntime(streams, "network websearch", err)
	}
	if *format == "json" {
		resp.Results = nonNilSlice(resp.Results)
		return writeJSONExit(streams, resp)
	}
	printSearchText(streams.Out, resp)
	return ExitOK
}

func printSearchText(w io.Writer, resp web.SearchResponse) {
	if resp.Answer != "" {
		fmt.Fprintf(w, "%s\n\n", resp.Answer)
	}
	if len(resp.Results) == 0 {
		fmt.Fprintln(w, "no results")
	}
	for i, hit := range resp.Results {
		fmt.Fprintf(w, "%d. %s\n   %s\n", i+1, oneLine(hit.Title), hit.URL)
		if snippet := oneLine(hit.Content); snippet != "" {
			fmt.Fprintf(w, "   %s\n", truncate80(snippet, 77))
		}
	}
}

func runNetworkFetch(ctx context.Context, args []string, streams IO) int {
	fs, format := networkFlags("fetch")
	pos, code := parseFlags(fs, args, streams, printNetworkUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "network fetch", nil, *format); code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "Usage: claude-code network fetch <url> [--format text|json]")
		return ExitUsage
	}
	page, err := web.Fetch(ctx, nil, pos[0], 0)
	if err != nil {
		return failRuntime(streams, "network fetch", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, page)
	}
	if page.Title != "" {
		fmt.Fprintf(streams.Out, "%s\n%s\n\n", page.Title, page.URL)
	}
	writeLine(streams.Out, page.Content)
	if page.Truncated {
		fmt.Fprintln(streams.Err, "note: content truncated at the size cap")
	}
	return ExitOK
}

func runNetworkBrowser(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "network browser",
		valueFlags: networkValueFlags,
		subs: map[string]subVerbHandler{
			"open":   runBrowserOpen,
			"status": runBrowserStatus,
			"probe":  runBrowserProbe,
		},
		usage: printNetworkUsage,
	})
}

func runBrowserOpen(ctx context.Context, args []string, streams IO) int {
	fs, format := networkFlags("browser open")
	path := fs.String("browser", "", "browser binary (default: the system browser)")
	pos, code := parseFlags(fs, args, streams, printNetworkUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "network browser open", nil, *format); code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "Usage: claude-code network browser open <url> [--browser <path>]")
		return ExitUsage
	}
	if err := browser.OpenURL(ctx, pos[0], *path); err != nil {
		return failRuntime(streams, "network browser open", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, map[string]string{"opened": pos[0]})
	}
	fmt.Fprintf(streams.Out, "opened %s\n", pos[0])
	return ExitOK
}

func runBrowserStatus(ctx context.Context, args []string, streams IO) int {
	fs, format := networkFlags("browser status")
	pos, code := parseFlags(fs, args, streams, printNetworkUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "network browser status", pos, *format); code != -1 {
		return code
	}
	found := browser.Detect(ctx)
	if *format == "json" {
		return writeJSONExit(streams, nonNilSlice(found))
	}
	if len(found) == 0 {
		fmt.Fprintln(streams.Out, "no browsers found")
		return ExitOK
	}
	fmt.Fprintf(streams.Out, "%-10s %-8s %-5s %s\n", "NAME", "DEFAULT", "CDP", "PATH")
	for _, b := range found {
		cdp := "-"
		if b.CDPPort > 0 {
			cdp = fmt.Sprintf("%t", b.CDPAvailable)
		}
		line := fmt.Sprintf("%-10s %-8t %-5s %s", b.Name, b.Default, cdp, b.Path)
		fmt.Fprintln(streams.Out, truncate80(line, 80))
	}
	return ExitOK
}

func runBrowserProbe(ctx context.Context, args []string, streams IO) int {
	fs, format := networkFlags("browser probe")
	port := fs.Int("port", browser.CDPPortFromEnv(), "DevTools port")
	pos, code := parseFlags(fs, args, streams, printNetworkUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "network browser probe", pos, *format); code != -1 {
		return code
	}
	version, ok := browser.ProbeCDP(ctx, *port)
	if *format == "json" {
		out := map[string]any{"port": *port, "available": ok, "version": version}
		if jsonCode := writeJSONExit(streams, out); jsonCode != ExitOK {
			return jsonCode
		}
	} else if ok {
		fmt.Fprintf(streams.Out, "cdp up on 127.0.0.1:%d %s\n", *port, version.Browser)
	}
	if !ok {
		return failRuntime(streams, "network browser probe",
			fmt.Errorf("no DevTools endpoint on 127.0.0.1:%d", *port))
	}
	return ExitOK
}
