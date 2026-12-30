// Package vllm translates retention directives for experimental vLLM backends.
package vllm

import (
	"encoding/json"
	"errors"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/retention"
)

// CPUHintsVersion identifies a pair of contracts, not a released vLLM build.
// The CPU implementation and the proposed HTTP transport are on separate
// revisions. Neither revision alone can accept CPU hints over OpenAI Chat.
// https://github.com/vllm-project/vllm/blob/0b7b826982861f87b93e644d647febc9a176c7d4/docs/features/kv_offloading_usage.md#cpu-hint-retention
// https://github.com/vllm-project/vllm/pull/68333
const CPUHintsVersion = "0b7b826982861f87b93e644d647febc9a176c7d4+http.638c8cc33f8a8fc40f279b357ecdf6f188fc6d95"

// ExperimentalCPUHints is a request-only adapter. An embedding must verify
// both capabilities on the entire target before enabling it.
type ExperimentalCPUHints struct {
	Enabled       bool
	CPUOffloading bool
	HTTPKVHints   bool
}

var _ retention.RequestAdapter = ExperimentalCPUHints{}

func (a ExperimentalCPUHints) Capability() retention.Capability {
	c := retention.Capability{Backend: "vllm", Version: CPUHintsVersion}
	if a.Enabled && a.CPUOffloading && a.HTTPKVHints {
		c.Features = []retention.Feature{retention.FeatureDrop, retention.FeaturePreferPrefixRetention}
	}
	return c
}

func (a ExperimentalCPUHints) Translate(d retention.Directive) retention.Translation {
	tr := retention.Translation{Capability: a.Capability(), Status: retention.StatusUnsupported}
	var feature retention.Feature
	switch {
	case d.Drop != nil && *d.Drop:
		feature = retention.FeatureDrop
	case d.PreferPrefixRetention != nil && *d.PreferPrefixRetention:
		feature = retention.FeaturePreferPrefixRetention
	}
	if tr.Capability.Supports(feature) {
		tr.Status = retention.StatusTranslated
		tr.Actions = []retention.Action{{Feature: feature, Value: "true"}}
	}
	return tr
}

// Encode uses the scoped identity supplied by Binding.Dispatch as the lease.
// A request-scoped drop must never invalidate the session's other chunks.
func (a ExperimentalCPUHints) Encode(body []byte, session string, tr retention.Translation) ([]byte, error) {
	c := a.Capability()
	if tr.Status != retention.StatusTranslated || tr.Capability.Backend != c.Backend || tr.Capability.Version != c.Version ||
		len(tr.Actions) != 1 || tr.Actions[0].Value != "true" || !c.Supports(tr.Actions[0].Feature) ||
		session == "" || !utf8.ValidString(session) || utf8.RuneCountInString(session) > 256 {
		return nil, errors.New("invalid vLLM CPU retention translation")
	}
	if !json.Valid(body) {
		return nil, errors.New("invalid chat request")
	}
	// Query the array length so GetBytes never copies the messages array.
	// A computed count has no source offset. A literal "#" field in an
	// object has a nonzero offset, even when its value is numeric.
	count := gjson.GetBytes(body, "messages.#")
	if count.Type != gjson.Number || count.Index != 0 || gjson.GetBytes(body, "kv_hints").Exists() {
		return nil, retention.ErrUnsupportedRequest
	}

	// ttl_turns is a Router cache setting. Omit ttl_s to use the CPU tier's
	// configured lease duration. A new turn may renew the same lease.
	action := "cpu.retain"
	payload := map[string]string{"lease_id": session}
	if tr.Actions[0].Feature == retention.FeatureDrop {
		action = "cpu.invalidate"
		payload = map[string]string{"scope": "request"}
	}
	id := uuid.NewString()
	return sjson.SetBytes(body, "kv_hints", map[string]any{
		"protocol_version": "0.1", "message_id": id,
		"actions": []any{map[string]any{
			"action_id": id + ":0", "action_type": action, "action_version": "1.0",
			"payload": payload,
		}},
	})
}
