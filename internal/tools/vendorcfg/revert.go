package vendorcfg

import (
	"slices"
	"strings"
)

// RevertCodexProxyProvider removes or restores proxyProvider keys in Codex config.toml while keeping other edits.
func RevertCodexProxyProvider(cur, orig []byte, proxyProvider string) ([]byte, bool) {
	curTree, err := ParseTree(FormatTOML, cur)
	if err != nil {
		return nil, false
	}
	origTree, _ := ParseTree(FormatTOML, orig)
	want := slices.Clone(cur)
	if want, err = revertTOMLKey(want, origTree, "model_provider"); err != nil {
		return nil, false
	}
	if want, err = revertTOMLKey(want, origTree, "model_catalog_json"); err != nil {
		return nil, false
	}
	if curTree["model_provider"] == proxyProvider {
		if want, err = revertTOMLKey(want, origTree, "model"); err != nil {
			return nil, false
		}
		if want, err = revertTOMLKey(want, origTree, "model_reasoning_effort"); err != nil {
			return nil, false
		}
	}
	return revertTOMLProviderBlock(want, curTree, origTree, proxyProvider)
}

func revertTOMLKey(doc []byte, origTree map[string]any, key string) ([]byte, error) {
	if val, ok := origTree[key]; ok {
		return SpliceTOML(doc, []string{key}, val)
	}
	return SpliceTOML(doc, []string{key}, Remove{})
}

func revertTOMLProviderBlock(doc []byte, curTree, origTree map[string]any, proxyProvider string) ([]byte, bool) {
	origProvs, _ := origTree["model_providers"].(map[string]any)
	if val, ok := origProvs[proxyProvider]; ok {
		want, err := SpliceTOML(doc, []string{"model_providers", proxyProvider}, val)
		return want, err == nil
	}
	curProvs, _ := curTree["model_providers"].(map[string]any)
	if len(curProvs) <= 1 && origTree["model_providers"] == nil {
		want, err := SpliceTOML(doc, []string{"model_providers"}, Remove{})
		return want, err == nil
	}
	want, err := SpliceTOML(doc, []string{"model_providers", proxyProvider}, Remove{})
	return want, err == nil
}

// RevertOpencodeProxyProvider removes or restores proxyProvider keys in opencode.jsonc while keeping other edits.
func RevertOpencodeProxyProvider(cur, orig []byte, proxyProvider string) ([]byte, bool) {
	curTree, err := ParseTree(FormatJSONC, cur)
	if err != nil {
		return nil, false
	}
	origTree, _ := ParseTree(FormatJSONC, orig)
	want := slices.Clone(cur)
	if curModel, _ := curTree["model"].(string); strings.HasPrefix(curModel, proxyProvider+"/") {
		var val any = Remove{}
		if origModel, ok := origTree["model"]; ok {
			val = origModel
		}
		if want, err = SpliceJSON(want, []string{"model"}, val); err != nil {
			return nil, false
		}
	}
	origProvs, _ := origTree["providers"].(map[string]any)
	if val, ok := origProvs[proxyProvider]; ok {
		want, err = SpliceJSON(want, []string{"providers", proxyProvider}, val)
		return want, err == nil
	}
	curProvs, _ := curTree["providers"].(map[string]any)
	if len(curProvs) <= 1 && origTree["providers"] == nil {
		want, err = SpliceJSON(want, []string{"providers"}, Remove{})
		return want, err == nil
	}
	want, err = SpliceJSON(want, []string{"providers", proxyProvider}, Remove{})
	return want, err == nil
}
