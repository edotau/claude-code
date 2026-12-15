package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/browser"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/toolset"
	"github.com/edotau/claude-code/internal/tools/web"
	"github.com/edotau/claude-code/internal/verb"
)

// Search API key names in environment and vault (ordered fallback: Tavily then Brave).
const (
	tavilyKeyName = "TAVILY_API_KEY"
	braveKeyName  = "BRAVE_API_KEY"
)

// NewNetworkVerb returns the top-level "network" verb for web search, page fetch and browsers.
func NewNetworkVerb() verb.Verb {
	return verb.Verb{
		Name:    "network",
		Summary: "web search, research, page fetch and browser open/status",
		Run:     runNetwork,
	}
}

var networkValueFlags = []string{
	"format", "max", "browser", "port", "topic", "depth", "include-domain", "exclude-domain",
	"provider", "fetch-top", "page-bytes",
}

func runNetwork(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, networkSpec())
}

func networkSpec() verb.Spec {
	return verb.Spec{
		Name:       "network",
		ValueFlags: networkValueFlags,
		Commands: []verb.Command{
			{Name: "browser", Group: "PAGES", Summary: "open a URL, list installed browsers, or probe DevTools", Run: runNetworkBrowser},
			{Name: "fetch", Group: "PAGES", Args: "<url>", Summary: "fetch a page as plain text", Run: runNetworkFetch},
			{Name: "research", Group: "SEARCH", Args: "<query>", Summary: "search, then fetch the top pages in parallel", Run: runNetworkResearch},
			{Name: "websearch", Group: "SEARCH", Args: "<query>", Summary: "search the web; with no query, serve search, fetch and research over MCP", Run: runNetworkSearch},
		},
		Notes: []string{"Reads " + tavilyKeyName + " and " + braveKeyName + " from the environment, then the vault."},
	}
}

// networkFlags builds a flag set carrying the --format flag every network subcommand shares.
func networkFlags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("network "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs, fs.String("format", "text", "output format (text|json)")
}

func failWebError(streams verb.IO, cmd string, err error) int {
	if sug := toolset.SuggestionOf(err); sug != "" {
		fmt.Fprintf(streams.Err, "claude-code %s: %v (hint: %s)\n", cmd, err, sug)
		return verb.ExitRuntime
	}
	return verb.FailRuntime(streams, cmd, err)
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
	store, err := gateway.OpenVaultStore(ctx, "")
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

func runNetworkSearch(ctx context.Context, args []string, streams verb.IO) int {
	fs, format := networkFlags("websearch")
	maxResults := fs.Int("max", web.DefaultMaxResults, "maximum results")
	topic := fs.String("topic", web.DefaultTopic, "search topic (general|news)")
	depth := fs.String("depth", web.DefaultDepth, "search depth (basic|advanced)")
	includeDom := fs.String("include-domain", "", "comma-separated domains to include")
	excludeDom := fs.String("exclude-domain", "", "comma-separated domains to exclude")
	answer := fs.Bool("answer", false, "request synthesized answer when provider supports it")
	provider := fs.String("provider", "auto", "provider selection (auto|tavily|brave)")
	pos, code := verb.ParseFlags(fs, args, streams, networkSpec().Usage("websearch"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "network websearch", nil, *format); code != -1 {
		return code
	}
	query := strings.TrimSpace(strings.Join(pos, " "))
	if query == "" && *maxResults > 0 && pipedInput(streams.In) {
		return serveWebTools(ctx, *provider, streams)
	}
	if query == "" || *maxResults <= 0 {
		fmt.Fprintln(streams.Err, "claude-code network websearch: need a <query> and --max above 0")
		return verb.ExitUsage
	}
	searcher, err := buildWebSearcher(ctx, *provider)
	if err != nil {
		return verb.FailRuntime(streams, "network websearch", err)
	}
	req := web.SearchRequest{
		Query: query, MaxResults: *maxResults, Topic: *topic, Depth: *depth,
		IncludeDomains: verb.SplitCSV(*includeDom), ExcludeDomains: verb.SplitCSV(*excludeDom), IncludeAnswer: *answer,
	}
	resp, err := searcher.Search(ctx, req)
	if err != nil {
		return failWebError(streams, "network websearch", err)
	}
	if *format == "json" {
		resp.Results = verb.NonNilSlice(resp.Results)
		return verb.WriteJSONExit(streams, resp)
	}
	printSearchText(streams.Out, resp)
	return verb.ExitOK
}

// pipedInput reports that another program is on the other end of stdin, as an MCP client is.
func pipedInput(in io.Reader) bool {
	f, ok := in.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0
}

// serveWebTools serves web search, fetch and research over stdio until the client closes it.
func serveWebTools(ctx context.Context, provider string, streams verb.IO) int {
	fmt.Fprintln(streams.Err, "claude-code network websearch: serving MCP on stdin; give a <query> to search once")
	searcher, err := buildWebSearcher(ctx, provider)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code network websearch: %v\n", err)
	}
	s := toolmcp.NewServer("web_search", "1.0.0")
	toolmcp.AddFunctionTools(s, web.NewSearchTool(searcher), web.NewFetchTool(nil), web.NewResearchTool(searcher, nil))
	if err := s.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
		return verb.FailRuntime(streams, "network websearch", err)
	}
	return verb.ExitOK
}

