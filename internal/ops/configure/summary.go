package configure

import (
	"os"
	"time"
)

type OverlayInfo struct {
	Kind     Kind `json:"kind"`
	Bytes    int  `json:"bytes"`
	Editable bool `json:"editable"`
}

// Summary reports stored override metadata, not defaults, secrets or resolved credentials.
type Summary struct {
	Overlays        []OverlayInfo `json:"overlays"`
	OverlayBytes    int           `json:"overlay_bytes"`
	VaultLastChange time.Time     `json:"vault_last_change"`
}

// Show uses file mtime for last change because vault has no per-overlay timestamps; other vault writes affect it.
func (e *Editor) Show() (Summary, error) {
	result := Summary{Overlays: []OverlayInfo{}}
	names, err := e.store.ListOverlays()
	if err != nil {
		return result, err
	}
	for _, name := range names {
		raw, present, err := e.store.GetOverlay(name)
		if err != nil {
			return result, err
		}
		if !present {
			continue
		}
		result.Overlays = append(result.Overlays, OverlayInfo{Kind: Kind(name), Bytes: len(raw), Editable: supported(Kind(name))})
		result.OverlayBytes += len(raw)
	}
	info, err := os.Stat(e.store.Path())
	if err != nil {
		return result, err
	}
	result.VaultLastChange = info.ModTime().UTC()
	return result, nil
}
