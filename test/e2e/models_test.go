//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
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

// fakeModel is an OpenAI-compatible provider for the test: it lists model
// fake-1 and answers each call, but fails one that says "fail".
const fakeModel = `import http.server, json
class H(http.server.BaseHTTPRequestHandler):
    def send(self, code, body):
        b = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)
    def body(self):
        if self.headers.get("Transfer-Encoding", "").lower() != "chunked":
            return self.rfile.read(int(self.headers.get("Content-Length") or 0))
        out = b""
        while True:
            n = int(self.rfile.readline().split(b";")[0], 16)
            if n == 0:
                self.rfile.readline()
                return out
            out += self.rfile.read(n)
            self.rfile.readline()
    def do_GET(self):
        self.send(200, {"object": "list", "data": [{"id": "fake-1", "object": "model", "owned_by": "e2e"}]})
    def do_POST(self):
        if b"fail" in self.body():
            return self.send(503, {"error": {"message": "down for the test", "type": "server_error"}})
        self.send(200, {"id": "e2e", "object": "chat.completion", "created": 0, "model": "fake-1",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "ok"}, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}})
http.server.ThreadingHTTPServer(("", 8080), H).serve_forever()
`

// Failover between providers (E-280): a provider that fails twice in a row
// pauses for a minute while the next one answers, then serves again. A fake
// provider goes first; the cell's own provider is the next.
func TestModelFailover(t *testing.T) {
	tc := newTestCell(t)
	ctx := context.Background()
	admin := tc.adminAPI(t)
	// The cell's agents would get the fake's answers.
	tc.pauseAgent(t, "ops")
	tc.pauseAgent(t, "packer")

	const ns = "e2e-fake-model"
	labels := map[string]string{"app.kubernetes.io/name": "fake-model"}
	no, yes, nonRoot := false, true, int64(65534)
	objs := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fake"}, Data: map[string]string{"fake.py": fakeModel}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fake"}, Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "fake", Image: "python:3-alpine", Command: []string{"python", "/app/fake.py"},
					Ports:          []corev1.ContainerPort{{ContainerPort: 8080}},
					ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)}}},
					VolumeMounts:   []corev1.VolumeMount{{Name: "app", MountPath: "/app"}},
					SecurityContext: &corev1.SecurityContext{RunAsUser: &nonRoot, RunAsNonRoot: &yes, AllowPrivilegeEscalation: &no,
						Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}}},
				Volumes: []corev1.Volume{{Name: "app", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "fake"}}}}},
			}}}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fake"}, Spec: corev1.ServiceSpec{Selector: labels,
			Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080)}}}},
	}
	for _, o := range objs {
		if err := tc.kube.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if err := tc.kube.Delete(ctx, objs[0]); err != nil {
			t.Errorf("remove namespace %s: %v", ns, err)
		}
	})
	waitFor(t, 3*time.Minute, func() error {
		var d appsv1.Deployment
		if err := tc.kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: "fake"}, &d); err != nil {
			return err
		}
		return check(d.Status.ReadyReplicas == 1, "fake provider not ready: %+v", d.Status)
	})

	before := admin.do(t, http.MethodGet, "/v0/models", nil, http.StatusOK)
	var order []string
	for _, p := range field(before, "providers").([]any) {
		order = append(order, field(p, "name").(string))
	}
	if len(order) == 0 {
		t.Fatal("the cell has no provider to fail over to")
	}
	admin.do(t, http.MethodPut, "/v0/models", map[string]any{"name": "fake", "provider": "openai",
		"baseUrl": "http://fake." + ns + ".svc.cluster.local/v1", "model": "fake-1", "apiKey": "e2e-not-a-key"}, http.StatusOK)
	t.Cleanup(func() {
		if code, body := admin.call(t, http.MethodDelete, "/v0/models/providers/fake", nil); code/100 != 2 {
			t.Errorf("remove the fake provider: %d %v", code, body)
		}
	})
	admin.do(t, http.MethodPut, "/v0/models/routing", map[string]any{"order": append([]string{"fake"}, order...),
		"tokensPerHour": field(before, "tokensPerHour"), "longContext": field(before, "longContext")}, http.StatusOK)

	key := field(admin.do(t, http.MethodPost, "/v0/models/keys", map[string]any{"name": "e2e-failover"}, http.StatusCreated), "key").(string)
	t.Cleanup(func() { admin.call(t, http.MethodDelete, "/v0/models/keys/e2e-failover", nil) })
	call := func(say string) (int, string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"model": cell.ModelAlias, "max_tokens": 5, "messages": []any{map[string]any{"role": "user", "content": say}}})
		req, _ := http.NewRequest(http.MethodPost, "https://"+tc.cfg.Host("models")+"/v1/chat/completions", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := tc.hc.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		data := readBody(t, resp)
		var out struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal([]byte(data), &out)
		if out.Model == "" {
			out.Model = data
		}
		return resp.StatusCode, out.Model
	}
	// The gateway takes the new settings and its first provider answers.
	waitFor(t, 3*time.Minute, func() error {
		code, model := call("Answer with ok.")
		return check(code == http.StatusOK && model == "fake-1", "the fake provider does not answer yet: %d %.200s", code, model)
	})
	for range 2 {
		if code, model := call("fail now"); code < 500 {
			t.Fatalf("the fake provider did not fail: %d %.200s", code, model)
		}
	}
	if code, model := call("Answer with ok."); code != http.StatusOK || model == "fake-1" {
		t.Fatalf("no failover to %s: %d %.200s", order[0], code, model)
	} else {
		t.Logf("after two failures %s answered", model)
	}
	// After its pause the first provider serves again.
	waitFor(t, 3*time.Minute, func() error {
		code, model := call("Answer with ok.")
		return check(code == http.StatusOK && model == "fake-1", "the fake provider does not serve again: %d %.200s", code, model)
	})
}
