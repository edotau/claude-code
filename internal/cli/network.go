package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/tools/browser"
	"github.com/edotau/claude-code/internal/tools/toolset"
	"github.com/edotau/claude-code/internal/tools/web"
)

// Search API key names in environment and vault (ordered fallback: Tavily then Brave).
const (
	tavilyKeyName = "TAVILY_API_KEY"
	braveKeyName  = "BRAVE_API_KEY"
)

// NewNetworkVerb returns the top-level "network" verb for web search, page fetch and browsers.
func NewNetworkVerb() Verb {
	return Verb{
		Name:    "network",
		Summary: "web search, research, page fetch and browser open/status",
		Run:     runNetwork,
	}
}

var networkValueFlags = []string{
	"format", "max", "browser", "port", "topic", "depth", "include-domain", "exclude-domain",
	"provider", "fetch-top", "page-bytes",
}

func runNetwork(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "network",
		valueFlags: networkValueFlags,
		subs: map[string]subVerbHandler{
			"websearch": runNetworkSearch,
			"search":    runNetworkSearch,
			"research":  runNetworkResearch,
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
	fmt.Fprintln(w, "  websearch <query> [flags]     search the web (alias: search)")
	fmt.Fprintln(w, "  research <query> [flags]      search + parallel fetch top pages")
	fmt.Fprintln(w, "  fetch <url>                   fetch a page as plain text")
	fmt.Fprintln(w, "  browser open <url> [--browser <path>]  open a URL in a browser")
	fmt.Fprintln(w, "  browser status                list installed browsers")
	fmt.Fprintln(w, "  browser probe [--port N]      check the local DevTools endpoint")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Search flags: [--max N] [--topic general|news] [--depth basic|advanced] [--answer]")
	fmt.Fprintln(w, "              [--include-domain d1,d2] [--exclude-domain d1,d2] [--provider auto|tavily|brave]")
	fmt.Fprintln(w, "Flags: [--format text|json]")
	fmt.Fprintln(w, "Reads "+tavilyKeyName+" and "+braveKeyName+" from the environment, then the vault.")
}

// networkFlags builds a flag set carrying the --format flag every network subcommand shares.
func networkFlags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("network "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs, fs.String("format", "text", "output format (text|json)")
}

// callWebTool invokes any web FunctionTool through a toolset.Registry with retry on transient/429/timeout failures.
func callWebTool(ctx context.Context, tool capability.FunctionTool, args map[string]any) (map[string]any, error) {
	reg := toolset.NewRegistry(toolset.WithMiddleware(toolset.WithRetry(2, 200*time.Millisecond)))
	if err := reg.Register(tool); err != nil {
		return nil, err
	}
	return reg.CallTool(ctx, tool.Name(), args)
}

func failWebError(streams IO, verb string, err error) int {
	if sug := toolset.SuggestionOf(err); sug != "" {
		fmt.Fprintf(streams.Err, "claude-code %s: %v (hint: %s)\n", verb, err, sug)
		return ExitRuntime
	}
	return failRuntime(streams, verb, err)
}

// buildWebSearcher reads Tavily and Brave keys (env first, then one vault open) and builds an ordered Chain.
func buildWebSearcher(ctx context.Context, provider string) (web.Searcher, error) {
	mode := strings.ToLower(strings.TrimSpace(provider))
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" && mode != "tavily" && mode != "brave" {
		return nil, fmt.Errorf("unsupported --provider %q (want auto|tavily|brave)", provider)
	}
	tavilyKey, braveKey := lookupSearchKeys(ctx)
	var list []web.Searcher
	if (mode == "auto" || mode == "tavily") && tavilyKey != "" {
		list = append(list, web.NewClient(tavilyKey))
	}
	if (mode == "auto" || mode == "brave") && braveKey != "" {
		list = append(list, web.NewBraveClient(braveKey))
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("no search API key configured for provider=%s (set %s or %s via 'claude-code vault set')",
			mode, tavilyKeyName, braveKeyName)
	}
	return web.NewChain(list...), nil
}

func lookupSearchKeys(ctx context.Context) (tavily, brave string) {
	tavily = strings.TrimSpace(os.Getenv(tavilyKeyName))
	brave = strings.TrimSpace(os.Getenv(braveKeyName))
	if tavily != "" && brave != "" {
		return tavily, brave
	}
	store, err := openVaultStore(ctx, "")
	if err != nil {
		return tavily, brave
	}
	defer func() { _ = store.Close() }()
	if tavily == "" {
		if v, err := store.GetSecret(ctx, tavilyKeyName); err == nil {
			tavily = strings.TrimSpace(v)
		}
	}
	if brave == "" {
		if v, err := store.GetSecret(ctx, braveKeyName); err == nil {
			brave = strings.TrimSpace(v)
		}
	}
	return tavily, brave
}

