package api

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/cell-platform/api/v1alpha1"
)

func understoodDeploy(name string) *cellv1.Deploy {
	return &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: cellv1.DeploySpec{Input: cellv1.DeployInput{Kind: "image", URL: "ghcr.io/o/" + name + ":1"},
			Requester: cellv1.Requester{Kind: "Human", Name: "admin-user"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployUnderstood, Detected: &cellv1.DeployDetected{Kind: "image", Port: 80}}}
}

// A person drops a link, starts it as theirs; the agent packaging a deploy
// reads only that deploy and hands its manifest over instead of installing
// (E-120, E-121, E-124).
func TestDeploys(t *testing.T) {
	packing := understoodDeploy("dep-pack")
	packing.Status.Task = "dep-pack-package"
	task := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "dep-pack-package", Labels: map[string]string{cellv1.LabelDeploy: "dep-pack"}},
		Spec:   cellv1.TaskSpec{Kind: "package", App: "packed", Requester: cellv1.Requester{Kind: "Human", Name: "admin-user"}},
		Status: cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}}
	done := understoodDeploy("dep-done")
	done.Spec.Start = &cellv1.DeployStart{By: "admin-user", Name: "gone", Mode: "company"}
	done.Status.Stage = cellv1.DeployReady
	h := newHarness(t, understoodDeploy("dep-a"), understoodDeploy("dep-b"), packing, task, done)
	ctx := context.Background()

	if code, _ := h.do("POST", "/v0/deploys", "viewer", map[string]any{"kind": "image", "url": "ghcr.io/o/x:1"}); code != 403 {
		t.Errorf("viewer dropped a deploy: %d", code)
	}
	if code, body := h.do("POST", "/v0/deploys", "admin", map[string]any{"kind": "image", "url": "https://ghcr.io/o/x:1"}); code != 400 {
		t.Errorf("image link with a scheme: %d %v", code, body)
	}
	code, body := h.do("POST", "/v0/deploys", "admin", map[string]any{"kind": "image", "url": "ghcr.io/o/x:1"})
	if code != 201 || field(body, "stage") != cellv1.DeployQueued || field(body, "requester", "name") != "admin-user" {
		t.Fatalf("drop: %d %v", code, body)
	}

	code, body = h.do("POST", "/v0/deploys/dep-a/start", "admin", map[string]any{"name": "board", "mode": "personal"})
	if code != 202 || field(body, "start", "owner") != "admin-user" {
		t.Fatalf("start: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/v0/deploys/dep-a/start", "admin", map[string]any{"name": "board", "mode": "personal"}); code != 409 {
		t.Errorf("started twice: %d", code)
	}
	if code, body := h.do("POST", "/v0/deploys/dep-b/start", "admin", map[string]any{"name": "board", "mode": "company"}); code != 409 ||
		!strings.Contains(field(body, "error").(string), "dep-a") {
		t.Errorf("a second deploy of the same app: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/deploys/dep-b/start", "admin", map[string]any{"name": "gone", "mode": "company"}); code != 202 {
		t.Errorf("the name of a removed app whose deploy is ready: %d %v", code, body)
	}

	h.agentTask = "dep-pack-package"
	if code, _ := h.do("GET", "/v0/deploys/dep-pack", "agent", nil); code != 200 {
		t.Errorf("packer reads its deploy: %d", code)
	}
	if code, _ := h.do("GET", "/v0/deploys/dep-a", "agent", nil); code != 403 {
		t.Errorf("packer reads another deploy: %d", code)
	}
	if code, body := h.do("POST", "/v0/apps", "agent", map[string]any{"name": "packed", "manifest": "spec: {}"}); code != 409 ||
		!strings.Contains(field(body, "error").(string), "setDeployManifest") {
		t.Errorf("packer installs past its deploy: %d %v", code, body)
	}

	if code, body := h.do("POST", "/v0/deploys/dep-pack/cancel", "admin", nil); code != 202 || field(body, "cancelled") != true {
		t.Fatalf("cancel: %d %v", code, body)
	}
	var cancelled cellv1.Deploy
	if err := h.kube.Get(ctx, client.ObjectKey{Name: "dep-pack"}, &cancelled); err != nil || cancelled.Spec.CancelledBy != "admin-user" {
		t.Errorf("cancelled by: %v %q", err, cancelled.Spec.CancelledBy)
	}
	if code, body := h.do("POST", "/v0/deploys/dep-pack/cancel", "admin", nil); code != 202 {
		t.Errorf("cancelled again: %d %v", code, body)
	}
}
