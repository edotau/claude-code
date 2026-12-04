package configure

import (
	"encoding/json"
	"reflect"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/table"
	"go.yaml.in/yaml/v4"
)

// Envelope adapters bridge private loader documents; row fields always come from their owner's JSON tags.
func overlayJSON(kind Kind, node *yaml.Node) (json.RawMessage, error) {
	var err error
	switch kind {
	case Prices:
		err = checkType(node, reflect.TypeFor[[]meter.PriceRow](), "prices")
	case Models:
		if node.Kind == yaml.SequenceNode {
			err = checkType(node, reflect.TypeFor[[]models.ModelMeta](), "models")
		} else {
			err = checkFields(node, modelFields(), "models")
		}
	case Providers:
		fields := map[string]reflect.Type{"schema": reflect.TypeFor[int](),
			"providers": reflect.TypeFor[map[string]registry.ProviderSpec]()}
		if child := member(node, "providers"); child != nil && child.Kind == yaml.SequenceNode {
			fields["providers"] = reflect.TypeFor[[]registry.ProviderSpec]()
		}
		err = checkFields(node, fields, "providers")
	case Capabilities:
		fields := jsonFields(reflect.TypeFor[capability.Set]())
		fields["capabilities"] = reflect.TypeFor[map[string]*capability.Capability]()
		err = checkFields(node, fields, "capabilities")
	case Routing:
		err = checkFields(node, routingFields(), "routing")
	}
	if err != nil {
		return nil, err
	}
	return encodeNode(node, string(kind))
}

func modelFields() map[string]reflect.Type {
	return map[string]reflect.Type{
		"schema":  reflect.TypeFor[int](),
		"models":  reflect.TypeFor[[]models.ModelMeta](),
		"aliases": reflect.TypeFor[map[string]route.ModelID](),
	}
}

func routingFields() map[string]reflect.Type {
	return map[string]reflect.Type{
		"schema":    reflect.TypeFor[int](),
		"pool":      reflect.TypeFor[route.Pool](),
		"tiers":     reflect.TypeFor[table.Defaults](),
		"pins":      reflect.TypeFor[map[route.AgentID]table.Pin](),
		"fallbacks": reflect.TypeFor[map[route.AgentID][]table.Pin](),
		"cursor":    reflect.TypeFor[uint64](),
	}
}

func member(node *yaml.Node, name string) *yaml.Node {
	if node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i < len(node.Content); i += 2 {
		if node.Content[i].Value == name {
			return node.Content[i+1]
		}
	}
	return nil
}
