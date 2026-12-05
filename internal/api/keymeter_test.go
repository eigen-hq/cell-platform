package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// Only keys from outside count, by what their sums grew; a sum below its
// last one counts in full, as the gateway started again.
func TestKeysGrown(t *testing.T) {
	last := map[series]sums{
		{"client-a", "m"}:       {100, 10},
		{"client-b", "m"}:       {500, 50},
		{"cell-agent-ops", "m"}: {1, 1},
	}
	now := map[series]sums{
		{"client-a", "m"}:       {150, 10}, // grew
		{"client-b", "m"}:       {20, 2},   // restarted
		{"client-c", "x"}:       {7, 0},    // new
		{"client-d", "m"}:       {0, 0},    // nothing yet
		{"cell-agent-ops", "m"}: {9, 9},    // agents report themselves
	}
	want := []store.GatewayUsage{
		{Account: "client-a", Model: "m", Input: 50},
		{Account: "client-b", Model: "m", Input: 20, Output: 2},
		{Account: "client-c", Model: "x", Input: 7},
	}
	if got := keysGrown(last, now); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
	if got := keysGrown(now, now); len(got) != 0 {
		t.Errorf("unchanged: %+v", got)
	}
}

// A key from outside with a budget is metered from the gateway, stops at
// its budget and goes on when it is raised (E-232).
func TestKeyBudget(t *testing.T) {
	var metrics string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(metrics)) }))
	defer gw.Close()
	line := func(account, model, kind string, v int) string {
		return fmt.Sprintf(`agentgateway_gen_ai_client_token_usage_sum{gen_ai_token_type="%s",gen_ai_request_model="%s",gen_ai_response_model="%s",route="r",account="%s"} %d`+"\n", kind, model, model, account, v)
	}
	serve := func(in, out int) {
		metrics = line("client-laptop", "m1", "input", in) + line("client-laptop", "m1", "output", out) +
			line("client-ci", "free", "input", in/100) + line("cell-agent-ops", "m1", "input", 5_000_000)
	}
	keys := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelKeys},
		Data: map[string]string{"laptop": "sha256:" + strings.Repeat("c", 64) + " 1764763200 admin-user", "ci": "sha256:" + strings.Repeat("d", 64) + " 1764763200 admin-user"}}
	status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsStatus},
		Data: map[string]string{cell.ModelsStatusKey: `{"configured":true,"model":"anthropic/m1","providers":[{"name":"anthropic","provider":"anthropic","model":"m1"}]}`}}
	budget := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.Budget}}
	mailSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailSettings},
		Data: cell.Mail{Host: "smtp.example.org", Port: 587, From: "cell@example.org"}.Data()}
	h := newHarness(t, keys, status, budget, mailSecret)
	h.server.ModelsMetrics = gw.URL
	mem := &store.Memory{}
	h.server.Usage = mem
	h.server.Identity.(*fakeIdentity).users = map[string]keycloak.User{
		"ann": {Username: "ann", Email: "ann@example.org", Groups: []string{cell.AdminGroup}, Active: true},
	}
	var sent []string
	h.server.Send = func(_ context.Context, _ cell.Mail, to []string, subject, _ string) error {
		sent = append(sent, to[0]+": "+subject)
		return nil
	}
	ctx := context.Background()
	stopped := func() string {
		t.Helper()
		var cm corev1.ConfigMap
		if err := h.kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.ModelKeys}, &cm); err != nil {
			t.Fatal(err)
		}
		return cm.Annotations[cell.ModelKeysStopped]
	}
	var last map[series]sums
	tick := func() {
		t.Helper()
		next, err := h.server.meterKeys(ctx, last)
		if err != nil {
			t.Fatal(err)
		}
		last = next
		if err := h.server.stopKeysNow(ctx); err != nil {
			t.Fatal(err)
		}
		h.server.warning.Wait()
	}
	set := func(laptop float64) (int, any) {
		return h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "USD", "monthly": 10, "keys": map[string]any{"laptop": laptop},
			"prices": map[string]any{"m1": map[string]any{"input": 1, "output": 10}}})
	}

	if code, _ := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"keys": map[string]any{"nope": 1}}); code != 400 {
		t.Errorf("a budget for no key: %d", code)
	}
	if code, _ := set(0); code != 400 {
		t.Errorf("a budget of 0: %d", code)
	}
	if code, body := set(1); code != 200 {
		t.Fatalf("set: %d %v", code, body)
	}

	serve(100_000, 0)
	tick() // the first read only sets the sums
	serve(600_000, 10_000)
	tick() // 0.5 + 0.1
	_, body := h.do("GET", "/v0/models/budget", "admin", nil)
	if v := field(body, "spent", "keys", "laptop"); v != 0.6 || len(sent) != 0 || stopped() != "" {
		t.Fatalf("0.6 spent: %v %v %q", body, sent, stopped())
	}
	// ci used a model without a price, but has no budget: it bounds no one.
	if list, _ := field(body, "spent", "unpriced").([]any); len(list) != 0 || field(body, "spent", "all") != 0.0 {
		t.Errorf("unpriced: %v", body)
	}
	if reason, err := h.server.budgetReached(ctx, "ops", "m1"); err != nil || reason != "" {
		t.Errorf("an agent waits for a key's model: %q %v", reason, err)
	}

	serve(900_000, 10_000)
	tick() // 0.9: nearly
	if len(sent) != 1 || sent[0] != "ann@example.org: A model budget is nearly used" || stopped() != "" {
		t.Fatalf("at 80 percent: %v %q", sent, stopped())
	}
	serve(100_000, 0)
	tick() // the gateway started again: 0.1 more, 1.0 in all
	if stopped() != "laptop" {
		t.Fatalf("at the budget: %q", stopped())
	}
	_, body = h.do("GET", "/v0/models/keys", "admin", nil)
	if list, _ := body.([]any); len(list) != 2 || field(list[1], "name") != "laptop" || field(list[1], "stopped") != true || field(list[0], "stopped") != false {
		t.Errorf("list: %v", body)
	}
	if _, body = h.do("GET", "/v0/models/budget", "admin", nil); nth(field(body, "spent", "keysReached"), 0) != "laptop" {
		t.Errorf("view: %v", body)
	}

	if code, body := set(2); code != 200 || stopped() != "" {
		t.Fatalf("raised: %d %v %q", code, body, stopped())
	}
	if code, _ := h.do("DELETE", "/v0/models/keys/laptop", "admin", nil); code != 204 {
		t.Fatalf("remove: %d", code)
	}
	if b, err := h.server.budget(ctx); err != nil || len(b.Keys) != 0 {
		t.Errorf("its budget stays: %+v %v", b, err)
	}
}

