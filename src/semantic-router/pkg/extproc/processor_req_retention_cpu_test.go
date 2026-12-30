package extproc

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/config"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/fallback"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/llmprotocol"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/retention"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/retention/vllm"
)

func installCPUHints(t *testing.T, r *OpenAIRouter, ctx *RequestContext, model string) {
	t.Helper()
	t.Setenv("USER_SCOPE_NAMESPACE_SECRET", "test-only")
	ctx.AuthenticatedPrincipal, ctx.SessionID, ctx.SessionProvenance = "private-principal", "private-session", SessionProvenanceHeader
	applyDecisionRetention(&config.Decision{Retention: &config.DecisionRetention{PreferPrefixRetention: retBool(true)}}, ctx)
	d, err := r.resolveProviderDispatch(model, "", false)
	require.NoError(t, err)
	r.RetentionAdapters = map[RetentionTarget]retention.Binding{
		{Endpoint: d.backendName, Address: d.backendAddress, Model: model}: {
			Backend: "vllm", Version: vllm.CPUHintsVersion,
			Adapter: vllm.ExperimentalCPUHints{Enabled: true, CPUOffloading: true, HTTPKVHints: true},
		},
	}
}

func TestRetentionCPUFinalDispatch(t *testing.T) {
	router := routingTestRouter("worker")
	req := testNeutralRequest("worker", "private text")
	ctx := routingTestContext(llmprotocol.OpenAIChatV1, req)
	installCPUHints(t, router, ctx, "worker")
	response, err := router.handleSpecifiedModelRouting(req, "worker", "", ctx)
	require.NoError(t, err)
	common := response.GetRequestBody().GetResponse()
	body := common.GetBodyMutation().GetBody()
	require.Equal(t, "cpu.retain", gjson.GetBytes(body, "kv_hints.actions.0.action_type").String())
	require.Equal(t, strconv.Itoa(len(body)), headerValuesByName(common.GetHeaderMutation().GetSetHeaders())["content-length"])
	require.NotContains(t, string(body), "private-principal")
	require.NotContains(t, string(body), "private-session")
	lease := gjson.GetBytes(body, "kv_hints.actions.0.payload.lease_id").String()
	require.Len(t, lease, 64)
	receipt, err := json.Marshal(ctx.RetentionOutcome)
	require.NoError(t, err)
	require.NotContains(t, string(receipt), lease)
	require.NotContains(t, string(receipt), "private")
	require.Equal(t, retention.StatusTranslated, ctx.RetentionOutcome.Status)
	semantic, err := json.Marshal(ctx.SemanticRequest)
	require.NoError(t, err)
	require.NotContains(t, string(semantic), "kv_hints")
}

func TestRetentionCPUScopedRenewal(t *testing.T) {
	r := routingTestRouter("worker")
	ctx := routingTestContext(llmprotocol.OpenAIChatV1, testNeutralRequest("worker", "private text"))
	installCPUHints(t, r, ctx, "worker")
	d, err := r.resolveProviderDispatch("worker", "", false)
	require.NoError(t, err)
	const input = `{"messages":[{"role":"user","content":"one"}],"session_id":"caller"}`
	send := func(body string) gjson.Result {
		t.Helper()
		encoded := r.dispatchRetention(t.Context(), ctx, d, []byte(body))
		require.Equal(t, retention.StatusTranslated, ctx.RetentionOutcome.Status)
		require.Equal(t, "caller", gjson.GetBytes(encoded, "session_id").String())
		return gjson.GetBytes(encoded, "kv_hints")
	}
	const lease = "actions.0.payload.lease_id"
	first := send(input)
	require.Len(t, first.Get(lease).String(), 64)
	for _, next := range []gjson.Result{
		send(input), // Retry.
		send(`{"messages":[{"role":"user","content":"two"}],"session_id":"caller"}`),
	} {
		require.Equal(t, first.Get(lease).String(), next.Get(lease).String())
		require.NotEqual(t, first.Get("message_id").String(), next.Get("message_id").String())
		require.NotEqual(t, first.Get("actions.0.action_id").String(), next.Get("actions.0.action_id").String())
	}
	ctx.AuthenticatedPrincipal = "another-principal"
	require.NotEqual(t, first.Get(lease).String(), send(input).Get(lease).String())
	ctx.AuthenticatedPrincipal = "private-principal"
	target := RetentionTarget{Endpoint: d.backendName, Address: d.backendAddress, Model: d.effectiveBackendModel()}
	other := target
	other.Model = "another-model"
	r.RetentionAdapters[other] = r.RetentionAdapters[target]
	d.backendModel = other.Model
	require.NotEqual(t, first.Get(lease).String(), send(input).Get(lease).String())

	applyDecisionRetention(nil, ctx)
	require.JSONEq(t, input, string(r.dispatchRetention(t.Context(), ctx, d, []byte(input))))
	require.Nil(t, ctx.RetentionOutcome)
}

func TestRetentionCPUFallbackSuccessIsNotAcknowledgement(t *testing.T) {
	router, _ := setupFallbackTestRouter(t, fallback.DefaultEnabledPolicy())
	const candidate = "model-fallback-1"
	ctx := testFallbackRequestContext("model-primary", []string{"model-primary", candidate})
	installCPUHints(t, router, ctx, candidate)
	ctx.Retention.Drop = retBool(true)
	ctx.UpstreamStatusCode = 503
	var captured []byte
	router.fallbackCaller = func(_ context.Context, _ string, body []byte, _ map[string]string) ([]byte, int, error) {
		captured = body
		return []byte(`{"id":"chatcmpl-test","object":"chat.completion","created":1700000000,"model":"model-fallback-1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`), 200, nil
	}
	resp := router.handleUpstreamTransportError([]byte("upstream 503"), ctx)
	require.NotNil(t, resp.GetImmediateResponse())
	require.Equal(t, "cpu.invalidate", gjson.GetBytes(captured, "kv_hints.actions.0.action_type").String())
	require.JSONEq(t, `{"scope":"request"}`, gjson.GetBytes(captured, "kv_hints.actions.0.payload").Raw)
	require.Equal(t, retention.StatusTranslated, ctx.RetentionOutcome.Status)
	require.Nil(t, ctx.RetentionOutcome.Acknowledged)
	require.Nil(t, ctx.RetentionOutcome.Observed)
}
