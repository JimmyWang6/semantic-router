package configschema

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/invopop/jsonschema"

	routerconfig "github.com/vllm-project/semantic-router/src/semantic-router/pkg/config"
)

func addExtensionSignalCollections(reflector *jsonschema.Reflector, root *jsonschema.Schema) error {
	owner := root.Definitions["CanonicalSignals"]
	samples := routerconfig.ExtensionSignalPayloadSamples()
	for _, collection := range slices.Sorted(maps.Keys(samples)) {
		payloadReflector := *reflector
		payloadReflector.ExpandedStruct = false
		payloadReflector.Namer = func(typ reflect.Type) string {
			return "ExtensionPayload_" + collection + "_" + typ.Name()
		}
		block := payloadReflector.Reflect(samples[collection])
		payloadName := strings.TrimPrefix(block.Ref, "#/$defs/")
		payload := block.Definitions[payloadName]
		if payload == nil || payload.Properties == nil {
			return fmt.Errorf("signal %q: the payload schema must be an object", collection)
		}
		maps.Copy(root.Definitions, block.Definitions)

		// Each collection owns an envelope schema. The payload may be reused
		// elsewhere, so leave its definition untouched.
		rule := *payload
		rule.Properties = jsonschema.NewProperties()
		minNameLength := uint64(1)
		rule.Properties.Set("name", &jsonschema.Schema{Type: "string", MinLength: &minNameLength})
		for pair := payload.Properties.Oldest(); pair != nil; pair = pair.Next() {
			if pair.Key != "name" {
				rule.Properties.Set(pair.Key, pair.Value)
			}
		}
		rule.Required = slices.Clone(payload.Required)
		if !slices.Contains(rule.Required, "name") {
			rule.Required = append(rule.Required, "name")
		}
		name := "ExtensionSignal_" + collection
		root.Definitions[name] = &rule
		owner.Properties.Set(collection, &jsonschema.Schema{Type: "array", Items: &jsonschema.Schema{Ref: "#/$defs/" + name}})
	}
	return nil
}

// withRuntimeSignalExtensions augments only the runtime view. A standard
// build continues to serve the original embedded artifact byte for byte.
func withRuntimeSignalExtensions(document map[string]any) ([]routerconfig.SignalCatalogEntry, error) {
	var entries []routerconfig.SignalCatalogEntry
	for _, entry := range routerconfig.SignalCatalog() {
		if _, ok := routerconfig.LookupExtensionSignal(entry.Type); ok {
			entries = append(entries, entry)
		}
	}
	if len(entries) == 0 {
		return nil, nil
	}
	fragment := &jsonschema.Schema{Definitions: jsonschema.Definitions{
		"CanonicalSignals": {Properties: jsonschema.NewProperties()},
	}}
	reflector := &jsonschema.Reflector{Anonymous: true, FieldNameTag: "yaml", RequiredFromJSONSchemaTags: true, Mapper: schemaTypeMapper}
	if err := addExtensionSignalCollections(reflector, fragment); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(fragment.Definitions)
	if err != nil {
		return nil, err
	}
	var definitions map[string]any
	if err := json.Unmarshal(encoded, &definitions); err != nil {
		return nil, err
	}
	base, _ := document["$defs"].(map[string]any)
	baseSignals := base["CanonicalSignals"].(map[string]any)["properties"].(map[string]any)
	newSignals := definitions["CanonicalSignals"].(map[string]any)["properties"].(map[string]any)
	delete(definitions, "CanonicalSignals")
	maps.Copy(base, definitions)
	maps.Copy(baseSignals, newSignals)

	ruleType := base["RuleNode"].(map[string]any)["properties"].(map[string]any)["type"].(map[string]any)
	ruleType["enum"] = append(routerconfig.SupportedDecisionSignalTypes(), routerconfig.SignalTypeProjection)
	extension := document["x-vllm-sr"].(map[string]any)
	catalog := extension["signals"].([]any)
	for _, entry := range entries {
		surface := map[string]any{
			"type": entry.Type, "display_name": entry.DisplayName, "collection": entry.Collection,
			"observation_key": entry.ObservationKey, "decision_referenceable": entry.DecisionReferenceable,
			"schema_ref": "#/$defs/ExtensionSignal_" + entry.Collection,
		}
		if entry.ReferenceQualifier != "" {
			surface["reference_qualifier"] = string(entry.ReferenceQualifier)
		}
		catalog = append(catalog, surface)
	}
	extension["signals"] = catalog
	return entries, nil
}
