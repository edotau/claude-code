package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/providers"
)

func (o *configureOpts) conflictsWithAssignment() bool {
	return o.all || o.out != "" || o.agent != "" || o.allAgents
}

func configureProviderOptions(o *configureOpts, pos []string) int {
	if o.conflictsWithAssignment() {
		return helptext.FailUsage("configure provider: option assignments cannot be combined with selection or rendering flags")
	}
	if slices.ContainsFunc(pos[1:], isRowPair) {
		return configureProviderRow(o, pos)
	}
	reg, err := loadProfile(pos[0])
	if err != nil {
		return helptext.Fail("configure provider: %v", err)
	}
	p := reg.Providers[pos[0]]
	opts, err := checkedProviderOptions(reg, p, pos[1:])
	if err != nil {
		return helptext.FailUsage("configure provider: %v", err)
	}
	if o.dryRun || o.check {
		return helptext.WriteJSONOrFail("configure provider", opts)
	}
	if err := providers.SetProviderFields(p.Name, map[string]any{"options": opts}); err != nil {
		return helptext.Fail("configure provider: %v", err)
	}
	return helptext.WriteJSONOrFail("configure provider", opts)
}

// providerRow is the typed row edit: provider (new profiles only), base_url and routes.<dialect>.
type providerRow struct {
	Provider string            `json:"provider,omitempty"`
	BaseURL  string            `json:"base_url,omitempty"`
	Routes   map[string]string `json:"routes,omitempty"`
}

func isRowPair(pair string) bool {
	return strings.HasPrefix(pair, "provider=") || strings.HasPrefix(pair, "base_url=") || strings.HasPrefix(pair, "routes.")
}

// configureProviderRow sets provider, base_url and routes.<dialect> on a profile; --dry-run validates only.
func configureProviderRow(o *configureOpts, pos []string) int {
	row, err := parseProviderRow(pos[1:])
	if err != nil {
		return helptext.FailUsage("configure provider: %v", err)
	}
	reg, err := providers.Load()
	if err != nil {
		return helptext.Fail("configure provider: %v", err)
	}
	if err := checkProviderRow(row, reg.Providers[pos[0]]); err != nil {
		return helptext.FailUsage("configure provider: %v", err)
	}
	if err := providers.SetProviderRow(pos[0], row.Provider, row.BaseURL, row.Routes, !o.dryRun && !o.check); err != nil {
		return helptext.Fail("configure provider: %v", err)
	}
	return helptext.WriteJSONOrFail("configure provider", row)
}

// parseProviderRow reads the pairs, validating each URL (http or https, no userinfo) and dialect.
func parseProviderRow(pairs []string) (providerRow, error) {
	row := providerRow{Routes: map[string]string{}}
	dialects := []string{providers.ProtocolAnthropic, providers.ProtocolOpenAI, providers.ProtocolResponses, providers.ProtocolGemini}
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, "=")
		dialect, isRoute := strings.CutPrefix(key, "routes.")
		switch {
		case !ok || !isRowPair(pair):
			return row, fmt.Errorf("%q: do not mix options.<key> with provider, base_url or routes.<dialect>", pair)
		case key == "provider":
			if !slices.Contains(providers.ProviderKeys(), value) {
				return row, fmt.Errorf("provider %q unknown; use one of %s", value, strings.Join(providers.ProviderKeys(), ", "))
			}
			row.Provider = value
		case isRoute && !slices.Contains(dialects, dialect):
			return row, fmt.Errorf("routes.%s: dialect unknown; use one of %s", dialect, strings.Join(dialects, ", "))
		case !validEndpoint(value):
			return row, fmt.Errorf("%s %q: need an http or https URL without credentials", key, value)
		case isRoute:
			row.Routes[dialect] = value
		default:
			row.BaseURL = value
		}
	}
	return row, nil
}

func validEndpoint(v string) bool {
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

// checkProviderRow refuses a provider change on a profile that exists; a new profile needs provider and base_url.
func checkProviderRow(row providerRow, cur *providers.Provider) error {
	if cur != nil {
		if row.Provider != "" && row.Provider != cur.Provider {
			return fmt.Errorf("profile %s is a %s profile; its provider cannot change", cur.Name, cur.Provider)
		}
		return nil
	}
	if row.Provider == "" || row.BaseURL == "" {
		return errors.New("a new profile needs provider=<name> and base_url=<url>")
	}
	return nil
}

// checkedProviderOptions applies pairs to p's options; cost options need a preset, last_resort a fit row.
func checkedProviderOptions(reg *providers.Registry, p *providers.Provider, pairs []string) (providers.Options, error) {
	if p.Preset != providers.PresetDatabricks && !onlyGeneralOptions(pairs) {
		return p.Options, errors.New("cost options need a Databricks preset profile")
	}
	opts, err := providerOptionPairs(p.Options, pairs)
	if err == nil && opts.LastResort {
		err = providers.CheckLastResort(reg, p.Name, *p)
	}
	return opts, err
}

// onlyGeneralOptions is true when every pair (at least one) sets a non-preset option (last_resort or disabled).
func onlyGeneralOptions(pairs []string) bool {
	if len(pairs) == 0 {
		return false
	}
	for _, pair := range pairs {
		if !strings.HasPrefix(pair, "options.last_resort=") && !strings.HasPrefix(pair, "options.disabled=") &&
			!strings.HasPrefix(pair, "disabled=") {
			return false
		}
	}
	return true
}

func parseStrictBool(key, value string) (bool, error) {
	b, err := strconv.ParseBool(value)
	if err != nil || value != strconv.FormatBool(b) {
		return false, fmt.Errorf("%s %q: use true or false", key, value)
	}
	return b, nil
}

func providerOptionPairs(opts providers.Options, pairs []string) (providers.Options, error) {
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			return opts, errors.New("expected options.<key>=<value>")
		}
		if err := applyProviderOption(&opts, key, value); err != nil {
			return opts, err
		}
	}
	return opts, opts.Validate()
}

func applyProviderOption(opts *providers.Options, key, value string) error {
	switch key {
	case "options.warehouse_id":
		opts.WarehouseID = value
	case "options.prices":
		var prices map[string]providers.Price
		if err := json.Unmarshal([]byte(value), &prices); err != nil {
			return fmt.Errorf("options.prices: %w", err)
		}
		opts.Prices = prices
	case "options.google_tools":
		opts.GoogleTools = textutil.SplitCSV(value)
	case "options.last_resort":
		b, err := parseStrictBool(key, value)
		if err != nil {
			return err
		}
		opts.LastResort = b
	case "options.disabled", "disabled":
		b, err := parseStrictBool(key, value)
		if err != nil {
			return err
		}
		opts.Disabled = b
	default:
		return fmt.Errorf("unknown key %q; use options.warehouse_id, options.prices, options.google_tools, "+
			"options.last_resort, options.disabled or disabled", key)
	}
	return nil
}
