package classification

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"

	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/config"
)

// ExtensionSignal is the runtime contract for a registered payload. Evaluate
// can be called concurrently with other requests and must honor ctx.
type ExtensionSignal interface {
	Evaluate(ctx context.Context, input *SignalInput) (matched bool, confidence float64, err error)
}

// SignalInput contains request-scoped inputs for a single extension rule.
// Headers and metadata are untrusted unless independently authenticated.
type SignalInput struct {
	Text              string
	Conversation      []ConversationTurn
	ConversationFacts ConversationFacts
	Headers           map[string]string
	Metadata          map[string]string

	labels map[string]float64
}

// MatchLabel publishes an additional match for a declared label. A rule can
// match a label independently of whether the rule itself matches.
func (i *SignalInput) MatchLabel(label string, confidence float64) {
	if i.labels == nil {
		i.labels = make(map[string]float64)
	}
	i.labels[label] = confidence
}

type extensionSignalRule struct {
	config.ExtensionSignalRule
	evaluate ExtensionSignal
}

func prepareExtensionSignals(signals config.Signals) ([]extensionSignalRule, error) {
	rules, err := signals.ExtensionSignalRules()
	if err != nil {
		return nil, err
	}
	var compiled []extensionSignalRule
	for _, rule := range rules {
		evaluator, ok := rule.Payload.(ExtensionSignal)
		if !ok {
			return nil, fmt.Errorf("signals.%s[%q]: payload must implement classification.ExtensionSignal", rule.Catalog.Collection, rule.Name)
		}
		compiled = append(compiled, extensionSignalRule{ExtensionSignalRule: rule, evaluate: evaluator})
	}
	return compiled, nil
}

func (c *Classifier) appendExtensionSignalDispatchers(dispatchers []signalDispatch, input SignalEvaluationInput, results *SignalResults, mu *sync.Mutex, textForSignal func(string) string, used map[string]bool) []signalDispatch {
	for _, rule := range c.extensionRules {
		signalType := rule.Catalog.Type
		if !signalRuleUsed(used, signalType, rule.Name) {
			continue
		}
		if results.Extensions == nil {
			results.Extensions = make(map[string][]string)
		}
		results.Extensions[signalType] = nil
		dispatchers = append(dispatchers, signalDispatch{signalType, rule.Name, func(ctx context.Context) {
			ruleInput := SignalInput{
				Text:              textForSignal(signalType),
				Conversation:      slices.Clone(input.RequestFacts.Turns),
				ConversationFacts: input.ConversationFacts,
				Headers:           maps.Clone(input.Headers),
				Metadata:          maps.Clone(input.RequestFacts.Metadata),
			}
			rule.evaluateInto(ctx, &ruleInput, results, mu)
		}})
	}
	return dispatchers
}

func (r extensionSignalRule) evaluateInto(ctx context.Context, input *SignalInput, results *SignalResults, mu *sync.Mutex) {
	matched, confidence, err := r.evaluate.Evaluate(ctx, input)
	signalType := r.Catalog.Type
	key := signalConfidenceKey(signalType, r.Name)
	mu.Lock()
	defer mu.Unlock()
	if err != nil || ctx.Err() != nil || !validSignalConfidence(confidence) {
		results.SignalErrors[key] = "extension_signal_evaluation_failed"
		for _, label := range r.Labels {
			results.SignalErrors[signalConfidenceKey(signalType, r.Name+":"+label)] = results.SignalErrors[key]
		}
		return
	}
	results.SignalConfidences[key] = confidence
	if matched {
		results.Extensions[signalType] = append(results.Extensions[signalType], r.Name)
	}
	for _, label := range r.Labels {
		if score, ok := input.labels[label]; ok && validSignalConfidence(score) {
			reference := r.Name + ":" + label
			results.Extensions[signalType] = append(results.Extensions[signalType], reference)
			results.SignalConfidences[signalConfidenceKey(signalType, reference)] = score
		}
	}
}

func validSignalConfidence(score float64) bool {
	return !math.IsNaN(score) && score >= 0 && score <= 1
}

// VisitExtensionSignals visits each configured rule without decoding its payload again.
func (c *Classifier) VisitExtensionSignals(visit func(signalType, name string)) {
	for _, rule := range c.extensionRules {
		visit(rule.Catalog.Type, rule.Name)
	}
}
