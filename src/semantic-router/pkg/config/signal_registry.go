package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// SignalOptions describes how to load rules whose payload is a *P. The
// Router owns the name field. Payload fields use matching JSON and YAML tags.
type SignalOptions[P any] struct {
	Strict   bool
	Defaults func(*P)
	Validate func(*P) error
	// Labels declares the possible labels for a qualifier of "label".
	Labels func(*P) []string
}

// SignalType describes a signal family. Build extensions with NewSignalType.
type SignalType struct {
	Catalog    SignalCatalogEntry
	newPayload func() any
	decode     func(*StructuredPayload) (any, []string, error)
}

// NewSignalType describes a collection of rules with the same payload type.
func NewSignalType[P any](catalog SignalCatalogEntry, opts SignalOptions[P]) SignalType {
	return SignalType{
		Catalog:    catalog,
		newPayload: func() any { return new(P) },
		decode: func(raw *StructuredPayload) (any, []string, error) {
			payload := new(P)
			decode := raw.DecodeInto
			if opts.Strict {
				decode = raw.DecodeIntoStrict
			}
			if err := decode(payload); err != nil {
				return nil, nil, err
			}
			if opts.Defaults != nil {
				opts.Defaults(payload)
			}
			if opts.Validate != nil {
				if err := opts.Validate(payload); err != nil {
					return nil, nil, err
				}
			}
			if opts.Labels != nil {
				return payload, slices.Clone(opts.Labels(payload)), nil
			}
			return payload, nil, nil
		},
	}
}

