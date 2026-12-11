package configure

import (
	"encoding/json"
	"reflect"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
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
		raw, encErr := encodeNode(node, string(kind))
		if encErr != nil {
			return nil, encErr
		}
		if _, err = registry.ParseOverlay(raw); err != nil {
			return nil, err
		}
		return raw, nil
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
		"schema":      reflect.TypeFor[int](),
		"models":      reflect.TypeFor[[]models.ModelMeta](),
		"aliases":     reflect.TypeFor[map[string]route.ModelID](),
		"cli_aliases": reflect.TypeFor[[]models.CLIAlias](),
	}
}

func routingFields() map[string]reflect.Type {
	return jsonFields(reflect.TypeFor[routingDoc]())
}
