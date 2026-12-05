package api

import (
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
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

// The room for copies: what each machine has free, how many copies of a
// size fit, a model's own copies free for a change, and why a copy waits
// (E-281).
func TestModelRoom(t *testing.T) {
	gi := int64(1 << 30)
	room := []cell.MachineRoom{
		{Name: "a", Memory: 16 * gi, Requested: 11 * gi, Open: true, Models: map[string]int64{"cell-qwen": 6 * gi}},
		{Name: "b", Memory: 8 * gi, Requested: 2 * gi, Open: true},
		{Name: "c", Memory: 32 * gi, Open: false},
	}
	b, err := json.Marshal(room)
	if err != nil {
		t.Fatal(err)
	}
	waiting := &cellv1.Model{ObjectMeta: metav1.ObjectMeta{Name: "big"}, Spec: cellv1.ModelSpec{File: "https://h/o/r/resolve/abc/b.gguf",
		Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("10Gi")}}},
		Status: cellv1.ModelStatus{Waiting: "0/3 nodes are available: 2 Insufficient memory."}}
	h := newHarness(t, waiting, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.ModelsRoom}, Data: map[string]string{cell.ModelsRoomKey: string(b)}})
	if code, _ := h.do("GET", "/v0/models/room?memory=lots", "agent", nil); code != 400 {
		t.Errorf("bad memory: %d", code)
	}
	code, got := h.do("GET", "/v0/models/room?memory=6Gi&model=cell-qwen", "agent", nil)
	machines, _ := field(got, "machines").([]any)
	if code != 200 || len(machines) != 3 || field(got, "copies") != float64(2) {
		t.Fatalf("room: %d %v", code, got)
	}
	for i, want := range []struct{ free, copies float64 }{{11 * float64(gi), 1}, {6 * float64(gi), 1}, {32 * float64(gi), 0}} {
		if m := machines[i]; field(m, "free") != want.free || field(m, "copies") != want.copies {
			t.Errorf("machine %d: %v", i, m)
		}
	}
	code, got = h.do("GET", "/v0/models/cell", "agent", nil)
	list, _ := got.([]any)
	if code != 200 || len(list) != 1 || field(list[0], "room") != "a copy needs 10.0 GiB; the most a machine has free is 6.0 GiB (b)" {
		t.Errorf("why it waits: %d %v", code, got)
	}
}
