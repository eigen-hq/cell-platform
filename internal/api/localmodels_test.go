package api

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// An admin adds, changes and removes a model the cell runs; the list says
// who asks for it (E-230).
func TestCellModels(t *testing.T) {
	h := newHarness(t,
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wiki"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Models: "cell-qwen"}}},
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Models: "default"}}},
		&cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "local"}, Spec: cellv1.AgentSpec{Model: "cell-qwen"}},
	)
	body := map[string]any{"file": "https://huggingface.co/o/r/resolve/abc/q.gguf", "memory": "6Gi"}
	if code, _ := h.do("PUT", "/v0/models/cell/qwen", "agent", body); code != 403 {
		t.Errorf("agent adds a model: %d", code)
	}
	for _, bad := range []map[string]any{{"file": body["file"]}, {"file": body["file"], "memory": "0"}, {"file": body["file"], "memory": "6Gi", "storage": "lots"}} {
		if code, _ := h.do("PUT", "/v0/models/cell/qwen", "admin", bad); code != 400 {
			t.Errorf("%v: %d", bad, code)
		}
	}
	if code, _ := h.do("PUT", "/v0/models/cell/Qwen", "admin", body); code != 400 {
		t.Errorf("bad name: %d", code)
	}
	if code, got := h.do("PUT", "/v0/models/cell/qwen", "admin", body); code != 200 || field(got, "model") != "cell-qwen" || field(got, "memory") != "6Gi" || field(got, "replicas") != float64(1) {
		t.Fatalf("add: %d %v", code, got)
	}
	body["replicas"], body["memory"] = 2, "8Gi"
	if code, got := h.do("PUT", "/v0/models/cell/qwen", "admin", body); code != 200 || field(got, "replicas") != float64(2) || field(got, "memory") != "8Gi" {
		t.Errorf("change: %d %v", code, got)
	}
	code, got := h.do("GET", "/v0/models/cell", "agent", nil)
	list, _ := got.([]any)
	if code != 200 || len(list) != 1 {
		t.Fatalf("list: %d %v", code, got)
	}
	if m := list[0]; field(m, "name") != "qwen" || len(field(m, "apps").([]any)) != 1 || field(m, "apps").([]any)[0] != "wiki" || field(m, "agents").([]any)[0] != "local" {
		t.Errorf("model %v", m)
	}
	if code, _ := h.do("DELETE", "/v0/models/cell/qwen", "admin", nil); code != 204 {
		t.Errorf("remove: %d", code)
	}
	if code, _ := h.do("DELETE", "/v0/models/cell/qwen", "admin", nil); code != 404 {
		t.Errorf("remove again: %d", code)
	}
}