var (
	signalRegistration sync.Mutex
	signalIdentifier   = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// RegisterSignal adds a family, usually during init before loading configs.
// Its payload must implement classification.ExtensionSignal to be evaluated.
func RegisterSignal(spec SignalType) error {
	catalog := spec.Catalog
	if spec.newPayload == nil || spec.decode == nil {
		return fmt.Errorf("signal %q: use NewSignalType to declare a payload", catalog.Type)
	}
	if reflect.TypeOf(spec.newPayload()).Elem().Kind() != reflect.Struct {
		return fmt.Errorf("signal %q: the payload must be a struct", catalog.Type)
	}
	if strings.TrimSpace(catalog.DisplayName) == "" {
		return fmt.Errorf("signal %q: a display name is required", catalog.Type)
	}
	if !signalIdentifier.MatchString(catalog.Type) || catalog.Type == SignalTypeProjection ||
		!signalIdentifier.MatchString(catalog.Collection) ||
		!signalIdentifier.MatchString(catalog.ObservationKey) || catalog.ObservationKey == SignalTypeProjection {
		return fmt.Errorf("signal %q: invalid or reserved type, collection or observation key", catalog.Type)
	}
	if catalog.ReferenceQualifier != "" && catalog.ReferenceQualifier != SignalReferenceQualifierLabel {
		return fmt.Errorf("signal %q: unknown reference qualifier %q", catalog.Type, catalog.ReferenceQualifier)
	}
	if _, reserved := collectKnownFields(reflect.TypeFor[Signals]())[catalog.Collection]; reserved {
		return fmt.Errorf("signal %q: collection %q is a built-in runtime field", catalog.Type, catalog.Collection)
	}
	signalRegistration.Lock()
	defer signalRegistration.Unlock()
	for _, existing := range SignalCatalog() {
		if catalog.Collection == existing.Collection || catalog.ObservationKey == existing.ObservationKey {
			return fmt.Errorf("signal %q: collection or observation key conflicts with %q", catalog.Type, existing.Type)
		}
	}
	return signalTypes.Register(catalog.Type, spec)
}

// LookupExtensionSignal reports the catalog entry of an externally registered family.
func LookupExtensionSignal(signalType string) (SignalCatalogEntry, bool) {
	spec, ok := signalTypes.Lookup(signalType)
	return spec.Catalog, ok && spec.newPayload != nil
}

func extensionSignalTypes() []SignalType {
	var specs []SignalType
	for _, entry := range signalTypes.Entries() {
		if entry.Spec.newPayload != nil {
			specs = append(specs, entry.Spec)
		}
	}
	return specs
}

// ExtensionSignalPayloadSamples returns the schema's rule payloads by collection.
func ExtensionSignalPayloadSamples() map[string]any {
	samples := make(map[string]any)
	for _, spec := range extensionSignalTypes() {
		samples[spec.Catalog.Collection] = spec.newPayload()
	}
	return samples
}

func (*CanonicalSignals) extensionFields() []string {
	var fields []string
	for _, spec := range extensionSignalTypes() {
		fields = append(fields, spec.Catalog.Collection)
	}
	return fields
}

// ExtensionSignalRule is a decoded rule owned by one Router configuration.
type ExtensionSignalRule struct {
	Catalog SignalCatalogEntry
	Name    string
	Payload any
	Labels  []string
}

// ExtensionSignalRules returns the prepared rules, or compiles them when the
// configuration was assembled directly in Go. Payloads must be immutable.
func (s Signals) ExtensionSignalRules() ([]ExtensionSignalRule, error) {
	if s.extensionRules != nil || len(s.Extensions) == 0 {
		return s.extensionRules, nil
	}
	rules := make([]ExtensionSignalRule, 0)
	collections := make(map[string]SignalType)
	for _, spec := range extensionSignalTypes() {
		collections[spec.Catalog.Collection] = spec
	}
	for _, collection := range slices.Sorted(maps.Keys(s.Extensions)) {
		spec, ok := collections[collection]
		if !ok {
			return nil, fmt.Errorf("signals.%s: unregistered signal collection", collection)
		}
		names := make(map[string]bool)
		for index, raw := range s.Extensions[collection] {
			rule, err := decodeExtensionSignalRule(spec, raw)
			if err != nil {
				return nil, fmt.Errorf("signals.%s[%d]: %w", collection, index, err)
			}
			name := strings.ToLower(rule.Name)
			if names[name] {
				return nil, fmt.Errorf("signals.%s: duplicate rule %q", collection, rule.Name)
			}
			names[name] = true
			rules = append(rules, rule)
		}
	}
	return rules, nil
}

func decodeExtensionSignalRule(spec SignalType, raw *StructuredPayload) (ExtensionSignalRule, error) {
	var fields map[string]json.RawMessage
	if err := raw.DecodeInto(&fields); err != nil {
		return ExtensionSignalRule{}, err
	}
	var name string
	if err := json.Unmarshal(fields["name"], &name); err != nil || !validExtensionSignalReference(name) {
		return ExtensionSignalRule{}, fmt.Errorf("name must be a non-empty string without surrounding whitespace or ':'")
	}
	delete(fields, "name")
	body, err := NewStructuredPayload(fields)
	if err != nil {
		return ExtensionSignalRule{}, err
	}
	payload, labels, err := spec.decode(body)
	if err != nil {
		return ExtensionSignalRule{}, fmt.Errorf("rule %q: %w", name, err)
	}
	if err := validateExtensionSignalLabels(spec.Catalog, labels); err != nil {
		return ExtensionSignalRule{}, fmt.Errorf("rule %q: %w", name, err)
	}
	return ExtensionSignalRule{Catalog: spec.Catalog, Name: name, Payload: payload, Labels: labels}, nil
}

func validExtensionSignalReference(name string) bool {
	return name != "" && name == strings.TrimSpace(name) && !strings.Contains(name, ":")
}

func validateExtensionSignalLabels(catalog SignalCatalogEntry, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	if catalog.ReferenceQualifier != SignalReferenceQualifierLabel {
		return fmt.Errorf("labels require the label reference qualifier")
	}
	seen := make(map[string]bool)
	for _, label := range labels {
		key := strings.ToLower(label)
		if !validExtensionSignalReference(label) || seen[key] {
			return fmt.Errorf("invalid or duplicate label %q", label)
		}
		seen[key] = true
	}
	return nil
}

func validateExtensionSignalLabel(cfg *RouterConfig, node *RuleNode) error {
	signalType := strings.ToLower(strings.TrimSpace(node.Type))
	spec, ok := signalTypes.Lookup(signalType)
	if !ok || spec.newPayload == nil || spec.Catalog.ReferenceQualifier != SignalReferenceQualifierLabel {
		return fmt.Errorf("label is only supported on signal conditions that declare labels")
	}
	rules, err := cfg.Signals.ExtensionSignalRules()
	if err != nil {
		return err
	}
	for _, rule := range rules {
		if rule.Catalog.Type == signalType && rule.Name == node.Name && slices.Contains(rule.Labels, node.Label) {
			return nil
		}
	}
	return fmt.Errorf("signal %s(%q) has no label %q", signalType, node.Name, node.Label)
}

func cloneSignalExtensions(extensions map[string][]*StructuredPayload) map[string][]*StructuredPayload {
	if extensions == nil {
		return nil
	}
	cloned := make(map[string][]*StructuredPayload, len(extensions))
	for collection, rules := range extensions {
		copied := slices.Clone(rules)
		for i, rule := range copied {
			copied[i] = rule.Clone()
		}
		cloned[collection] = copied
	}
	return cloned
}
