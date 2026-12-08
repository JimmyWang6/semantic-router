package extensiontest

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	ext "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"gopkg.in/yaml.v2"

	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/classification"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/config"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/configschema"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/configsnapshot"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/dsl"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/extproc"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/gateway"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/routing"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/services"
	"github.com/vllm-project/semantic-router/src/semantic-router/pkg/upstream"
)

const prefixType = "test_prefix"

type prefixSignal struct {
	Prefix string `yaml:"prefix" json:"prefix"`
	Tenant string `yaml:"tenant,omitempty" json:"tenant,omitempty"`
	Wait   bool   `yaml:"wait,omitempty" json:"wait,omitempty"`
}

func (p *prefixSignal) Evaluate(ctx context.Context, input *classification.SignalInput) (bool, float64, error) {
	if p.Wait {
		<-ctx.Done()
		return false, 0, ctx.Err()
	}
	tenant := input.Headers["x-test-tenant"]
	if tenant == "" {
		tenant = input.Metadata["tenant"]
	}
	matched := strings.HasPrefix(input.Text, p.Prefix) && tenant == p.Tenant
	if matched {
		input.MatchLabel("allowed", .8)
	}
	return matched, .9, ctx.Err()
}

func init() {
	err := config.RegisterSignal(config.NewSignalType(
		config.SignalCatalogEntry{
			Type: prefixType, Collection: prefixType, DisplayName: "Test Prefix",
			ObservationKey: "test_prefix_matches", DecisionReferenceable: true,
			ReferenceQualifier: config.SignalReferenceQualifierLabel,
		},
		config.SignalOptions[prefixSignal]{
			Strict: true,
			Defaults: func(p *prefixSignal) {
				if p.Tenant == "" {
					p.Tenant = "canary"
				}
			},
			Validate: func(p *prefixSignal) error {
				if p.Prefix == "" {
					return errors.New("prefix is required")
				}
				return nil
			},
			Labels: func(*prefixSignal) []string { return []string{"allowed"} },
		},
	))
	if err != nil {
		panic(err)
	}
}

func prefixDocument(backend string) string {
	return `version: v0.5
listeners:
  - name: http-8899
    address: 127.0.0.1
    port: 8899
providers:
  defaults:
    model: a
  models:
    - {name: a, backend_refs: [{endpoint: "` + strings.TrimPrefix(backend, "http://") + `", protocol: http, provider: vllm}]}
    - {name: b, backend_refs: [{endpoint: "` + strings.TrimPrefix(backend, "http://") + `", protocol: http, provider: vllm}]}
recipes:
  - name: default
    signals:
      test_prefix:
        - {name: greeting, prefix: hello}
    decisions:
      - name: greet
        rules:
          type: test_prefix
          name: greeting
          label: allowed
        modelRefs:
          - model: b
`
}

func TestExternalSignalContract(t *testing.T) {
	source := prefixDocument("http://127.0.0.1:1")
	badRules := []struct{ before, after, want string }{
		{"prefix: hello", `prefix: ""`, "prefix is required"},
		{"prefix: hello", "prefix: hello, unexpected: true", `unknown field "unexpected"`},
		{"test_prefix:", "test_prefx:", `did you mean "test_prefix"`},
		{"name: greeting\n          label", "name: other\n          label", `not declared in this recipe`},
		{"label: allowed", "label: absent", `has no label "absent"`},
	}
	for _, tc := range badRules {
		t.Run(tc.want, func(t *testing.T) {
			_, err := config.ParseYAMLBytes([]byte(strings.Replace(source, tc.before, tc.after, 1)))
			require.ErrorContains(t, err, tc.want)
		})
	}
	cfg, err := config.ParseYAMLBytes([]byte(source))
	require.NoError(t, err)
	exported, err := yaml.Marshal(config.CanonicalConfigFromRouterConfig(cfg))
	require.NoError(t, err)
	reloaded, err := config.ParseYAMLBytes(exported)
	require.NoError(t, err)
	rules, err := reloaded.Signals.ExtensionSignalRules()
	require.NoError(t, err)
	require.Len(t, rules, 1)
	require.Equal(t, &prefixSignal{Prefix: "hello", Tenant: "canary"}, rules[0].Payload)

	emitted, err := dsl.Decompile(reloaded)
	require.NoError(t, err)
	compiled, problems := dsl.EmitRoutingYAML(emitted)
	require.Empty(t, problems)
	fragment, err := config.ParseRoutingYAMLBytes(compiled)
	require.NoError(t, err)
	require.Equal(t, reloaded.Signals.Extensions, fragment.Signals.Extensions)

	sourceSchema, err := configschema.GenerateFromSource("../../../..")
	require.NoError(t, err)
	require.Contains(t, string(sourceSchema), "#/$defs/ExtensionSignal_"+prefixType)
	schema, err := configschema.Render(configschema.ViewOptions{View: configschema.ViewSurface, SurfaceKind: "signal", SurfaceName: prefixType})
	require.NoError(t, err)
	require.Contains(t, string(schema.Body), `"prefix"`)
	require.Contains(t, string(schema.Body), `"name"`)
	index, err := configschema.Render(configschema.ViewOptions{})
	require.NoError(t, err)
	require.Contains(t, string(index.Body), `"signal_extensions"`)

	changed, err := config.ParseYAMLBytes([]byte(strings.Replace(source, "prefix: hello", "prefix: goodbye", 1)))
	require.NoError(t, err)
	require.NotEqual(t, signalSnapshotKey(t, cfg), signalSnapshotKey(t, changed))
}

