//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The models' parts that need no provider key: the room the machines have
// for copies (E-281), an agent's model as a proposal (E-282) and budgets
// per app and department (E-283, E-284).
func TestModelsWithoutKey(t *testing.T) {
	tc := newTestCell(t)
	ctx := context.Background()
	admin := tc.adminAPI(t)

	// The operator writes what each machine offers and its pods ask for.
	var room any
	waitFor(t, time.Minute, func() error {
		room = admin.do(t, http.MethodGet, "/v0/models/room?memory=1Gi", nil, http.StatusOK)
		ms, _ := field(room, "machines").([]any)
		return check(len(ms) > 0, "no machines yet: %v", room)
	})
	for _, m := range field(room, "machines").([]any) {
		mem, _ := field(m, "memory").(float64)
		free, _ := field(m, "free").(float64)
		if mem <= 0 || free < 0 || free > mem || (field(m, "open") == true && field(m, "copies") == nil) {
			t.Errorf("machine %v", m)
		}
	}
	if field(room, "copies") == nil {
		t.Errorf("no copies with a size: %v", room)
	}
	admin.do(t, http.MethodGet, "/v0/models/room?memory=lots", nil, http.StatusBadRequest)

	t.Run("proposal", func(t *testing.T) {
		agent := tc.agentAccount(t, "e2e-models", cellv1.AgentSpec{Kinds: []string{"diagnose"}, Apps: []string{"whoami"},
			Tools: []string{"setCellModel", "getModelRoom"}, Paused: true})
		agent = agent.working(t, admin, "whoami")
		agent.do(t, http.MethodGet, "/v0/models/room", nil, http.StatusOK)
		p := agent.do(t, http.MethodPut, "/v0/models/cell/e2e-qwen", map[string]any{"file": "https://huggingface.co/o/r/resolve/abc/q.gguf", "memory": "1Gi"}, http.StatusAccepted)
		if field(p, "operation") != "setCellModel" || field(p, "values", "memory") != "1Gi" {
			t.Errorf("proposal %v", p)
		}
		if err := tc.kube.Get(ctx, client.ObjectKey{Name: "e2e-qwen"}, &cellv1.Model{}); !apierrors.IsNotFound(err) {
			t.Fatalf("a proposal ran a model: %v", err)
		}
		if task := admin.do(t, http.MethodGet, "/v0/tasks/"+agent.task, nil, http.StatusOK); field(task, "proposal", "operation") != "setCellModel" {
			t.Errorf("the task shows no proposal: %v", field(task, "proposal"))
		}
		agent.do(t, http.MethodPost, "/v0/tasks/"+agent.task+"/finish", map[string]any{"result": "e2e"}, http.StatusOK)
	})

	t.Run("budgets", func(t *testing.T) {
		key := client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.Budget}
		var before corev1.ConfigMap
		if err := tc.kube.Get(ctx, key, &before); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			var now corev1.ConfigMap
			if err := tc.kube.Get(ctx, key, &now); err != nil {
				t.Error(err)
				return
			}
			now.Data = before.Data
			if err := tc.kube.Update(ctx, &now); err != nil {
				t.Errorf("restore the budget: %v", err)
			}
		})
		for _, g := range []map[string]any{{"name": "e2e-department", "kind": "department"}, {"name": "e2e-staff"}} {
			if code, body := admin.call(t, http.MethodPost, "/v0/groups", g); code != http.StatusCreated && code != http.StatusConflict {
				t.Fatalf("group %v: %d %v", g, code, body)
			}
		}
		set := func(in map[string]any, want int) {
			t.Helper()
			in["currency"] = "USD"
			admin.do(t, http.MethodPut, "/v0/models/budget", in, want)
		}
		set(map[string]any{"departments": map[string]any{"e2e-staff": 5}}, http.StatusBadRequest)
		set(map[string]any{"apps": map[string]any{"whoami": 5}}, http.StatusBadRequest)
		set(map[string]any{"departments": map[string]any{"e2e-department": 5}}, http.StatusOK)
		b := admin.do(t, http.MethodGet, "/v0/models/budget", nil, http.StatusOK)
		if field(b, "departments", "e2e-department") != 5.0 || field(b, "spent", "departments") == nil {
			t.Errorf("budget %v", b)
		}
	})
}
