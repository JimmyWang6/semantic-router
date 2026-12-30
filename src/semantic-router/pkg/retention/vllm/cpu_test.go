package vllm

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/config"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/retention"
)

const chat = `{"messages":[{"role":"user","content":"a private prompt"}],"seed":9007199254740993}`

func cpuBinding() retention.Binding {
	return retention.Binding{
		Backend: "vllm", Version: CPUHintsVersion,
		Adapter: ExperimentalCPUHints{Enabled: true, CPUOffloading: true, HTTPKVHints: true},
	}
}

func TestRetentionCPUHints(t *testing.T) {
	yes, no, turns := true, false, 3
	for _, tc := range []struct {
		name            string
		directive       config.DecisionRetention
		feature         retention.Feature
		action, payload string
	}{
		{
			"retain",
			config.DecisionRetention{PreferPrefixRetention: &yes, TTLTurns: &turns, KeepCurrentModel: &yes},
			retention.FeaturePreferPrefixRetention, "cpu.retain", `{"lease_id":"scoped"}`,
		},
		{"drop", config.DecisionRetention{Drop: &yes}, retention.FeatureDrop, "cpu.invalidate", `{"scope":"request"}`},
		{
			"drop wins",
			config.DecisionRetention{Drop: &yes, PreferPrefixRetention: &yes},
			retention.FeatureDrop, "cpu.invalidate", `{"scope":"request"}`,
		},
		{
			"explicit false drop",
			config.DecisionRetention{Drop: &no, PreferPrefixRetention: &yes},
			retention.FeaturePreferPrefixRetention, "cpu.retain", `{"lease_id":"scoped"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(chat)
			encoded, o := cpuBinding().Dispatch(t.Context(), &tc.directive, "scoped", body)
			require.JSONEq(t, chat, string(body))
			require.Equal(t, retention.StatusTranslated, o.Status)
			require.Nil(t, o.Acknowledged)
			require.Nil(t, o.Observed)
			require.Equal(t, []retention.Action{{Feature: tc.feature, Value: "true"}}, o.Translated.Actions)
			require.Equal(t, "9007199254740993", gjson.GetBytes(encoded, "seed").Raw)
			require.False(t, gjson.GetBytes(encoded, "session_id").Exists())
			hints := gjson.GetBytes(encoded, "kv_hints")
			require.Equal(t, "0.1", hints.Get("protocol_version").String())
			require.NotEmpty(t, hints.Get("message_id").String())
			require.Len(t, hints.Get("actions").Array(), 1)
			action := hints.Get("actions.0")
			require.NotEmpty(t, action.Get("action_id").String())
			require.Equal(t, "1.0", action.Get("action_version").String())
			require.Equal(t, tc.action, action.Get("action_type").String())
			require.JSONEq(t, tc.payload, action.Get("payload").Raw)
		})
	}
}

func TestRetentionCPUUnsupported(t *testing.T) {
	yes, no, turns := true, false, 2
	prefer := &config.DecisionRetention{PreferPrefixRetention: &yes}
	check := func(b retention.Binding, d *config.DecisionRetention, session, input string) {
		t.Helper()
		body, o := b.Dispatch(t.Context(), d, session, []byte(input))
		require.Equal(t, []byte(input), body)
		require.Equal(t, retention.StatusUnsupported, o.Status)
		if o.Translated != nil {
			require.Equal(t, retention.StatusUnsupported, o.Translated.Status)
			require.Empty(t, o.Translated.Actions)
		}
		require.Nil(t, o.Acknowledged)
		require.Nil(t, o.Observed)
	}
	for _, a := range []ExperimentalCPUHints{
		{}, {HTTPKVHints: true, CPUOffloading: true}, {Enabled: true, CPUOffloading: true}, {Enabled: true, HTTPKVHints: true},
	} {
		b := cpuBinding()
		b.Adapter = a
		check(b, prefer, "scoped", chat)
		check(b, &config.DecisionRetention{Drop: &yes}, "scoped", chat)
	}
	stock := cpuBinding()
	stock.Version, _, _ = strings.Cut(CPUHintsVersion, "+")
	check(stock, prefer, "scoped", chat)
	b := cpuBinding()
	check(b, prefer, "", chat)
	check(b, &config.DecisionRetention{TTLTurns: &turns, KeepCurrentModel: &yes}, "scoped", chat)
	check(b, &config.DecisionRetention{PreferPrefixRetention: &no, Drop: &no}, "scoped", chat)
	check(b, prefer, "scoped", `{"prompt":"other protocol"}`)
	check(b, prefer, "scoped", `{"messages":[],"kv_hints":{"opaque":1}}`)
	check(b, prefer, "scoped", `{"messages":[],"kv_hints":null}`)
	check(b, prefer, "scoped", `{"messages":[],"kv\u005fhints":{}}`)
}

func TestRetentionCPUEncodingFailure(t *testing.T) {
	yes := true
	prefer := &config.DecisionRetention{PreferPrefixRetention: &yes}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		ctx           context.Context
		input, reason string
	}{
		{cancelled, chat, "cancelled"},
		{t.Context(), `{"messages":[`, "hint_encoding_failed"},
	} {
		body, o := cpuBinding().Dispatch(tc.ctx, prefer, "scoped", []byte(tc.input))
		require.Equal(t, []byte(tc.input), body)
		require.Equal(t, retention.StatusFailed, o.Status)
		require.Equal(t, tc.reason, o.Reason)
		require.Nil(t, o.Translated)
	}
}

func TestRetentionCPUMessageShape(t *testing.T) {
	yes := true
	prefer := &config.DecisionRetention{PreferPrefixRetention: &yes}
	for _, tc := range []struct {
		name, body string
		want       retention.Status
	}{
		{"empty array", `{"messages":[]}`, retention.StatusTranslated},
		{"escaped name", `{"mess\u0061ges":[{}]}`, retention.StatusTranslated},
		{"null", `{"messages":null}`, retention.StatusUnsupported},
		{"string", `{"messages":"[]"}`, retention.StatusUnsupported},
		{"object", `{"messages":{}}`, retention.StatusUnsupported},
		{"literal count key", `{"messages":{"#":0}}`, retention.StatusUnsupported},
		{"escaped count key", `{"messages":{"\u0023":1}}`, retention.StatusUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, o := cpuBinding().Dispatch(t.Context(), prefer, "scoped", []byte(tc.body))
			require.Equal(t, tc.want, o.Status)
			if tc.want == retention.StatusUnsupported {
				require.Equal(t, []byte(tc.body), body)
				require.Nil(t, o.Translated)
			} else {
				require.True(t, gjson.GetBytes(body, "kv_hints").Exists())
			}
		})
	}
}

func TestRetentionCPULeaseIDLength(t *testing.T) {
	yes := true
	prefer := &config.DecisionRetention{PreferPrefixRetention: &yes}
	for _, tc := range []struct {
		name, lease string
		want        retention.Status
	}{
		{"over 256 bytes", strings.Repeat("会", 86), retention.StatusTranslated},
		{"256 code points", strings.Repeat("𐐀", 256), retention.StatusTranslated},
		{"257 code points", strings.Repeat("会", 257), retention.StatusFailed},
		{"257 ASCII", strings.Repeat("x", 257), retention.StatusFailed},
		{"invalid UTF-8", "lease\xff", retention.StatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, o := cpuBinding().Dispatch(t.Context(), prefer, tc.lease, []byte(chat))
			require.Equal(t, tc.want, o.Status)
			if tc.want == retention.StatusFailed {
				require.Equal(t, "hint_encoding_failed", o.Reason)
				require.Nil(t, o.Translated)
				require.JSONEq(t, chat, string(body))
			} else {
				require.Equal(t, tc.lease, gjson.GetBytes(body, "kv_hints.actions.0.payload.lease_id").String())
			}
		})
	}
}

func BenchmarkRetentionCPUEncode(b *testing.B) {
	a := ExperimentalCPUHints{Enabled: true, CPUOffloading: true, HTTPKVHints: true}
	yes := true
	tr := a.Translate(retention.Directive{PreferPrefixRetention: &yes})
	prefix := `{"model":"t","messages":[{"role":"user","content":"` + strings.Repeat("a", 1<<20) + `"}]`
	for _, tc := range []struct {
		name, suffix string
		wantErr      error
	}{
		{"retain", "}", nil},
		{"existing", `,"kv_hints":{"input":true}}`, retention.ErrUnsupportedRequest},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := []byte(prefix + tc.suffix)
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				if _, err := a.Encode(body, "scoped", tr); !errors.Is(err, tc.wantErr) {
					b.Fatalf("Encode() error = %v, want %v", err, tc.wantErr)
				}
			}
		})
	}
}