func runNetworkResearch(ctx context.Context, args []string, streams verb.IO) int {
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
	pos, code := verb.ParseFlags(fs, args, streams, networkSpec().Usage("research"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "network research", nil, *format); code != -1 {
		return code
	}
	query := strings.TrimSpace(strings.Join(pos, " "))
	if query == "" || *maxResults <= 0 {
		fmt.Fprintln(streams.Err, "claude-code network research: need a <query> and --max above 0")
		return verb.ExitUsage
	}
	searcher, err := buildWebSearcher(ctx, *provider)
	if err != nil {
		return verb.FailRuntime(streams, "network research", err)
	}
	resp, err := web.Research(ctx, searcher, nil, web.ResearchRequest{
		Search: web.SearchRequest{
			Query: query, MaxResults: *maxResults, Topic: *topic, Depth: *depth,
			IncludeDomains: verb.SplitCSV(*includeDom), ExcludeDomains: verb.SplitCSV(*excludeDom), IncludeAnswer: *answer,
		},
		FetchTop: *fetchTop, MaxPageBytes: *pageBytes,
	})
	if err != nil {
		return verb.FailRuntime(streams, "network research", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, resp)
	}
	printResearchText(streams.Out, resp)
	return verb.ExitOK
}

func printResearchText(w io.Writer, resp web.ResearchResponse) {
	if resp.Answer != "" {
		fmt.Fprintf(w, "%s\n\n", resp.Answer)
	}
	for i, item := range resp.Pages {
		fmt.Fprintf(w, "%d. %s\n   %s\n", i+1, verb.OneLine(item.Hit.Title), item.Hit.URL)
		if item.Page != nil && item.Page.Content != "" {
			fmt.Fprintf(w, "   %s\n", textx.Truncate(verb.OneLine(item.Page.Content), 120))
		} else if item.Error != "" {
			fmt.Fprintf(w, "   [fetch error: %s]\n", verb.OneLine(item.Error))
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
		fmt.Fprintf(w, "%d. %s\n   %s\n", i+1, verb.OneLine(hit.Title), hit.URL)
		if snippet := verb.OneLine(hit.Content); snippet != "" {
			fmt.Fprintf(w, "   %s\n", textx.Truncate(snippet, 77))
		}
	}
}

func runNetworkFetch(ctx context.Context, args []string, streams verb.IO) int {
	fs, format := networkFlags("fetch")
	pos, code := verb.ParseFlags(fs, args, streams, networkSpec().Usage("fetch"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "network fetch", nil, *format); code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "usage: claude-code network fetch <url> [--format text|json]")
		return verb.ExitUsage
	}
	page, err := web.Fetch(ctx, nil, pos[0], 0)
	if err != nil {
		return verb.FailRuntime(streams, "network fetch", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, page)
	}
	if page.Title != "" {
		fmt.Fprintf(streams.Out, "%s\n%s\n\n", page.Title, page.URL)
	}
	verb.WriteLine(streams.Out, page.Content)
	if page.Truncated {
		fmt.Fprintln(streams.Err, "note: content truncated at the size cap")
	}
	return verb.ExitOK
}

func runNetworkBrowser(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, browserSpec())
}

