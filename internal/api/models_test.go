package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// An admin sets the provider; a kept key stays, another provider's goes.
func TestSetModels(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	// An agent gets budgetReached even then: it tells that usage counts.
	if code, body := h.do("GET", "/v0/models", "agent", nil); code != 200 || field(body, "configured") != false || field(body, "budgetReached") != "" {
		t.Fatalf("before: %d %v", code, body)
	}
	// An agent only proposes it, without the key (E-202).
	if code, _ := h.do("PUT", "/v0/models", "agent", map[string]any{"apiKey": "k1"}); code != 400 {
		t.Errorf("agent sends the key: %d", code)
	}
	h.server.CheckModels = func(context.Context, cell.ModelProvider) error { return errors.New("refused the key (401)") }
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"apiKey": "k1"}); code != 400 {
		t.Errorf("failed check: %d", code)
	}
	checks := 0
	h.server.CheckModels = func(context.Context, cell.ModelProvider) error { checks++; return nil }
	// A cell- name is one the cell runs: a hosted model under it would be
	// counted free and never reached (E-230).
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"provider": "openai", "baseUrl": "https://models.example.com/v1", "model": "cell-support"}); code != 400 || checks != 0 {
		t.Errorf("hosted cell- model: %d", code)
	}
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"apiKey": "k1"}); code != 200 || field(body, "model") != cell.DefaultModel || field(body, "apiKey") != nil {
		t.Fatalf("set: %d %v", code, body)
	}
	secret := func() corev1.Secret {
		var s corev1.Secret
		if err := h.kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.ModelSettings}, &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	settings := func() map[string][]byte { return secret().Data }
	if d := settings(); string(d["apiKey"]) != "k1" || string(d["provider"]) != "anthropic" {
		t.Errorf("settings %v", d)
	}
	// What the operator would tell.
	status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsStatus}, Data: map[string]string{cell.ModelsStatusKey: `{"configured":true,"provider":"anthropic","model":"claude-opus-5-5"}`, cell.ModelsVersionKey: secret().ResourceVersion}}
	if err := h.kube.Create(ctx, status); err != nil {
		t.Fatal(err)
	}
	// The open model's name answers only while the cell is the provider.
	var agent cellv1.Agent
	setModel := func(m string) {
		t.Helper()
		if err := h.kube.Get(ctx, client.ObjectKey{Name: "ops"}, &agent); err != nil {
			t.Fatal(err)
		}
		agent.Spec.Model = m
		if err := h.kube.Update(ctx, &agent); err != nil {
			t.Fatal(err)
		}
	}
	setModel(cell.OpenModel)
	if code, body := h.do("GET", "/v0/models", "agent", nil); code != 200 || field(body, "configured") != false {
		t.Errorf("open model under anthropic: %d %v", code, body)
	}
	// Set on the resource itself, a name no Model can have does not run.
	setModel("cell-qwen/")
	if code, body := h.do("GET", "/v0/models", "agent", nil); code != 200 || field(body, "configured") != false {
		t.Errorf("no Model's name: %d %v", code, body)
	}
	setModel("")
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"model": "claude-sonnet-5-5"}); code != 200 || checks != 1 {
		t.Errorf("keep key: %d, %d checks", code, checks)
	}
	if d := settings(); string(d["apiKey"]) != "k1" || string(d["model"]) != "claude-sonnet-5-5" {
		t.Errorf("kept %v", d)
	}
	// No address is Anthropic's own: a limit alone keeps the key.
	status.Data = map[string]string{cell.ModelsStatusKey: `{"configured":true,"provider":"anthropic","baseUrl":"https://api.anthropic.com","model":"claude-sonnet-5-5"}`, cell.ModelsVersionKey: secret().ResourceVersion}
	if err := h.kube.Update(ctx, status); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"model": "claude-sonnet-5-5", "tokensPerHour": 30}); code != 200 || checks != 1 || string(settings()["apiKey"]) != "k1" {
		t.Errorf("limit only: %d %v, %d checks", code, body, checks)
	}
	// The status lags behind: another provider was set since. Its key must
	// not go to the one the status still tells.
	other := secret()
	other.Data = map[string][]byte{"provider": []byte("anthropic"), "baseUrl": []byte("https://other.example.com"), "apiKey": []byte("k2"), "model": []byte("m")}
	if err := h.kube.Update(ctx, &other); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"model": "claude-sonnet-5-5"}); code != 409 {
		t.Errorf("keep on a stale status: %d", code)
	}
	if d := settings(); string(d["baseUrl"]) != "https://other.example.com" || string(d["apiKey"]) != "k2" {
		t.Errorf("stale keep wrote %v", d)
	}
	// The Anthropic address is given without /v1; the gateway adds it.
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"baseUrl": "https://api.anthropic.com/v1/", "apiKey": "k3"}); code != 200 || field(body, "baseUrl") != "https://api.anthropic.com" {
		t.Errorf("anthropic address: %d %v", code, body)
	}
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"baseUrl": "https://elsewhere.example.com"}); code != 400 {
		t.Errorf("kept key to a new address: %d", code)
	}
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"provider": "openai", "model": "qwen3"}); code != 400 {
		t.Errorf("openai without baseUrl: %d", code)
	}
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"provider": "openai", "baseUrl": "http://llm.app-models.svc/v1/", "model": "qwen3"}); code != 200 {
		t.Errorf("openai: %d", code)
	}
	if d := settings(); d["apiKey"] != nil || string(d["baseUrl"]) != "http://llm.app-models.svc/v1" {
		t.Errorf("another provider's key stays: %v", d)
	}
	// A key given to the saved provider, before the operator tells it, stays
	// with a limit alone: the saved provider counts, not the one told.
	checks = 0
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"provider": "openai", "baseUrl": "http://llm.app-models.svc/v1/", "model": "qwen3", "apiKey": "k4"}); code != 200 || checks != 1 {
		t.Errorf("key to the saved provider: %d, %d checks", code, checks)
	}
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"provider": "openai", "baseUrl": "http://llm.app-models.svc/v1/", "model": "qwen3", "tokensPerHour": 30}); code != 200 || checks != 1 || string(settings()["apiKey"]) != "k4" {
		t.Errorf("limit on the saved provider: %d %v, %d checks, %v", code, body, checks, settings())
	}

	// The open model in the cell (E-211) takes no address, key or other
	// model, and nothing to check.
	for _, req := range []map[string]any{{"provider": "cell", "apiKey": "k"}, {"provider": "cell", "baseUrl": "http://x/v1"}, {"provider": "cell", "model": "qwen3"}} {
		if code, _ := h.do("PUT", "/v0/models", "admin", req); code != 400 {
			t.Errorf("%v: %d", req, code)
		}
	}
	// An agent's model of its own refuses it, also on a first setup.
	status.Data = map[string]string{cell.ModelsStatusKey: `{"configured":false}`}
	if err := h.kube.Update(ctx, status); err != nil {
		t.Fatal(err)
	}
	var ops cellv1.Agent
	if err := h.kube.Get(ctx, client.ObjectKey{Name: "ops"}, &ops); err != nil {
		t.Fatal(err)
	}
	ops.Spec.Model = "gpt-6"
	if err := h.kube.Update(ctx, &ops); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"provider": "cell"}); code != 400 {
		t.Errorf("cell with an agent's own model: %d", code)
	}
	// A model the cell runs stays with any provider (E-230).
	ops.Spec.Model = "cell-qwen"
	if err := h.kube.Update(ctx, &ops); err != nil {
		t.Fatal(err)
	}
	checks = 0
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"provider": "cell"}); code != 200 || checks != 0 || field(body, "model") != cell.OpenModel || field(body, "configured") != false || field(body, "pending") != true {
		t.Errorf("cell: %d %v, %d checks", code, body, checks)
	}
	if code, body := h.do("PATCH", "/v0/agents/ops", "admin", map[string]any{"model": "cell-gemma"}); code != 200 {
		t.Errorf("a model of the cell's own: %d %v", code, body)
	}
	if code, _ := h.do("PATCH", "/v0/agents/ops", "admin", map[string]any{"model": "gpt-6"}); code != 400 {
		t.Errorf("a hosted model with the open one: %d", code)
	}
	if code, _ := h.do("PATCH", "/v0/agents/ops", "admin", map[string]any{"model": "cell-gemma/"}); code != 400 {
		t.Errorf("no Model's name: %d", code)
	}
	// An agent on such a model waits for it, not for the provider.
	if code, body := h.do("GET", "/v0/models", "agent", nil); code != 200 || field(body, "configured") != false || field(body, "pending") != nil {
		t.Errorf("its model not there: %d %v", code, body)
	}
	// One that still downloads is pending: a running task waits for it.
	gemma := &cellv1.Model{ObjectMeta: metav1.ObjectMeta{Name: "gemma"}}
	if err := h.kube.Create(ctx, gemma); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("GET", "/v0/models", "agent", nil); code != 200 || field(body, "configured") != false || field(body, "pending") != true {
		t.Errorf("its model downloads: %d %v", code, body)
	}
	gemma.Status.Ready = 1
	if err := h.kube.Update(ctx, gemma); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("GET", "/v0/models", "agent", nil); code != 200 || field(body, "configured") != true || field(body, "pending") != nil || field(body, "agentModel") != "cell-gemma" {
		t.Errorf("its model answers: %d %v", code, body)
	}
	if err := h.kube.Get(ctx, client.ObjectKey{Name: "ops"}, &ops); err != nil {
		t.Fatal(err)
	}
	ops.Spec.Model = ""
	if err := h.kube.Update(ctx, &ops); err != nil {
		t.Fatal(err)
	}
	// Until the operator tells it, the cell tells the saved provider, not
	// yet configured: an agent waits for it instead of reaching the one
	// before.
	if code, body := h.do("GET", "/v0/models", "admin", nil); code != 200 || field(body, "provider") != "cell" || field(body, "configured") != false || field(body, "pending") != true {
		t.Errorf("saved, not told: %d %v", code, body)
	}
	// The operator tells an earlier save meanwhile: still the saved one.
	status.Data = map[string]string{cell.ModelsStatusKey: `{"configured":true,"provider":"anthropic","model":"claude-opus-5-5"}`, cell.ModelsVersionKey: "1"}
	if err := h.kube.Update(ctx, status); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("GET", "/v0/models", "admin", nil); code != 200 || field(body, "provider") != "cell" || field(body, "pending") != true {
		t.Errorf("saved, an earlier one told: %d %v", code, body)
	}
	if d := settings(); string(d["provider"]) != "cell" || d["apiKey"] != nil || d["baseUrl"] != nil {
		t.Errorf("cell settings %v", d)
	}
	// Another write replaces the save (the installer's, say) and the
	// operator tells it: that one counts, no longer pending.
	boot := secret()
	boot.Data = map[string][]byte{"provider": []byte("anthropic"), "apiKey": []byte("k5"), "model": []byte("claude-opus-5-5")}
	if err := h.kube.Update(ctx, &boot); err != nil {
		t.Fatal(err)
	}
	status.Data = map[string]string{cell.ModelsStatusKey: `{"configured":true,"provider":"anthropic","model":"claude-opus-5-5"}`, cell.ModelsVersionKey: secret().ResourceVersion}
	if err := h.kube.Update(ctx, status); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("GET", "/v0/models", "admin", nil); code != 200 || field(body, "provider") != "anthropic" || field(body, "pending") == true {
		t.Errorf("a later write told: %d %v", code, body)
	}
	// Its agents take no model of their own.
	status.Data = map[string]string{cell.ModelsStatusKey: `{"configured":true,"provider":"cell","model":"cell-qwen3-4b-instruct-2507"}`, cell.ModelsVersionKey: secret().ResourceVersion}
	if err := h.kube.Update(ctx, status); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("PATCH", "/v0/agents/ops", "admin", map[string]any{"model": "qwen3"}); code != 400 || !strings.Contains(field(body, "error").(string), "open model") {
		t.Errorf("own model under cell: %d %v", code, body)
	}
	// Saved again while it runs: not a kept key, and pending until the
	// operator tells the save, since the gateway may run another provider
	// saved in between (the fake client writes even an unchanged save).
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"provider": "cell"}); code != 200 || field(body, "configured") != false || field(body, "pending") != true {
		t.Errorf("cell again: %d %v", code, body)
	}
	if p, ok := (Budget{Prices: map[string]Price{cell.OpenModel: {Input: 1}}}).price(cell.OpenModel); !ok || p != (Price{}) {
		t.Errorf("the open model costs %v %v", p, ok)
	}
	// An agent on the open model keeps it only while a Model runs it.
	setModel(cell.OpenModel)
	anthropic := map[string]any{"provider": "anthropic", "apiKey": "k6", "model": "claude-sonnet-5-5"}
	if code, body := h.do("PUT", "/v0/models", "admin", anthropic); code != 400 || !strings.Contains(field(body, "error").(string), "ops") {
		t.Errorf("leaving the open model: %d %v", code, body)
	}
	if err := h.kube.Create(ctx, &cellv1.Model{ObjectMeta: metav1.ObjectMeta{Name: strings.TrimPrefix(cell.OpenModel, cell.LocalModelPrefix)}}); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("PUT", "/v0/models", "admin", anthropic); code != 200 {
		t.Errorf("a Model runs the open model: %d %v", code, body)
	}
}

