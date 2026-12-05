package api

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// An agent's calls end at its Agent (E-97): it sees, claims and works in
// only the tasks it takes and calls only its tools; an account in the
// agents' group without an Agent may do nothing.
func TestAgentSpec(t *testing.T) {
	reader := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "reader", UID: "reader-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"diagnose"}, Apps: []string{"notes"}, Tools: []string{"getApp", "listApps", "installApp"}, Instructions: "Be brief."}}
	other := pendingTask("plain-diagnose-1")
	other.Spec.App = "plain"
	gone := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "gone", UID: "gone-1", Finalizers: []string{"cell.internal/agent"}, DeletionTimestamp: &metav1.Time{Time: time.Now()}},
		Spec: reader.Spec}
	// A later Agent of the name than the one token agent-again is of.
	again := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "again", UID: "again-2"}, Spec: reader.Spec}
	h := newHarness(t, installed("notes", "oidc"), installed("plain", "none"), reader, gone, again, pendingTask("notes-diagnose-1"), other)
	h.agentTask = ""
	// An Agent being deleted may do nothing: its passwords are on their way out.
	if code, body := h.do("GET", "/v0/whoami", "agent-gone", nil); code != 403 {
		t.Errorf("agent being deleted: %d %v", code, body)
	}
	// Nor may the account of an earlier Agent of the name: its tokens may
	// still be cached after the account went.
	if code, body := h.do("GET", "/v0/whoami", "agent-again", nil); code != 403 || !strings.Contains(field(body, "error").(string), "earlier agent again") {
		t.Errorf("account of an earlier agent: %d %v", code, body)
	}
	// Nor an account that is not named after an Agent and its UID.
	for _, account := range []string{"cell-agent-reader", "cell-agent-.reader-1", "reader.reader-1"} {
		if code, body := h.do("GET", "/v0/whoami", "account:"+account, nil); code != 403 || !strings.Contains(field(body, "error").(string), "no agent of the cell") {
			t.Errorf("account %s: %d %v", account, code, body)
		}
	}

	code, body := h.do("GET", "/v0/whoami", "agent-reader", nil)
	if code != 200 || field(body, "agent", "name") != "reader" || field(body, "agent", "instructions") != "Be brief." || field(body, "agent", "tools").([]any)[0] != "getApp" {
		t.Errorf("whoami of an agent: %d %v", code, body)
	}
	if _, body := h.do("GET", "/v0/whoami", "admin", nil); field(body, "agent") != nil {
		t.Errorf("whoami of a person: %v", body)
	}
	if code, body := h.do("GET", "/v0/whoami", "agent-ghost", nil); code != 403 || !strings.Contains(field(body, "error").(string), "there is no agent ghost") {
		t.Errorf("agent account without an Agent: %d %v", code, body)
	}

	// It sees only the tasks it takes.
	code, body = h.do("GET", "/v0/tasks", "agent-reader", nil)
	var names []string
	for _, v := range body.([]any) {
		names = append(names, field(v, "name").(string))
	}
	if slices.Sort(names); code != 200 || !slices.Equal(names, []string{agentWork, "notes-diagnose-1"}) {
		t.Errorf("tasks: %d %v", code, names)
	}
	if code, _ := h.do("GET", "/v0/tasks/plain-diagnose-1", "agent-reader", nil); code != 403 {
		t.Errorf("task of another app: %d", code)
	}
	if code, _ := h.do("POST", "/v0/tasks/plain-diagnose-1/claim", "agent-reader", nil); code != 403 {
		t.Errorf("claim a task of another app: %d", code)
	}
	if code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/claim", "agent-reader", nil); code != 200 {
		t.Fatalf("claim: %d %v", code, body)
	}

	// In its task it calls only its tools.
	h.agentTask = "notes-diagnose-1"
	if code, body := h.do("GET", "/v0/apps/notes", "agent-reader", nil); code != 200 {
		t.Errorf("its tool: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/apps/notes/logs", "agent-reader", nil); code != 403 || !strings.Contains(field(body, "error").(string), "is not a tool of agent reader") {
		t.Errorf("another tool: %d %v", code, body)
	}
	// Lists and installs stay in the task's app too.
	code, body = h.do("GET", "/v0/apps", "agent-reader", nil)
	if apps, _ := body.([]any); code != 200 || len(apps) != 1 || field(apps[0], "name") != "notes" {
		t.Errorf("apps in its task: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/apps", "agent-reader", map[string]any{"name": "other", "manifest": map[string]any{}}); code != 403 {
		t.Errorf("install another app: %d %v", code, body)
	}

	// An admin narrows the Agent: its next call stops.
	ctx := context.Background()
	if err := h.kube.Get(ctx, client.ObjectKeyFromObject(reader), reader); err != nil {
		t.Fatal(err)
	}
	reader.Spec.Apps = []string{"plain"}
	if err := h.kube.Update(ctx, reader); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("GET", "/v0/apps/notes", "agent-reader", nil); code != 403 || !strings.Contains(field(body, "error").(string), "takes no diagnose task about app notes") {
		t.Errorf("after the Agent changed: %d %v", code, body)
	}
}

// Admins see the cell's agents with their A2A cards and pause one (E-160).
func TestAgentRoster(t *testing.T) {
	// The harness has ops, which answers asks.
	packer := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "packer", UID: "packer-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"package"}, Apps: []string{"*"}, Tools: []string{"*"}}}
	h := newHarness(t, packer)
	h.server.A2A = &A2A{URL: "https://api.cell.localhost", OpenIDConfig: "https://auth.cell.localhost/x"}
	for _, who := range []string{"viewer", "agent-ops"} {
		if code, _ := h.do("GET", "/v0/agents", who, nil); code != 403 {
			t.Errorf("%s lists agents: %d", who, code)
		}
	}
	code, body := h.do("GET", "/v0/agents", "admin", nil)
	if code != 200 || len(body.([]any)) != 2 || field(nth(body, 0), "card") != "https://api.cell.localhost/v0/agents/ops/a2a/.well-known/agent-card.json" || field(nth(body, 1), "card") != nil {
		t.Fatalf("list: %d %v", code, body)
	}
	if code, body := h.do("PATCH", "/v0/agents/packer", "admin", map[string]any{"paused": true}); code != 200 || field(body, "paused") != true {
		t.Errorf("pause: %d %v", code, body)
	}
	var a cellv1.Agent
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "packer"}, &a); err != nil || !a.Spec.Paused || a.Spec.Kinds[0] != "package" {
		t.Errorf("paused agent: %v %+v", err, a.Spec)
	}
	if code, body := h.do("PATCH", "/v0/agents/packer", "admin", map[string]any{"paused": false}); code != 200 || field(body, "paused") != nil {
		t.Errorf("resume: %d %v", code, body)
	}
	if code, _ := h.do("PATCH", "/v0/agents/ghost", "admin", map[string]any{"paused": true}); code != 404 {
		t.Errorf("unknown agent: %d", code)
	}
	if code, _ := h.do("PATCH", "/v0/agents/ops", "viewer", map[string]any{"paused": true}); code != 403 {
		t.Errorf("viewer pauses: %d", code)
	}
	// An admin takes kinds and tools away; they hold whatever its Kinds
	// and Tools say (E-224).
	if code, _ := h.do("PATCH", "/v0/agents/packer", "admin", map[string]any{"withoutTools": []string{"installApp"}}); code != 400 {
		t.Errorf("without a version: %d", code)
	}
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "packer"}, &a); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("PATCH", "/v0/agents/packer", "admin", map[string]any{"withoutTools": []string{"installApp"}, "withoutKinds": []string{"package"}, "version": a.ResourceVersion}); code != 200 || nth(field(body, "withoutTools"), 0) != "installApp" || !slices.Contains(field(body, "allTools").([]any), any("installApp")) {
		t.Errorf("take away: %d %v", code, body)
	}
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "packer"}, &a); err != nil || a.Spec.MayCall("installApp") || !a.Spec.MayCall("getApp") || a.Spec.Takes("package", "notes") {
		t.Errorf("taken away: %v %+v", err, a.Spec)
	}
	if code, _ := h.do("PATCH", "/v0/agents/packer", "admin", map[string]any{"withoutTools": []string{}, "version": "1"}); code != 409 {
		t.Errorf("stale version: %d", code)
	}
	if code, _ := h.do("PATCH", "/v0/agents/packer", "admin", map[string]any{"withoutTools": []string{"deleteEverything"}, "version": a.ResourceVersion}); code != 400 {
		t.Errorf("unknown tool: %d", code)
	}
}

