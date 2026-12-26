package t3

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

const clientSettings = "client-settings.json"

// Pending lists the items Apply would write; fonts and layout wait while T3 runs, since T3 rewrites that file.
func (p Plan) Pending() (now, waiting []Item) {
	for _, it := range p.Items {
		if it.Action != ActionAdd && it.Action != ActionChange {
			continue
		}
		if (it.Kind == KindAppearance) == p.Running {
			waiting = append(waiting, it)
			continue
		}
		now = append(now, it)
	}
	return now, waiting
}

// Apply writes the items that can be written now and returns them; the rest need T3 started or quit first.
func (p Plan) Apply(ctx context.Context) ([]Item, error) {
	now, _ := p.Pending()
	if len(now) == 0 {
		return nil, nil
	}
	if !p.Running {
		for _, it := range now {
			if err := p.writeAppearance(it); err != nil {
				return nil, err
			}
		}
		return now, nil
	}
	c, err := p.server.open(ctx)
	if err != nil {
		return nil, err
	}
	defer c.close()
	for i, it := range now {
		if err := p.applyItem(ctx, c, it); err != nil {
			return now[:i], fmt.Errorf("%s %s: %w", it.Kind, it.ID, err)
		}
	}
	return now, nil
}

func (p Plan) applyItem(ctx context.Context, c *conn, it Item) error {
	switch it.Kind {
	case KindProvider:
		return c.updateSettings(ctx, map[string]any{"patch": map[string]any{}, "providerInstanceMutation": map[string]any{
			"operation": "upsert", "instanceId": it.ID, "instance": it.value}})
	case KindTools:
		return p.applyTools(ctx, c, it)
	case KindTheme:
		return p.applyTheme(ctx, it.ID)
	}
	return fmt.Errorf("unknown kind %q", it.Kind)
}

// applyTools sends the whole server map back, because T3 replaces it as one value.
func (p Plan) applyTools(ctx context.Context, c *conn, it Item) error {
	settings, err := readDoc(filepath.Join(p.Dir, "userdata", "settings.json"))
	if err != nil {
		return err
	}
	servers, _ := settings["mcpServers"].(map[string]any)
	return c.updateSettings(ctx, map[string]any{"patch": map[string]any{
		"mcpGatewayEnabled": true, "mcpServers": overlay(servers, map[string]any{it.ID: it.value})}})
}

func (p Plan) applyTheme(ctx context.Context, id string) error {
	tmp, err := os.MkdirTemp("", "t3-theme")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	path := filepath.Join(tmp, id+".json")
	if err := os.WriteFile(path, assets.T3Theme(), 0o600); err != nil {
		return err
	}
	_, err = p.server.run(ctx, "theme", "set", path)
	return err
}

func (p Plan) writeAppearance(it Item) error {
	raw, err := json.MarshalIndent(it.value, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(p.Dir, "userdata", clientSettings)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsx.WriteAtomic(path, append(raw, '\n'), 0o600)
}
