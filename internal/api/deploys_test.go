package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/cell-platform/api/v1alpha1"
	"github.com/eigen-hq/cell-platform/internal/oci"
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
	// Compose files from a repository or an upload name their ports per
	// service, so a start needs none.
	var composed []client.Object
	for kind, name := range map[string]string{"git": "dep-git", "upload": "dep-up"} {
		d := understoodDeploy(name)
		d.Spec.Input = cellv1.DeployInput{Kind: kind, URL: "https://git.example.com/o/" + name}
		d.Status.Detected = &cellv1.DeployDetected{Kind: "compose"}
		composed = append(composed, d)
	}
	h := newHarness(t, append(composed, understoodDeploy("dep-a"), understoodDeploy("dep-b"), packing, task, done)...)
	ctx := context.Background()

	for _, name := range []string{"dep-git", "dep-up"} {
		if code, body := h.do("POST", "/v0/deploys/"+name+"/start", "admin", map[string]any{"name": "c-" + name, "mode": "personal"}); code != 202 {
			t.Errorf("%s: compose start without a port: %d %v", name, code, body)
		}
	}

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

// registryFake takes pushes as a distribution registry does and keeps the
// manifests by repository and tag.
type registryFake struct {
	mu        sync.Mutex
	manifests map[string][]byte
}

func (f *registryFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	p := strings.TrimPrefix(r.URL.Path, "/v2/")
	switch {
	case strings.Contains(p, "/blobs/uploads/") && r.Method == http.MethodPut:
		w.WriteHeader(http.StatusCreated)
	case strings.Contains(p, "/blobs/uploads/"):
		w.Header().Set("Location", r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
	case strings.Contains(p, "/manifests/") && r.Method == http.MethodPut:
		repo, tag, _ := strings.Cut(p, "/manifests/")
		f.manifests[repo+":"+tag] = body
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// An admin uploads an app's files: the registry keeps them under the
// deploy's name and the deploy reads them as a repository (E-122).
func TestUploadDeploy(t *testing.T) {
	h := newHarness(t)
	upload := func(token, query string, body []byte) (int, any) {
		req, _ := http.NewRequest("POST", h.srv.URL+"/v0/deploys/upload"+query, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := h.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, _ := io.ReadAll(resp.Body)
		h.validate(req, body, resp, data)
		var out any
		_ = json.Unmarshal(data, &out)
		return resp.StatusCode, out
	}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	_, _ = gz.Write([]byte("files"))
	_ = gz.Close()

	if code, _ := upload("admin", "", archive.Bytes()); code != 503 {
		t.Errorf("no builder: %d", code)
	}
	fake := &registryFake{manifests: map[string][]byte{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	h.server.Registry = &oci.Registry{URL: srv.URL, Password: "password-of-16-chars"}
	if code, _ := upload("viewer", "", archive.Bytes()); code != 403 {
		t.Errorf("viewer uploaded: %d", code)
	}
	if code, _ := upload("admin", "", []byte("not an archive")); code != 400 {
		t.Errorf("text: %d", code)
	}
	if code, _ := upload("admin", "?path=../x", archive.Bytes()); code != 400 {
		t.Errorf("path out of the archive: %d", code)
	}
	code, body := upload("admin", "?file=site.tar.gz&path=apps/web/", archive.Bytes())
	name, _ := field(body, "name").(string)
	if code != 201 || field(body, "input", "kind") != "upload" || field(body, "input", "file") != "site.tar.gz" ||
		field(body, "input", "path") != "apps/web" || fake.manifests["sources/"+name+":"+name+"-upload"] == nil {
		t.Fatalf("upload: %d %v", code, body)
	}
	var d cellv1.Deploy
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: name}, &d); err != nil ||
		!strings.HasPrefix(d.Spec.Input.Source, "sources/"+name+"@sha256:") {
		t.Fatalf("deploy %v %+v", err, d.Spec.Input)
	}
}