// A cell's first provider is no switch: an agent's model set before it
// does not hold it up (E-201).
func TestFirstProviderWithAgentModel(t *testing.T) {
	status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsStatus},
		Data: map[string]string{cell.ModelsStatusKey: `{"configured":false,"model":"anthropic/m1","providers":[{"name":"anthropic","provider":"anthropic","model":"m1"}]}`}}
	packer := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "packer", UID: "packer-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"package"}, Apps: []string{"*"}, Tools: []string{"*"}, Model: "m9"}}
	h := newHarness(t, status, packer)
	h.server.CheckModels = func(context.Context, cell.ModelProvider) error { return nil }
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"provider": "openai", "baseUrl": "http://llm.test/v1", "model": "qwen3"}); code != 200 {
		t.Errorf("first provider: %d %v", code, body)
	}
}

// Admins change an agent's model, instructions and task limit (E-201); a
// model needs a price while a budget bounds spend.
func TestUpdateAgent(t *testing.T) {
	status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsStatus},
		Data: map[string]string{cell.ModelsStatusKey: `{"configured":true,"model":"anthropic/m1","providers":[{"name":"anthropic","provider":"anthropic","model":"m1"}]}`}}
	budget := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.Budget}}
	packer := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "packer", UID: "packer-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"package"}, Apps: []string{"*"}, Tools: []string{"*"}, Model: "anthropic/m9"}}
	h := newHarness(t, status, budget, packer)
	if code, _ := h.do("PATCH", "/v0/agents/ops", "admin", map[string]any{}); code != 400 {
		t.Errorf("nothing to change: %d", code)
	}
	code, body := h.do("PATCH", "/v0/agents/ops", "admin", map[string]any{"model": "anthropic/m2", "instructions": "Be brief.", "maxTasks": 5, "askFirst": []string{"restart"}})
	if code != 200 || field(body, "model") != "anthropic/m2" || field(body, "instructions") != "Be brief." || field(body, "maxTasks") != 5.0 || nth(field(body, "askFirst"), 0) != "restart" {
		t.Fatalf("update: %d %v", code, body)
	}
	var a cellv1.Agent
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "ops"}, &a); err != nil || a.Spec.Model != "anthropic/m2" || a.Spec.MaxTasks != 5 || len(a.Spec.Kinds) == 0 || len(a.Spec.AskFirst) != 1 {
		t.Errorf("updated agent: %v %+v", err, a.Spec)
	}
	if code, body := h.do("GET", "/v0/whoami", "agent", nil); code != 200 || field(body, "agent", "model") != "anthropic/m2" {
		t.Errorf("whoami: %d %v", code, body)
	}
	// Another provider would not know the agents' models.
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"name": "anthropic", "provider": "openai", "baseUrl": "https://llm.test/v1", "model": "m1", "apiKey": "k"}); code != 400 || !strings.Contains(field(body, "error").(string), "agents ops, packer") {
		t.Errorf("provider change with agents' models: %d %v", code, body)
	}
	// Nor would another server behind the same API.
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"provider": "anthropic", "baseUrl": "https://proxy.test", "model": "m1", "apiKey": "k"}); code != 400 || !strings.Contains(field(body, "error").(string), "agents ops, packer") {
		t.Errorf("address change with agents' models: %d %v", code, body)
	}
	// A shared bound needs a price for every model an agent uses.
	m1 := map[string]any{"input": 1, "output": 1}
	if code, body := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "USD", "monthly": 10,
		"prices": map[string]any{"m1": m1}}); code != 400 || !strings.Contains(field(body, "error").(string), "m2") {
		t.Errorf("budget without the agent's model: %d %v", code, body)
	}
	// A cap of its own needs one only for the capped agent's model.
	if code, body := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "USD", "agents": map[string]any{"ops": 5},
		"prices": map[string]any{"m1": m1, "m2": m1}}); code != 200 {
		t.Fatalf("budget of ops alone: %d %v", code, body)
	}
	if code, body := h.do("PATCH", "/v0/agents/packer", "admin", map[string]any{"model": "anthropic/m8"}); code != 200 {
		t.Errorf("unpriced model of an unbounded agent: %d %v", code, body)
	}
	if code, body := h.do("PATCH", "/v0/agents/ops", "admin", map[string]any{"model": "anthropic/m3"}); code != 400 || !strings.Contains(field(body, "error").(string), "m3") {
		t.Errorf("unpriced model of a capped agent: %d %v", code, body)
	}
	if code, body := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "USD", "monthly": 10,
		"prices": map[string]any{"m1": m1, "m2": m1}}); code != 400 || !strings.Contains(field(body, "error").(string), "m8") {
		t.Errorf("shared bound without packer's model: %d %v", code, body)
	}
	// A cap of an agent on its own model needs no price for the cell's,
	// until the agent goes back to it.
	if code, body := h.do("PUT", "/v0/models/budget", "admin", map[string]any{"currency": "USD", "agents": map[string]any{"packer": 5},
		"prices": map[string]any{"m8": m1}}); code != 200 {
		t.Fatalf("cap on an own model, cell's unpriced: %d %v", code, body)
	}
	if code, body := h.do("PATCH", "/v0/agents/packer", "admin", map[string]any{"model": ""}); code != 400 || !strings.Contains(field(body, "error").(string), "m1") {
		t.Errorf("capped agent back to the unpriced cell's model: %d %v", code, body)
	}
	if code, body := h.do("PATCH", "/v0/agents/packer", "admin", map[string]any{"model": "default"}); code != 400 || !strings.Contains(field(body, "error").(string), "reserved") {
		t.Errorf("the gateway's alias as an agent's model: %d %v", code, body)
	}
	// A dated version of a priced model has its price, also before its
	// first call.
	if code, body := h.do("PATCH", "/v0/agents/packer", "admin", map[string]any{"model": "anthropic/m8-20261201"}); code != 200 {
		t.Errorf("dated version of a priced model: %d %v", code, body)
	}
	// As its runtime reads it, outside a task.
	task := h.agentTask
	h.agentTask = ""
	if code, body := h.do("GET", "/v0/models", "agent-packer", nil); code != 200 || field(body, "budgetReached") != "" {
		t.Errorf("capped agent on a dated version of a priced model: %d %v", code, body)
	}
	h.agentTask = task
	h.server.CheckModels = func(context.Context, cell.ModelProvider) error { return nil }
	if code, body := h.do("PUT", "/v0/models", "admin", map[string]any{"model": "m7", "apiKey": "k"}); code != 200 {
		t.Errorf("cell to an unpriced model no capped agent uses: %d %v", code, body)
	}
	if code, body := h.do("PATCH", "/v0/agents/ops", "admin", map[string]any{"model": ""}); code != 200 || field(body, "model") != nil {
		t.Errorf("back to the cell's model: %d %v", code, body)
	}
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "ops"}, &a); err != nil || a.Spec.Model != "" || a.Spec.Instructions != "Be brief." {
		t.Errorf("agent on the cell's model: %v %+v", err, a.Spec)
	}
}
