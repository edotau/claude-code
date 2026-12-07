// Package layers decodes layers.toml, checks the import graph against it and renders views and the README block.
package layers

import (
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// untilLayout is the only accepted [[allow]] until format.
const untilLayout = "2006-01-02"

// LoadFile reads and decodes a rule file.
func LoadFile(path string) (graph.Rules, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return graph.Rules{}, fmt.Errorf("read rules %q: %w", path, err)
	}
	rules, err := Decode(data)
	if err != nil {
		return graph.Rules{}, fmt.Errorf("rules %q: %w", path, err)
	}
	return rules, nil
}

// Decode parses layers.toml bytes, rejects unknown keys, validates every row and fills defaults and ranks.
func Decode(data []byte) (graph.Rules, error) {
	var rules graph.Rules
	meta, err := toml.Decode(string(data), &rules)
	if err != nil {
		return graph.Rules{}, fmt.Errorf("decode layers.toml: %w", err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, key := range undecoded {
			keys = append(keys, key.String())
		}
		sort.Strings(keys)
		return graph.Rules{}, fmt.Errorf("unknown keys in layers.toml: %s", strings.Join(keys, ", "))
	}
	if err := validateTop(&rules); err != nil {
		return graph.Rules{}, err
	}
	if err := validateLayers(rules.Layers); err != nil {
		return graph.Rules{}, err
	}
	if err := validateWaivers(rules.Allow); err != nil {
		return graph.Rules{}, err
	}
	if err := validateSurfaces(rules.Surfaces); err != nil {
		return graph.Rules{}, err
	}
	rules.Hash = fsx.SHA256Bytes(data)[:12]
	return rules, nil
}

func validateTop(rules *graph.Rules) error {
	if rules.Schema != 1 {
		return fmt.Errorf("layers.toml: schema must be 1, got %d", rules.Schema)
	}
	switch rules.Tests {
	case "":
		rules.Tests = graph.TestsSame
	case graph.TestsSame, graph.TestsExempt:
	default:
		return fmt.Errorf("layers.toml: tests must be %q or %q, got %q", graph.TestsSame, graph.TestsExempt, rules.Tests)
	}
	for _, glob := range rules.Ignore {
		if err := validateGlob(glob); err != nil {
			return fmt.Errorf("layers.toml: ignore: %w", err)
		}
	}
	if len(rules.Layers) == 0 {
		return errors.New("layers.toml: at least one [[layer]] is required")
	}
	return nil
}

func validateLayers(layers []graph.Layer) error {
	seen := make(map[graph.LayerName]bool, len(layers))
	prevRank := 0
	for i := range layers {
		layer := &layers[i]
		if layer.Name == "" {
			return fmt.Errorf("layers.toml: layer %d has no name", i)
		}
		if seen[layer.Name] {
			return fmt.Errorf("layers.toml: duplicate layer name %q", layer.Name)
		}
		seen[layer.Name] = true
		if err := validateLayer(layer); err != nil {
			return fmt.Errorf("layers.toml: layer %q: %w", layer.Name, err)
		}
		rank, err := effectiveRank(layer, i, prevRank)
		if err != nil {
			return fmt.Errorf("layers.toml: layer %q: %w", layer.Name, err)
		}
		layer.Rank = rank
		prevRank = rank
	}
	return nil
}

// effectiveRank is the pinned rank when set, else position-derived so unpinned layers follow the previous one.
func effectiveRank(layer *graph.Layer, index, prevRank int) (int, error) {
	if layer.RankOverride != nil {
		if *layer.RankOverride < 0 {
			return 0, fmt.Errorf("rank must be >= 0, got %d", *layer.RankOverride)
		}
		if index > 0 && *layer.RankOverride < prevRank {
			return 0, fmt.Errorf("rank %d is below the preceding layer's rank %d", *layer.RankOverride, prevRank)
		}
		return *layer.RankOverride, nil
	}
	if index == 0 {
		return 0, nil
	}
	return prevRank + 1, nil
}

func validateLayer(layer *graph.Layer) error {
	if len(layer.Dirs) == 0 {
		return errors.New("dirs must list at least one glob")
	}
	for _, glob := range layer.Dirs {
		if err := validateGlob(glob); err != nil {
			return fmt.Errorf("dirs: %w", err)
		}
	}
	if strings.TrimSpace(layer.About) == "" {
		return errors.New("about is required")
	}
	if err := fillEnums(layer); err != nil {
		return err
	}
	return validateExtras(layer)
}

// validateExtras checks the optional declares and sub rows of a layer.
func validateExtras(layer *graph.Layer) error {
	for _, kind := range layer.Declares {
		if !knownSymbolKind(kind) {
			return fmt.Errorf("declares: unknown symbol kind %q", kind)
		}
	}
	for _, sub := range layer.Sub {
		if strings.TrimSpace(sub.Dir) == "" || strings.TrimSpace(sub.About) == "" {
			return fmt.Errorf("sub row %q needs both dir and about", sub.Dir)
		}
	}
	return nil
}

func fillEnums(layer *graph.Layer) error {
	switch layer.Within {
	case "":
		layer.Within = graph.WithinIsolated
	case graph.WithinIsolated, graph.WithinFree:
	default:
		return fmt.Errorf("within must be %q or %q, got %q", graph.WithinIsolated, graph.WithinFree, layer.Within)
	}
	switch layer.Reach {
	case "":
		layer.Reach = graph.ReachAnyLower
	case graph.ReachAnyLower, graph.ReachNextLower:
	default:
		return fmt.Errorf("reach must be %q or %q, got %q", graph.ReachAnyLower, graph.ReachNextLower, layer.Reach)
	}
	switch layer.External {
	case "":
		layer.External = graph.ExternalAny
	case graph.ExternalAny, graph.ExternalStd:
	default:
		return fmt.Errorf("external must be %q or %q, got %q", graph.ExternalAny, graph.ExternalStd, layer.External)
	}
	return nil
}

func knownSymbolKind(kind graph.SymbolKind) bool {
	switch kind {
	case graph.SymFunc, graph.SymMethod, graph.SymType, graph.SymInterface, graph.SymConst, graph.SymVar,
		graph.SymHeading:
		return true
	}
	return false
}

func validateWaivers(waivers []graph.Waiver) error {
	for i, w := range waivers {
		if strings.TrimSpace(w.From) == "" || strings.TrimSpace(w.To) == "" {
			return fmt.Errorf("layers.toml: allow row %d needs from and to", i)
		}
		if strings.TrimSpace(w.Reason) == "" {
			return fmt.Errorf("layers.toml: allow row %d (%s -> %s) needs a reason", i, w.From, w.To)
		}
		if err := validateGlob(w.From); err != nil {
			return fmt.Errorf("layers.toml: allow row %d from: %w", i, err)
		}
		if err := validateGlob(w.To); err != nil {
			return fmt.Errorf("layers.toml: allow row %d to: %w", i, err)
		}
		if w.Until == "" {
			continue
		}
		if _, err := time.Parse(untilLayout, w.Until); err != nil {
			return fmt.Errorf("layers.toml: allow row %d until %q is not YYYY-MM-DD", i, w.Until)
		}
	}
	return nil
}

// validateSurfaces requires a name, a reason and well-formed globs, so a row always says what to verify and why.
func validateSurfaces(surfaces []graph.Surface) error {
	seen := map[string]bool{}
	for i, s := range surfaces {
		if strings.TrimSpace(s.Name) == "" || seen[s.Name] {
			return fmt.Errorf("layers.toml: surface row %d needs a unique name", i)
		}
		seen[s.Name] = true
		if len(s.When) == 0 || len(s.Verify) == 0 || strings.TrimSpace(s.Why) == "" {
			return fmt.Errorf("layers.toml: surface %q needs when, verify and why", s.Name)
		}
		for _, glob := range slices.Concat(s.When, s.Verify) {
			if err := validateGlob(glob); err != nil {
				return fmt.Errorf("layers.toml: surface %q: %w", s.Name, err)
			}
		}
	}
	return nil
}

// SurfacesFor returns the declared surfaces whose When globs match any of the changed paths, in file order.
func SurfacesFor(rules graph.Rules, paths []string) []graph.Surface {
	var out []graph.Surface
	for _, s := range rules.Surfaces {
		if slices.ContainsFunc(paths, func(p string) bool {
			return slices.ContainsFunc(s.When, func(glob string) bool { return MatchGlob(glob, p) })
		}) {
			out = append(out, s)
		}
	}
	return out
}

// validateGlob rejects empty globs and segments path.Match cannot parse, so matching never fails silently later.
func validateGlob(glob string) error {
	if strings.TrimSpace(glob) == "" {
		return errors.New("empty glob")
	}
	for seg := range strings.SplitSeq(normalizePath(glob), "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("glob %q: %w", glob, err)
		}
	}
	return nil
}
