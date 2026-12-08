package dsl

import (
	"encoding/json"

	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/config"
)

// Extension rules carry opaque JSON inside the SIGNAL block, so fields
// such as nulls and keys outside the DSL identifier syntax survive edits.
func (c *Compiler) compileExtensionSignal(entry config.SignalCatalogEntry, signal *SignalDecl) {
	encoded, ok := getStringField(signal.Fields, "payload_json")
	if !ok || len(signal.Fields) != 1 {
		c.addError(signal.Pos, "signal %q requires a single payload_json string with a JSON object", signal.Name)
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(encoded), &fields); err != nil || fields == nil {
		c.addError(signal.Pos, "signal %q: payload_json must be a JSON object", signal.Name)
		return
	}
	if _, exists := fields["name"]; exists {
		c.addError(signal.Pos, "signal %q: name belongs in the SIGNAL declaration", signal.Name)
		return
	}
	fields["name"], _ = json.Marshal(signal.Name)
	payload, err := config.NewStructuredPayload(fields)
	if err != nil {
		c.addError(signal.Pos, "signal %q: %v", signal.Name, err)
		return
	}
	if c.config.Signals.Extensions == nil {
		c.config.Signals.Extensions = make(map[string][]*config.StructuredPayload)
	}
	c.config.Signals.Extensions[entry.Collection] = append(c.config.Signals.Extensions[entry.Collection], payload)
}

func (d *decompiler) extensionSignalDeclarations() []*SignalDecl {
	var declarations []*SignalDecl
	for _, entry := range config.SignalCatalog() {
		for _, rule := range d.cfg.Signals.Extensions[entry.Collection] {
			var fields map[string]json.RawMessage
			if err := rule.DecodeInto(&fields); err != nil {
				continue // the config loader only admits validated rule objects
			}
			var name string
			if err := json.Unmarshal(fields["name"], &name); err != nil {
				continue
			}
			delete(fields, "name")
			payload, _ := json.Marshal(fields)
			declarations = append(declarations, &SignalDecl{
				SignalType: entry.Type, Name: name,
				Fields: map[string]Value{"payload_json": StringValue{V: string(payload)}},
			})
		}
	}
	return declarations
}

func (d *decompiler) decompileExtensionSignals() {
	for _, signal := range d.extensionSignalDeclarations() {
		d.write("SIGNAL %s %s {\n  payload_json: %s\n}\n\n",
			signal.SignalType, quoteName(signal.Name), formatDSLFieldValue(signal.Fields["payload_json"]))
	}
}