// The check lists models where the gateway sends: the Anthropic API under
// /v1, an OpenAI-compatible one under its own address.
func TestCheckModels(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.Header.Get("x-api-key") == "bad" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	if err := checkModels(ctx, cell.ModelProvider{Provider: cell.ProviderAnthropic, BaseURL: srv.URL, APIKey: "k"}); err != nil {
		t.Error(err)
	}
	if err := checkModels(ctx, cell.ModelProvider{Provider: cell.ProviderOpenAI, BaseURL: srv.URL + "/v1"}); err != nil {
		t.Error(err)
	}
	if err := checkModels(ctx, cell.ModelProvider{Provider: cell.ProviderAnthropic, BaseURL: srv.URL, APIKey: "bad"}); err == nil {
		t.Error("a refused key passes")
	}
	if len(paths) != 3 || paths[0] != "/v1/models" || paths[1] != "/v1/models" {
		t.Errorf("paths %v", paths)
	}
}

// Usage sums the gateway's token counts per account; the limit is stored
// and 0 takes it away.
func TestModelsUsageAndLimit(t *testing.T) {
	metrics, err := os.ReadFile("testdata/gateway-metrics.txt")
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(metrics) }))
	defer gw.Close()
	h := newHarness(t)
	h.server.ModelsMetrics = gw.URL
	if code, _ := h.do("GET", "/v0/models/usage", "agent", nil); code != 403 {
		t.Errorf("agent reads usage: %d", code)
	}
	code, body := h.do("GET", "/v0/models/usage", "admin", nil)
	want := `[{"account":"app-wiki","inputTokens":40,"outputTokens":7},{"account":"cell-agent","inputTokens":120,"outputTokens":21}]`
	if got, _ := json.Marshal(field(body, "accounts")); code != 200 || string(got) != want {
		t.Errorf("usage: %d %s", code, got)
	}

	h.server.CheckModels = func(context.Context, cell.ModelProvider) error { return nil }
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"apiKey": "k1", "tokensPerHour": -5}); code != 400 {
		t.Errorf("negative limit: %d", code)
	}
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"apiKey": "k1", "tokensPerHour": 50000}); code != 200 || field(body, "tokensPerHour") != float64(50000) {
		t.Errorf("limit: %d %v", code, body)
	}
	var s corev1.Secret
	key := client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.ModelSettings}
	if err := h.kube.Get(context.Background(), key, &s); err != nil || string(s.Data["tokensPerHour"]) != "50000" {
		t.Fatalf("stored %v %v", s.Data, err)
	}
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"apiKey": "k2"}); code != 200 {
		t.Errorf("no limit: %d", code)
	}
	if err := h.kube.Get(context.Background(), key, &s); err != nil || s.Data["tokensPerHour"] != nil {
		t.Errorf("limit stays %v %v", s.Data, err)
	}
}

// A cut-off sample is an error, not a crash.
func TestTokenUsageUnreadable(t *testing.T) {
	for _, in := range []string{
		`agentgateway_gen_ai_client_token_usage_sum{account="a",gen_ai_token_type="input"} `,
		`agentgateway_gen_ai_client_token_usage_sum{account="a",gen_ai_token_type="input"`,
		`agentgateway_gen_ai_client_token_usage_sum{account="a",gen_ai_token_type="input"} x`,
	} {
		if _, err := tokenSeries(strings.NewReader(in)); err == nil {
			t.Errorf("no error for %q", in)
		}
	}
}