func browserSpec() verb.Spec {
	return verb.Spec{
		Name:       "network browser",
		Modes:      true,
		ValueFlags: networkValueFlags,
		Commands: []verb.Command{
			{Name: "open", Group: "ACTIONS", Args: "<url>", Summary: "open a URL in a browser", Run: runBrowserOpen},
			{Name: "probe", Group: "ACTIONS", Summary: "check the local DevTools endpoint", Run: runBrowserProbe},
			{Name: "status", Group: "ACTIONS", Summary: "list installed browsers; the default", Run: runBrowserStatus},
		},
		Fallback: runBrowserStatus,
	}
}

func runBrowserOpen(ctx context.Context, args []string, streams verb.IO) int {
	fs, format := networkFlags("browser --open")
	path := fs.String("browser", "", "browser binary (default: the system browser)")
	pos, code := verb.ParseFlags(fs, args, streams, browserSpec().Usage("open"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "network browser --open", nil, *format); code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "usage: claude-code network browser --open <url> [--browser <path>]")
		return verb.ExitUsage
	}
	if err := browser.OpenURL(ctx, pos[0], *path); err != nil {
		return verb.FailRuntime(streams, "network browser --open", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, map[string]string{"opened": pos[0]})
	}
	fmt.Fprintf(streams.Out, "opened %s\n", pos[0])
	return verb.ExitOK
}

func runBrowserStatus(ctx context.Context, args []string, streams verb.IO) int {
	fs, format := networkFlags("browser --status")
	pos, code := verb.ParseFlags(fs, args, streams, browserSpec().Usage("status"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "network browser --status", pos, *format); code != -1 {
		return code
	}
	found := browser.Detect(ctx)
	if *format == "json" {
		return verb.WriteJSONExit(streams, verb.NonNilSlice(found))
	}
	if len(found) == 0 {
		fmt.Fprintln(streams.Out, "no browsers found")
		return verb.ExitOK
	}
	fmt.Fprintf(streams.Out, "%-10s %-8s %-5s %s\n", "NAME", "DEFAULT", "CDP", "PATH")
	for _, b := range found {
		cdp := "-"
		if b.CDPPort > 0 {
			cdp = fmt.Sprintf("%t", b.CDPAvailable)
		}
		line := fmt.Sprintf("%-10s %-8t %-5s %s", b.Name, b.Default, cdp, b.Path)
		fmt.Fprintln(streams.Out, textx.Truncate(line, 80))
	}
	return verb.ExitOK
}

func runBrowserProbe(ctx context.Context, args []string, streams verb.IO) int {
	fs, format := networkFlags("browser --probe")
	port := fs.Int("port", browser.CDPPortFromEnv(), "DevTools port")
	pos, code := verb.ParseFlags(fs, args, streams, browserSpec().Usage("probe"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "network browser --probe", pos, *format); code != -1 {
		return code
	}
	version, ok := browser.ProbeCDP(ctx, *port)
	if *format == "json" {
		out := map[string]any{"port": *port, "available": ok, "version": version}
		if jsonCode := verb.WriteJSONExit(streams, out); jsonCode != verb.ExitOK {
			return jsonCode
		}
	} else if ok {
		fmt.Fprintf(streams.Out, "cdp up on 127.0.0.1:%d %s\n", *port, version.Browser)
	}
	if !ok {
		return verb.FailRuntime(streams, "network browser --probe",
			fmt.Errorf("no DevTools endpoint on 127.0.0.1:%d", *port))
	}
	return verb.ExitOK
}