func runNetworkSearch(ctx context.Context, args []string, streams IO) int {
	fs, format := networkFlags("websearch")
	maxResults := fs.Int("max", web.DefaultMaxResults, "maximum results")
	topic := fs.String("topic", web.DefaultTopic, "search topic (general|news)")
	depth := fs.String("depth", web.DefaultDepth, "search depth (basic|advanced)")
	includeDom := fs.String("include-domain", "", "comma-separated domains to include")
	excludeDom := fs.String("exclude-domain", "", "comma-separated domains to exclude")
	answer := fs.Bool("answer", false, "request synthesized answer when provider supports it")
	provider := fs.String("provider", "auto", "provider selection (auto|tavily|brave)")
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
	searcher, err := buildWebSearcher(ctx, *provider)
	if err != nil {
		return failRuntime(streams, "network websearch", err)
	}
	req := web.SearchRequest{
		Query: query, MaxResults: *maxResults, Topic: *topic, Depth: *depth,
		IncludeDomains: splitCSV(*includeDom), ExcludeDomains: splitCSV(*excludeDom), IncludeAnswer: *answer,
	}
	resp, err := searcher.Search(ctx, req)
	if err != nil {
		return failWebError(streams, "network websearch", err)
	}
	if *format == "json" {
		resp.Results = nonNilSlice(resp.Results)
		return writeJSONExit(streams, resp)
	}
	printSearchText(streams.Out, resp)
	return ExitOK
}

func runNetworkResearch(ctx context.Context, args []string, streams IO) int {
	fs, format := networkFlags("research")
	maxResults := fs.Int("max", web.DefaultMaxResults, "maximum search results")
	fetchTop := fs.Int("fetch-top", web.DefaultResearchFetchTop, "number of top URLs to fetch in parallel")
	pageBytes := fs.Int("page-bytes", web.DefaultResearchPageBytes, "max extracted bytes per page")
	topic := fs.String("topic", web.DefaultTopic, "search topic (general|news)")
	depth := fs.String("depth", web.DefaultDepth, "search depth (basic|advanced)")
	includeDom := fs.String("include-domain", "", "comma-separated domains to include")
	excludeDom := fs.String("exclude-domain", "", "comma-separated domains to exclude")
	answer := fs.Bool("answer", true, "request synthesized answer")
	provider := fs.String("provider", "auto", "provider selection (auto|tavily|brave)")
	pos, code := parseFlags(fs, args, streams, printNetworkUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "network research", nil, *format); code != -1 {
		return code
	}
	query := strings.TrimSpace(strings.Join(pos, " "))
	if query == "" || *maxResults <= 0 {
		fmt.Fprintln(streams.Err, "claude-code network research: need a <query> and --max above 0")
		return ExitUsage
	}
	searcher, err := buildWebSearcher(ctx, *provider)
	if err != nil {
		return failRuntime(streams, "network research", err)
	}
	resp, err := web.Research(ctx, searcher, nil, web.ResearchRequest{
		Search: web.SearchRequest{
			Query: query, MaxResults: *maxResults, Topic: *topic, Depth: *depth,
			IncludeDomains: splitCSV(*includeDom), ExcludeDomains: splitCSV(*excludeDom), IncludeAnswer: *answer,
		},
		FetchTop: *fetchTop, MaxPageBytes: *pageBytes,
	})
	if err != nil {
		return failRuntime(streams, "network research", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, resp)
	}
	printResearchText(streams.Out, resp)
	return ExitOK
}

func printResearchText(w io.Writer, resp web.ResearchResponse) {
	if resp.Answer != "" {
		fmt.Fprintf(w, "%s\n\n", resp.Answer)
	}
	for i, item := range resp.Pages {
		fmt.Fprintf(w, "%d. %s\n   %s\n", i+1, oneLine(item.Hit.Title), item.Hit.URL)
		if item.Page != nil && item.Page.Content != "" {
			fmt.Fprintf(w, "   %s\n", truncate80(oneLine(item.Page.Content), 120))
		} else if item.Error != "" {
			fmt.Fprintf(w, "   [fetch error: %s]\n", oneLine(item.Error))
		}
	}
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
