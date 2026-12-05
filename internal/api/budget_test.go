package api

import (
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// An admin sets what the agents may spend on models (E-169); agents send
// the tokens of their model calls with their transcripts, and GET
// /v0/models tells an agent when it reached its budget or the one of all.
func TestBudget(t *testing.T) {
	task := pendingTask("notes-diagnose-1")
	task.UID = types.UID("u-1")
	task.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}
	other := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"diagnose"}, Apps: []string{"*"}, Tools: []string{"*"}}}
	status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsStatus},
		Data: map[string]string{cell.ModelsStatusKey: `{"configured":true,"model":"anthropic/m1","providers":[{"name":"anthropic","provider":"anthropic","model":"m1"}]}`}}
	budget := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.Budget}}
	h := newHarness(t, task, other, status, budget)
	h.agentTask = ""
	mem := &store.Memory{}
	h.server.Transcripts, h.server.Usage = mem, mem
	msg := map[string]any{"type": "message", "role": "assistant", "parts": []any{map[string]any{"mediaType": "text/plain", "text": "x"}}}
	post := func(from int, in, out int64) {
		t.Helper()
		if code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/items", "agent", map[string]any{"from": from, "items": []any{msg},
			"usage": map[string]any{"inputTokens": in, "outputTokens": out}}); code != 204 {
			t.Fatalf("post with usage: %d %v", code, body)
		}
	}
	reached := func(token string) string {
		t.Helper()
		code, body := h.do("GET", "/v0/models", token, nil)
		if code != 200 {
			t.Fatalf("models: %d %v", code, body)
		}
		r, _ := field(body, "budgetReached").(string)
		return r
	}

	// Without a budget the tokens are kept, and nothing is bounded.
	post(0, 1_000_000, 100_000)
	post(0, 1_000_000, 100_000) // sent again after a lost answer
	if r := reached("agent"); r != "" {
		t.Errorf("without a budget: %q", r)
	}
	if code, body := h.do("GET", "/v0/models/budget", "admin", nil); code != 200 || field(body, "currency") != "USD" ||
		field(body, "spent", "all") != 0.0 || len(field(body, "spent", "unpriced").([]any)) != 1 {
		t.Errorf("no budget: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/items", "agent", map[string]any{"from": 1, "items": []any{msg},
		"usage": map[string]any{"inputTokens": -1}}); code != 400 {
		t.Errorf("negative usage: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/items", "agent", map[string]any{"from": 1, "items": []any{msg},
		"usage": map[string]any{"outputTokens": int64(1) << 62}}); code != 400 {
		t.Errorf("usage past the bound: %d %v", code, body)
	}

	// A person sets it, never an agent; it must add up and price the model.
	price := map[string]any{"m1": map[string]any{"input": 1, "output": 10}}
	for _, tc := range []struct {
		token string
		body  map[string]any
		code  int
	}{
		{"agent", map[string]any{"currency": "USD", "monthly": 10}, 403},
		{"viewer", map[string]any{"currency": "USD", "monthly": 10}, 403},
		{"admin", map[string]any{"currency": "usd"}, 400},
		{"admin", map[string]any{"currency": "USD", "monthly": 10, "agents": map[string]any{"ops": 20}, "prices": price}, 400},
		{"admin", map[string]any{"currency": "USD", "monthly": 10}, 400},
		{"admin", map[string]any{"currency": "USD", "agents": map[string]any{"ops": 0}, "prices": price}, 400},
		{"admin", map[string]any{"currency": "USD", "agents": map[string]any{"cell-agent-ops": 1}, "prices": price}, 400}, // an account, not an agent
		{"admin", map[string]any{"currency": "USD", "monthly": 10, "prices": map[string]any{"m1": map[string]any{"input": 1}}}, 400},
		// Cents add up as people count them.
		{"admin", map[string]any{"currency": "USD", "monthly": 100.30, "agents": map[string]any{"ops": 80.20, "other": 20.10}, "prices": price}, 200},
	} {
		if code, body := h.do("PUT", "/v0/models/budget", tc.token, tc.body); code != tc.code {
			t.Errorf("%s %v: %d %v", tc.token, tc.body, code, body)
		}
	}
	code, body := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "EUR", "monthly": 10, "agents": map[string]any{"ops": 2}, "prices": price})
	if code != 200 || field(body, "spent", "all") != 2.0 || field(body, "spent", "agents", "ops") != 2.0 ||
		field(body, "spent", "reached") != false || nth(field(body, "spent", "agentsReached"), 0) != "ops" {
		t.Fatalf("set: %d %v", code, body)
	}

	// Ops reached its own budget; other, without one, has the rest of all.
	if r := reached("agent"); !strings.Contains(r, "agent ops spent 2.00 of its 2.00 EUR") {
		t.Errorf("ops: %q", r)
	}
	if r := reached("agent-other"); r != "" {
		t.Errorf("other: %q", r)
	}
	if r := reached("admin"); r != "" {
		t.Errorf("a person is not bounded: %q", r)
	}
	if code, _ := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "EUR", "monthly": 2, "prices": price}); code != 200 {
		t.Fatal(code)
	}
	if r := reached("agent-other"); !strings.Contains(r, "the agents spent 2.00 of their 2.00 EUR") {
		t.Errorf("all: %q", r)
	}
	if _, body := h.do("GET", "/v0/models/budget", "admin", nil); field(body, "spent", "reached") != true {
		t.Errorf("all reached: %v", body)
	}
	// A model that costs nothing passes the cap: the agents go on with the
	// cell's open model once their money ran out (E-211).
	status.Data[cell.ModelsStatusKey] = `{"configured":true,"model":"` + cell.OpenModel + `","providers":[{"name":"open","provider":"cell","model":"` + cell.OpenModel + `"}]}`
	if err := h.kube.Update(t.Context(), status); err != nil {
		t.Fatal(err)
	}
	if r := reached("agent-other"); r != "" {
		t.Errorf("open model: %q", r)
	}
	// Not while a paid provider may take over from it, or the model for
	// long conversations is paid (E-280).
	long := `{"configured":true,"model":"` + cell.OpenModel + `","providers":[{"name":"open","provider":"cell","model":"` + cell.OpenModel + `"},{"name":"anthropic","provider":"anthropic","model":"m1"}],"longContext":{"model":"anthropic/m1","tokens":1000000}}`
	for _, tc := range []struct{ status, path, want string }{
		{`{"configured":true,"model":"` + cell.OpenModel + `","providers":[{"name":"open","provider":"cell","model":"` + cell.OpenModel + `"},{"name":"anthropic","provider":"anthropic","model":"m1"}]}`, "/v0/models", "the agents spent"},
		{long, "/v0/models?long=1", "the agents spent"},
		// A long call goes to the free model for long ones alone.
		{`{"configured":true,"model":"anthropic/m1","providers":[{"name":"anthropic","provider":"anthropic","model":"m1"}],"longContext":{"model":"` + cell.OpenModel + `","tokens":32000}}`, "/v0/models?long=1", ""},
	} {
		status.Data[cell.ModelsStatusKey] = tc.status
		if err := h.kube.Update(t.Context(), status); err != nil {
			t.Fatal(err)
		}
		_, body := h.do("GET", tc.path, "agent-other", nil)
		if r, _ := field(body, "budgetReached").(string); !strings.Contains(r, tc.want) || tc.want == "" && r != "" {
			t.Errorf("%s %s: %q", tc.path, tc.status, r)
		}
	}
	status.Data[cell.ModelsStatusKey] = `{"configured":true,"model":"anthropic/m1","providers":[{"name":"anthropic","provider":"anthropic","model":"m1"}]}`
	if err := h.kube.Update(t.Context(), status); err != nil {
		t.Fatal(err)
	}

	// Tokens count at the model the gateway named; a dated version of a
	// priced model has its price, another model of the same name does not.
	for i, m := range []string{"m0", "m1-20261201", "m1-mini"} {
		if code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/items", "agent", map[string]any{"from": 1 + i, "items": []any{msg},
			"usage": map[string]any{"model": m, "inputTokens": 1}}); code != 204 {
			t.Fatalf("usage with a model: %d %v", code, body)
		}
	}
	if _, body := h.do("GET", "/v0/models/budget", "admin", nil); fmt.Sprint(field(body, "spent", "unpriced")) != "[m0 m1-mini]" {
		t.Errorf("usage with a model: %v", body)
	}

	// Tokens of a model without a price stop the agents: spend is unknown.
	status.Data[cell.ModelsStatusKey] = `{"configured":true,"model":"anthropic/m2","providers":[{"name":"anthropic","provider":"anthropic","model":"m2"}]}`
	if err := h.kube.Update(t.Context(), status); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "EUR", "monthly": 5,
		"prices": map[string]any{"m2": map[string]any{"input": 1, "output": 1}}}); code != 200 {
		t.Fatal(code)
	}
	if r := reached("agent-other"); !strings.Contains(r, "no price for model") || !strings.Contains(r, "m0") || !strings.Contains(r, "m1") {
		t.Errorf("unpriced: %q", r)
	}
	// With only budgets of their own, only an agent's own unpriced tokens stop it.
	m2 := map[string]any{"m2": map[string]any{"input": 1, "output": 1}}
	if code, _ := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "EUR", "agents": map[string]any{"ops": 5, "other": 5}, "prices": m2}); code != 200 {
		t.Fatal(code)
	}
	if r := reached("agent-other"); r != "" {
		t.Errorf("another agent's unpriced tokens: %q", r)
	}
	if r := reached("agent"); !strings.Contains(r, "no price for model") {
		t.Errorf("own unpriced tokens: %q", r)
	}
	// While a budget applies, the cell switches only to a model with a price.
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"model": "m9", "apiKey": "k"}); code != 400 || !strings.Contains(field(body, "error").(string), "no price for model m9") {
		t.Errorf("switch to a model without a price: %d %v", code, body)
	}

	// A new month starts from nothing.
	h.server.Now = func() time.Time { return time.Now().AddDate(0, 1, 0) }
	if r := reached("agent"); r != "" {
		t.Errorf("next month: %q", r)
	}
}