func TestExternalSignalBudgetAndObservations(t *testing.T) {
	source := prefixDocument("http://127.0.0.1:1")
	cfg, err := config.ParseYAMLBytes([]byte(source))
	require.NoError(t, err)
	classifier, err := classification.NewClassifier(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, classifier.Close()) })

	observation, err := services.NewClassificationService(classifier, cfg).ClassifyIntentForEval(t.Context(), services.IntentRequest{
		Text: "hello there", Metadata: map[string]string{"tenant": "canary"},
	})
	require.NoError(t, err)
	encoded, err := json.Marshal(observation)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"test_prefix_matches":["greeting","greeting:allowed"]`)

	slow := strings.Replace(source, "prefix: hello", "prefix: hello, wait: true", 1)
	cfg, err = config.ParseYAMLBytes([]byte(slow + "global:\n  model_catalog:\n    signal_timeout_ms: 30\n"))
	require.NoError(t, err)
	slowClassifier, err := classification.NewClassifier(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, slowClassifier.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	result, err := slowClassifier.EvaluateAllSignalsWithHeaders(classification.SignalEvaluationInput{
		Text: "hello there", RequestFacts: classification.RequestFacts{Context: ctx},
	})
	require.NoError(t, err)
	require.NoError(t, ctx.Err(), "the shared signal budget should expire before the request")
	require.Empty(t, result.Extensions[prefixType])
	require.Equal(t, "extension_signal_evaluation_failed", result.SignalErrors[prefixType+":greeting"])
}

func signalSnapshotKey(t *testing.T, cfg *config.RouterConfig) string {
	t.Helper()
	manager := configsnapshot.NewManager(configsnapshot.Options{})
	snapshot, err := manager.Install(t.Context(), configsnapshot.Update{
		Origin: configsnapshot.Origin{Source: configsnapshot.SourceStartup}, Config: cfg,
	})
	require.NoError(t, err)
	return snapshot.ComponentKey(configsnapshot.ComponentSignals)
}

func TestExternalSignalRoutesInBothGateways(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Test-Selected", r.Header.Get("X-Vsr-Route-Model"))
		_, _ = w.Write([]byte(completion))
	}))
	defer backend.Close()
	router, err := extproc.NewOpenAIRouter(writeDocument(t, prefixDocument(backend.URL)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, router.Close()) })

	t.Run("standalone", func(t *testing.T) {
		set, err := upstream.Build(router.Config, upstream.Options{})
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, set.Close(ctx))
		})
		handler, err := gateway.NewHandler(gateway.Options{
			Serving: gateway.Static(gateway.Serving{
				Engine: routing.NewEngine(extproc.NewRouterService(router), routing.DefaultOptions), Upstream: set,
			}),
			Listener: "http-8899",
		})
		require.NoError(t, err)
		testSignalRoutingCases(t, func(t *testing.T, tenant string) string {
			request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(prefixRequest))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-Test-Tenant", tenant)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			return response.Header().Get("X-Test-Selected")
		})
	})

	t.Run("extproc", func(t *testing.T) {
		listener := bufconn.Listen(1 << 20)
		server := grpc.NewServer()
		ext.RegisterExternalProcessorServer(server, extproc.NewRouterService(router))
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(server.Stop)
		connection, err := grpc.NewClient("passthrough:///extproc",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
			grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, connection.Close()) })
		testSignalRoutingCases(t, func(t *testing.T, tenant string) string {
			return extprocSignalRoute(t, ext.NewExternalProcessorClient(connection), tenant)
		})
	})
}

const prefixRequest = `{"model":"vllm-sr/auto","messages":[{"role":"user","content":"hello there"}]}`

func testSignalRoutingCases(t *testing.T, route func(*testing.T, string) string) {
	t.Helper()
	t.Run("matches text and header", func(t *testing.T) {
		require.Equal(t, "b", route(t, "canary"))
	})
	t.Run("does not match a different tenant", func(t *testing.T) {
		require.Equal(t, "a", route(t, "other"))
	})
}

func extprocSignalRoute(t *testing.T, client ext.ExternalProcessorClient, tenant string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stream, err := client.Process(ctx)
	require.NoError(t, err)
	defer func() { _ = stream.CloseSend() }()
	headers := []*core.HeaderValue{
		{Key: ":method", RawValue: []byte(http.MethodPost)},
		{Key: ":path", RawValue: []byte("/v1/chat/completions")},
		{Key: ":authority", RawValue: []byte("router.test")},
		{Key: ":scheme", RawValue: []byte("http")},
		{Key: "content-type", RawValue: []byte("application/json")},
		{Key: "x-test-tenant", RawValue: []byte(tenant)},
	}
	require.NoError(t, stream.Send(&ext.ProcessingRequest{Request: &ext.ProcessingRequest_RequestHeaders{
		RequestHeaders: &ext.HttpHeaders{Headers: &core.HeaderMap{Headers: headers}},
	}}))
	_, err = stream.Recv()
	require.NoError(t, err)
	require.NoError(t, stream.Send(&ext.ProcessingRequest{Request: &ext.ProcessingRequest_RequestBody{
		RequestBody: &ext.HttpBody{Body: []byte(prefixRequest), EndOfStream: true},
	}}))
	response, err := stream.Recv()
	require.NoError(t, err)
	common := response.GetRequestBody().GetResponse()
	require.NotNil(t, common, response.String())
	for _, header := range common.GetHeaderMutation().GetSetHeaders() {
		if entry := header.GetHeader(); entry.GetKey() == "x-vsr-route-model" {
			return string(entry.GetRawValue())
		}
	}
	var body struct{ Model string }
	require.NoError(t, json.Unmarshal(common.GetBodyMutation().GetBody(), &body))
	return body.Model
}
