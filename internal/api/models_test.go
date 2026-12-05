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

// An admin sets providers by name; a kept key stays, another provider's
// goes; the order decides which serves the cell's model (E-280).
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
	// counted free and never reached (E-230). A provider's name never
	// looks like one of the cell's.
	for _, req := range []map[string]any{{"provider": "openai", "baseUrl": "https://models.example.com/v1", "model": "cell-support"},
		{"name": "cellar", "apiKey": "k"}, {"name": "default", "apiKey": "k"}, {"name": "a/b", "apiKey": "k"}} {
		if code, _ := h.do("PUT", "/v0/models", "admin", req); code != 400 || checks != 0 {
			t.Errorf("%v: %d", req, code)
		}
	}
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"apiKey": "k1"}); code != 200 || field(body, "model") != "anthropic/"+cell.DefaultModel || field(body, "apiKey") != nil {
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
	if d := settings(); string(d["anthropic.apiKey"]) != "k1" || string(d["anthropic.provider"]) != "anthropic" || string(d["order"]) != "anthropic" {
		t.Errorf("settings %v", d)
	}
	// What the operator would tell.
	tell := func(v cell.ModelsView) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsStatus}}
		err = h.kube.Get(ctx, client.ObjectKeyFromObject(status), status)
		status.Data = map[string]string{cell.ModelsStatusKey: string(raw), cell.ModelsVersionKey: secret().ResourceVersion}
		if err == nil {
			err = h.kube.Update(ctx, status)
		} else {
			err = h.kube.Create(ctx, status)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	told := func() {
		t.Helper()
		v := cell.ReadModels(settings()).View()
		v.Configured = true
		tell(v)
	}
	told()
	// The open model's name answers only while a provider runs it.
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
	// Set on the resource itself, a name no Model can have does not run,
	// nor a model of a provider not set.
	for _, m := range []string{"cell-qwen/", "gone/m"} {
		setModel(m)
		if code, body := h.do("GET", "/v0/models", "agent", nil); code != 200 || field(body, "configured") != false {
			t.Errorf("%s: %d %v", m, code, body)
		}
	}
	setModel("")
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"model": "claude-sonnet-5-5"}); code != 200 || checks != 1 {
		t.Errorf("keep key: %d, %d checks", code, checks)
	}
	if d := settings(); string(d["anthropic.apiKey"]) != "k1" || string(d["anthropic.model"]) != "claude-sonnet-5-5" {
		t.Errorf("kept %v", d)
	}
	told()
	// The status lags behind: another address was set since. Its key must
	// not go to the one the status still tells.
	other := secret()
	other.Data["anthropic.baseUrl"], other.Data["anthropic.apiKey"] = []byte("https://other.example.com"), []byte("k2")
	if err := h.kube.Update(ctx, &other); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"model": "claude-sonnet-5-5"}); code != 409 {
		t.Errorf("keep on a stale status: %d", code)
	}
	if d := settings(); string(d["anthropic.baseUrl"]) != "https://other.example.com" || string(d["anthropic.apiKey"]) != "k2" {
		t.Errorf("stale keep wrote %v", d)
	}
	told()
	// The Anthropic address is given without /v1; the gateway adds it.
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"baseUrl": "https://api.anthropic.com/v1/", "apiKey": "k3"}); code != 200 || field(nth(field(body, "providers"), 0), "baseUrl") != "https://api.anthropic.com" {
		t.Errorf("anthropic address: %d %v", code, body)
	}
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"baseUrl": "https://elsewhere.example.com"}); code != 400 {
		t.Errorf("kept key to a new address: %d", code)
	}
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"name": "spare", "provider": "openai", "model": "qwen3"}); code != 400 {
		t.Errorf("openai without baseUrl: %d", code)
	}
	// A second provider comes last; it has a key of its own.
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"name": "spare", "provider": "openai", "baseUrl": "http://llm.app-models.svc/v1/", "model": "qwen3"}); code != 200 ||
		field(body, "model") != "anthropic/claude-opus-5-5" || field(nth(field(body, "providers"), 1), "name") != "spare" || field(body, "pending") != true {
		t.Errorf("openai: %d %v", code, body)
	}
	if d := settings(); d["spare.apiKey"] != nil || string(d["spare.baseUrl"]) != "http://llm.app-models.svc/v1" || string(d["order"]) != "anthropic spare" || string(d["anthropic.apiKey"]) != "k3" {
		t.Errorf("second provider: %v", d)
	}
	told()

	// The order, the model for long conversations and the limit.
	routing := func(req map[string]any) (int, any) { return h.do("PUT", "/v0/models/routing", "admin", req) }
	for _, bad := range []map[string]any{{"order": []string{"spare"}}, {"order": []string{"spare", "spare"}}, {"order": []string{"spare", "nobody"}},
		{"longContext": map[string]any{"model": "nobody/m", "tokens": 1000}}, {"longContext": map[string]any{"model": "spare/m", "tokens": 0}}, {"tokensPerHour": -5}} {
		if code, _ := routing(bad); code != 400 {
			t.Errorf("%v: %d", bad, code)
		}
	}
	if code, body := routing(map[string]any{"order": []string{"spare", "anthropic"}, "tokensPerHour": 30, "longContext": map[string]any{"model": "anthropic/claude-big", "tokens": 1000000}}); code != 200 ||
		field(body, "model") != "spare/qwen3" || field(body, "longContext", "model") != "anthropic/claude-big" {
		t.Errorf("routing: %d %v", code, body)
	}
	if d := settings(); string(d["order"]) != "spare anthropic" || string(d["tokensPerHour"]) != "30" || string(d["longContext.tokens"]) != "1000000" || string(d["anthropic.apiKey"]) != "k3" {
		t.Errorf("routing stored %v", d)
	}
	told()

	// An agent's model names its provider; while it does, the provider
	// stays where it is.
	if code, _ := h.do("PATCH", "/v0/agents/ops", "admin", map[string]any{"model": "gpt-6"}); code != 400 {
		t.Errorf("a model of no provider: %d", code)
	}
	if code, body := h.do("PATCH", "/v0/agents/ops", "admin", map[string]any{"model": "spare/vendor/m"}); code != 200 {
		t.Errorf("a provider's model: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/models", "agent", nil); code != 200 || field(body, "configured") != true || field(body, "agentModel") != "spare/vendor/m" {
		t.Errorf("agent on spare: %d %v", code, body)
	}
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"name": "spare", "provider": "openai", "baseUrl": "https://elsewhere.example.com/v1", "model": "qwen3"}); code != 400 || !strings.Contains(field(body, "error").(string), "ops") {
		t.Errorf("moving a provider in use: %d %v", code, body)
	}
	if code, _ := h.do("DELETE", "/v0/models/providers/spare", "admin", nil); code != 400 {
		t.Errorf("removing a provider in use: %d", code)
	}
	// A task asks for a model of its own; its agent gets that one.
	if code, _ := h.do("POST", "/v0/tasks", "admin", map[string]any{"kind": "ask", "input": "hi", "model": "nobody/m"}); code != 400 {
		t.Errorf("a task on no provider: %d", code)
	}
	code, body := h.do("POST", "/v0/tasks", "admin", map[string]any{"kind": "ask", "input": "hi", "model": "anthropic/claude-haiku-5-5"})
	if code != 201 || field(body, "model") != "anthropic/claude-haiku-5-5" {
		t.Fatalf("task with a model: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/models?task="+field(body, "name").(string), "agent", nil); code != 200 || field(body, "agentModel") != "anthropic/claude-haiku-5-5" {
		t.Errorf("the task's model: %d %v", code, body)
	}
	setModel("")
	if code, _ := h.do("DELETE", "/v0/models/providers/nobody", "admin", nil); code != 404 {
		t.Errorf("removing no provider: %d", code)
	}
	if code, body := h.do("DELETE", "/v0/models/providers/spare", "admin", nil); code != 200 || field(body, "model") != "anthropic/claude-opus-5-5" {
		t.Errorf("remove: %d %v", code, body)
	}
	if d := settings(); string(d["order"]) != "anthropic" || d["spare.provider"] != nil || d["spare.baseUrl"] != nil {
		t.Errorf("removed %v", d)
	}
	told()
	// The long conversations' model names its provider: that one stays.
	if code, _ := h.do("DELETE", "/v0/models/providers/anthropic", "admin", nil); code != 400 {
		t.Errorf("removing the long conversations' provider: %d", code)
	}

	// The open model in the cell (E-211) takes no address, key or other
	// model, and nothing to check; it runs once.
	for _, req := range []map[string]any{{"provider": "cell", "apiKey": "k"}, {"provider": "cell", "baseUrl": "http://x/v1"}, {"provider": "cell", "model": "qwen3"}} {
		if code, _ := h.do("PUT", "/v0/models", "admin", req); code != 400 {
			t.Errorf("%v: %d", req, code)
		}
	}
	checks = 0
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"provider": "cell"}); code != 200 || checks != 0 || field(nth(field(body, "providers"), 1), "name") != "open" || field(nth(field(body, "providers"), 1), "model") != cell.OpenModel {
		t.Errorf("cell: %d %v, %d checks", code, body, checks)
	}
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"name": "again", "provider": "cell"}); code != 400 {
		t.Errorf("the open model twice: %d", code)
	}
	// Until the operator tells it, the cell tells the saved providers, not
	// yet configured: an agent waits for them instead of reaching the ones
	// before.
	if code, body := h.do("GET", "/v0/models", "admin", nil); code != 200 || field(body, "configured") != false || field(body, "pending") != true {
		t.Errorf("saved, not told: %d %v", code, body)
	}
	if p, ok := (Budget{Prices: map[string]Price{cell.OpenModel: {Input: 1}}}).price(cell.OpenModel); !ok || p != (Price{}) {
		t.Errorf("the open model costs %v %v", p, ok)
	}
	told()
	// An agent on the open model keeps it only while a Model runs it.
	setModel(cell.OpenModel)
	if code, body := h.do("DELETE", "/v0/models/providers/open", "admin", nil); code != 400 || !strings.Contains(field(body, "error").(string), "ops") {
		t.Errorf("leaving the open model: %d %v", code, body)
	}
	if err := h.kube.Create(ctx, &cellv1.Model{ObjectMeta: metav1.ObjectMeta{Name: strings.TrimPrefix(cell.OpenModel, cell.LocalModelPrefix)}}); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("DELETE", "/v0/models/providers/open", "admin", nil); code != 200 {
		t.Errorf("a Model runs the open model: %d %v", code, body)
	}
	// An agent on a model the cell runs waits for it, not for the
	// providers.
	setModel("cell-gemma")
	if code, body := h.do("GET", "/v0/models", "agent", nil); code != 200 || field(body, "configured") != false || field(body, "pending") != nil {
		t.Errorf("its model not there: %d %v", code, body)
	}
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
	if code, body := h.do("GET", "/v0/models", "agent", nil); code != 200 || field(body, "configured") != true || field(body, "agentModel") != "cell-gemma" {
		t.Errorf("its model answers: %d %v", code, body)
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
	if code, _ := h.do("PUT", "/v0/models", "admin", map[string]any{"apiKey": "k1"}); code != 200 {
		t.Fatalf("provider: %d", code)
	}
	if code, body := h.do("PUT", "/v0/models/routing", "admin", map[string]any{"tokensPerHour": 50000}); code != 200 || field(body, "tokensPerHour") != float64(50000) {
		t.Errorf("limit: %d %v", code, body)
	}
	var s corev1.Secret
	key := client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.ModelSettings}
	if err := h.kube.Get(context.Background(), key, &s); err != nil || string(s.Data["tokensPerHour"]) != "50000" {
		t.Fatalf("stored %v %v", s.Data, err)
	}
	if code, _ := h.do("PUT", "/v0/models/routing", "admin", map[string]any{}); code != 200 {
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
