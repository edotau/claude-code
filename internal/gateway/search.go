package gateway

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/tools/web"
)

// Names of the search keys, read from the environment and then the vault.
const (
	TavilyKeyName = "TAVILY_API_KEY"
	BraveKeyName  = "BRAVE_API_KEY"
)

// NewWebSearcher reads Tavily and Brave keys (env first, then one vault open) and builds an ordered Chain.
func NewWebSearcher(ctx context.Context, provider string) (web.Searcher, error) {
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
			mode, TavilyKeyName, BraveKeyName)
	}
	return web.NewChain(list...), nil
}

func lookupSearchKeys(ctx context.Context) (tavily, brave string) {
	tavily = strings.TrimSpace(os.Getenv(TavilyKeyName))
	brave = strings.TrimSpace(os.Getenv(BraveKeyName))
	if tavily != "" && brave != "" {
		return tavily, brave
	}
	store, err := OpenVaultStore(ctx, "")
	if err != nil {
		return tavily, brave
	}
	defer func() { _ = store.Close() }()
	if tavily == "" {
		if v, err := store.GetSecret(ctx, TavilyKeyName); err == nil {
			tavily = strings.TrimSpace(v)
		}
	}
	if brave == "" {
		if v, err := store.GetSecret(ctx, BraveKeyName); err == nil {
			brave = strings.TrimSpace(v)
		}
	}
	return tavily, brave
}

// LazyWebSearcher builds the automatic chain on its first search, so a server that is never asked opens no vault.
type LazyWebSearcher struct {
	once sync.Once
	next web.Searcher
	err  error
}

// Name labels the chain before it is built.
func (*LazyWebSearcher) Name() string { return "auto" }

// Search builds the chain once, then asks it.
func (l *LazyWebSearcher) Search(ctx context.Context, req web.SearchRequest) (web.SearchResponse, error) {
	l.once.Do(func() { l.next, l.err = NewWebSearcher(ctx, "auto") })
	if l.err != nil {
		return web.SearchResponse{}, l.err
	}
	return l.next.Search(ctx, req)
}