// A department's budget bounds what agents spend on the tasks of its
// people, its teams' too; others' tasks go on (E-284).
func TestDepartmentBudget(t *testing.T) {
	task := func(name, requester string) *cellv1.Task {
		tk := pendingTask(name)
		tk.UID = types.UID("u-" + name)
		tk.Spec.Requester = cellv1.Requester{Kind: "Human", Name: requester, ID: "id-" + requester}
		tk.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount, For: RoleAdmin}
		return tk
	}
	status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsStatus},
		Data: map[string]string{cell.ModelsStatusKey: `{"configured":true,"model":"anthropic/m1","providers":[{"name":"anthropic","provider":"anthropic","model":"m1"}]}`}}
	budget := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.Budget}}
	h := newHarness(t, task("by-ann", "ann"), task("by-bob", "bob"), task("by-carl", "carl"), status, budget)
	h.agentTask = ""
	id := h.server.Identity.(*fakeIdentity)
	id.users = map[string]keycloak.User{}
	for _, n := range []string{"ann", "bob", "carl"} {
		id.users[n] = keycloak.User{UID: "id-" + n, Username: n, Groups: []string{cell.AdminGroup}, Active: true}
	}
	id.groups = map[string][]string{"sales": {"ann"}, "inbound": {"bob"}, "misc": {"carl"}}
	id.structure = map[string]keycloak.Group{"sales": {Kind: keycloak.KindDepartment}, "inbound": {Kind: keycloak.KindTeam, Parent: "sales"}}
	mem := &store.Memory{}
	h.server.Transcripts, h.server.Usage = mem, mem
	price := map[string]any{"m1": map[string]any{"input": 1, "output": 10}}
	for _, d := range []string{"nope", "misc"} {
		if code, _ := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "USD", "departments": map[string]any{d: 1}, "prices": price}); code != 400 {
			t.Errorf("a budget for %s, no department: %d", d, code)
		}
	}
	if code, body := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "USD", "departments": map[string]any{"sales": 1}, "prices": price}); code != 200 {
		t.Fatalf("set: %d %v", code, body)
	}
	msg := map[string]any{"type": "message", "role": "assistant", "parts": []any{map[string]any{"mediaType": "text/plain", "text": "x"}}}
	if code, body := h.do("POST", "/v0/tasks/by-ann/items", "agent", map[string]any{"from": 0, "items": []any{msg},
		"usage": map[string]any{"inputTokens": 1_000_000}}); code != 204 {
		t.Fatalf("post with usage: %d %v", code, body)
	}
	reached := func(task string) string {
		t.Helper()
		code, body := h.do("GET", "/v0/models?task="+task, "agent", nil)
		if code != 200 {
			t.Fatalf("models: %d %v", code, body)
		}
		r, _ := field(body, "budgetReached").(string)
		return r
	}
	for task, want := range map[string]string{"by-ann": "department sales spent 1.00 of its 1.00", "by-bob": "department sales", "by-carl": ""} {
		if r := reached(task); !strings.Contains(r, want) || want == "" && r != "" {
			t.Errorf("%s: %q", task, r)
		}
	}
	if _, body := h.do("GET", "/v0/models/budget", "admin", nil); field(body, "spent", "departments", "sales") != 1.0 || fmt.Sprint(field(body, "spent", "departmentsReached")) != "[sales]" {
		t.Errorf("spent: %v", body)
	}
}