// An app's model budget: the gateway meters its key, and at the budget the
// operator leaves it out (E-283).
func TestAppBudget(t *testing.T) {
	var metrics string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(metrics)) }))
	defer gw.Close()
	serve := func(in int) {
		metrics = fmt.Sprintf(`agentgateway_gen_ai_client_token_usage_sum{gen_ai_token_type="input",gen_ai_request_model="m1",gen_ai_response_model="m1",route="r",account="app-wiki"} %d`+"\n", in)
	}
	keys := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelKeys}}
	budget := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.Budget}}
	h := newHarness(t, keys, budget,
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wiki"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Models: "default"}}},
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "plain"}})
	h.server.ModelsMetrics = gw.URL
	h.server.Usage = &store.Memory{}
	ctx := context.Background()
	var last map[series]sums
	tick := func() {
		t.Helper()
		next, err := h.server.meterKeys(ctx, last)
		if err != nil {
			t.Fatal(err)
		}
		last = next
		if err := h.server.stopKeysNow(ctx); err != nil {
			t.Fatal(err)
		}
		h.server.warning.Wait()
	}
	stopped := func() string {
		t.Helper()
		var cm corev1.ConfigMap
		if err := h.kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.ModelKeys}, &cm); err != nil {
			t.Fatal(err)
		}
		return cm.Annotations[cell.ModelAppsStopped]
	}
	prices := map[string]any{"m1": map[string]any{"input": 1, "output": 1}}
	if code, _ := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "USD", "apps": map[string]any{"plain": 1}, "prices": prices}); code != 400 {
		t.Errorf("an app that calls no model: %d", code)
	}
	if code, body := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "USD", "apps": map[string]any{"wiki": 1}, "prices": prices}); code != 200 {
		t.Fatalf("set: %d %v", code, body)
	}
	serve(100_000)
	tick() // the first read only sets the sums
	serve(600_000)
	tick()
	_, body := h.do("GET", "/v0/models/budget", "admin", nil)
	if v := field(body, "spent", "apps", "wiki"); v != 0.5 || stopped() != "" {
		t.Fatalf("0.5 spent: %v %q", body, stopped())
	}
	serve(1_200_000)
	tick()
	if _, body := h.do("GET", "/v0/models/budget", "admin", nil); fmt.Sprint(field(body, "spent", "appsReached")) != "[wiki]" || stopped() != "wiki" {
		t.Errorf("at the budget: %v %q", body, stopped())
	}
	// A higher budget lets it go on.
	if code, _ := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "USD", "apps": map[string]any{"wiki": 5}, "prices": prices}); code != 200 || stopped() != "" {
		t.Errorf("higher budget: %d %q", code, stopped())
	}
}
