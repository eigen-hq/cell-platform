package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/oci"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

func understoodDeploy(name string) *cellv1.Deploy {
	return &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: cellv1.DeploySpec{Input: cellv1.DeployInput{Kind: "image", URL: "ghcr.io/o/" + name + ":1"},
			Requester: cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployUnderstood, Detected: &cellv1.DeployDetected{Kind: "image", Port: 80}}}
}

// A person drops a link, starts it as theirs; the agent packaging a deploy
// reads only that deploy and hands its manifest over instead of installing
// (E-186, E-187, E-190).
func TestDeploys(t *testing.T) {
	packing := understoodDeploy("dep-pack")
	packing.Status.Task = "dep-pack-package"
	packing.Spec.Input = cellv1.DeployInput{Kind: "compose", Text: "services:\n  db:\n    environment:\n      DB_PASSWORD: hunter2"}
	task := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "dep-pack-package", Labels: map[string]string{cellv1.LabelDeploy: "dep-pack"}},
		Spec:   cellv1.TaskSpec{Kind: "package", App: "packed", Requester: cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}},
		Status: cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}}
	done := understoodDeploy("dep-done")
	done.Spec.Start = &cellv1.DeployStart{By: "admin-user", ByID: "uid-admin-user", Name: "gone", Mode: "company"}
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
	pasted := understoodDeploy("dep-json")
	pasted.Status.Task = "dep-json-package"
	pasted.Spec.Input = cellv1.DeployInput{Kind: "compose", Text: "{\"services\": {\"web\": {\"image\": \"nginx\"}},\n \"allowedTokens\": [\n  \"tok-one\",\n  \"tok-two\"\n ]}"}
	pastedTask := task.DeepCopy()
	pastedTask.Name, pastedTask.Labels = "dep-json-package", map[string]string{cellv1.LabelDeploy: "dep-json"}
	h := newHarness(t, append(composed, understoodDeploy("dep-a"), understoodDeploy("dep-b"), packing, task, done, pasted, pastedTask)...)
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

	// A secret typed as a setting is refused (E-257).
	secret := map[string]any{"settings": []map[string]string{{"name": "SMTP_PASSWORD", "value": "hunter2"}}}
	if code, body := h.do("POST", "/v0/deploys/dep-a/start", "admin", map[string]any{"name": "board", "mode": "personal", "setup": secret}); code != 400 ||
		!strings.Contains(field(body, "error").(string), "SMTP_PASSWORD looks like a secret") {
		t.Errorf("a secret as a setting: %d %v", code, body)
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
	// What the agent reads reaches the model provider: no secret's value.
	if code, body := h.do("GET", "/v0/deploys/dep-pack", "agent", nil); code != 200 || strings.Contains(fmt.Sprint(body), "hunter2") {
		t.Errorf("agent reads the packed deploy without its secret: %d %v", code, body)
	}
	if code, _ := h.do("GET", "/v0/deploys/dep-pack", "agent", nil); code != 200 {
		t.Errorf("packer reads its deploy: %d", code)
	}
	h.agentTask = "dep-json-package"
	if code, body := h.do("GET", "/v0/deploys/dep-json", "agent", nil); code != 200 || strings.Contains(fmt.Sprint(body), "tok-") {
		t.Errorf("agent reads a pasted JSON without its tokens: %d %v", code, body)
	}
	h.agentTask = "dep-pack-package"
	if code, _ := h.do("GET", "/v0/deploys/dep-a", "agent", nil); code != 403 {
		t.Errorf("packer reads another deploy: %d", code)
	}
	// The source's files can hold secrets: the packer reads its own only.
	if code, body := h.do("GET", "/v0/deploys/dep-pack/files", "agent", nil); code != 409 {
		t.Errorf("packer reads its deploy's files: %d %v", code, body)
	}
	if code, _ := h.do("GET", "/v0/deploys/dep-a/files", "agent", nil); code != 403 {
		t.Errorf("packer reads another deploy's files: %d", code)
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
	upload    []byte
	blobs     map[string][]byte
}

func (f *registryFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blobs == nil {
		f.blobs = map[string][]byte{}
	}
	body, _ := io.ReadAll(r.Body)
	p := strings.TrimPrefix(r.URL.Path, "/v2/")
	switch {
	case strings.Contains(p, "/blobs/uploads/") && r.Method == http.MethodPut:
		f.blobs[r.URL.Query().Get("digest")] = f.upload
		w.WriteHeader(http.StatusCreated)
	case strings.Contains(p, "/blobs/uploads/"):
		if r.Method == http.MethodPost {
			f.upload = nil
		}
		f.upload = append(f.upload, body...)
		w.Header().Set("Location", r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
	case strings.Contains(p, "/manifests/") && r.Method == http.MethodPut:
		repo, tag, _ := strings.Cut(p, "/manifests/")
		f.manifests[repo+":"+tag] = body
		f.manifests[repo+":"+oci.Digest(body)] = body
		w.WriteHeader(http.StatusCreated)
	case strings.Contains(p, "/manifests/") && f.manifests[strings.Replace(p, "/manifests/", ":", 1)] != nil:
		_, _ = w.Write(f.manifests[strings.Replace(p, "/manifests/", ":", 1)])
	case strings.Contains(p, "/blobs/") && f.blobs[p[strings.LastIndex(p, "/")+1:]] != nil:
		_, _ = w.Write(f.blobs[p[strings.LastIndex(p, "/")+1:]])
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// An admin uploads an app's files: the registry keeps them under the
// deploy's name and the deploy reads them as a repository (E-188).
func TestUploadDeploy(t *testing.T) {
	prev := ranDeploy("dep-up", "upload", "up", "")
	prev.Spec.Input.Path = "site"
	// An upload whose first read failed before anyone started it.
	early := understoodDeploy("dep-up-early")
	early.Spec.Input, early.Status.Stage = cellv1.DeployInput{Kind: "upload", Source: "sources/dep-up-early@sha256:1"}, cellv1.DeployFailed
	h := newHarness(t, prev, ranDeploy("dep-img", "image", "img", ""), early)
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
	tagged := func(name string) (n int) {
		for k := range fake.manifests {
			if strings.HasPrefix(k, "sources/"+name+":"+name+"-upload-") {
				n++
			}
		}
		return n
	}
	if code != 201 || field(body, "input", "kind") != "upload" || field(body, "input", "file") != "site.tar.gz" ||
		field(body, "input", "path") != "apps/web" || tagged(name) != 1 {
		t.Fatalf("upload: %d %v", code, body)
	}
	var d cellv1.Deploy
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: name}, &d); err != nil ||
		!strings.HasPrefix(d.Spec.Input.Source, "sources/"+name+"@sha256:") {
		t.Fatalf("deploy %v %+v", err, d.Spec.Input)
	}
	// New files run an upload deploy again, in its folder (E-195).
	code, body = upload("admin", "?again=dep-up", archive.Bytes())
	if code != 201 || field(body, "start", "follows") != "dep-up" || field(body, "input", "path") != "site" {
		t.Errorf("upload again: %d %v", code, body)
	}
	// Of one that waits for its start, a second retry is refused and leaves
	// the accepted upload's tag in place.
	code, body = upload("admin", "?again=dep-up-early", archive.Bytes())
	follow, _ := field(body, "name").(string)
	if code != 201 || field(body, "start") != nil {
		t.Fatalf("upload again before a start: %d %v", code, body)
	}
	if code, _ := upload("admin", "?again=dep-up-early", archive.Bytes()); code != 409 || tagged(follow) != 2 {
		t.Errorf("upload again twice: %d %d", code, tagged(follow))
	}
	if code, _ := upload("admin", "?again=dep-img", archive.Bytes()); code != 400 {
		t.Errorf("an image deploy took files: %d", code)
	}
}

func ranDeploy(name, kind, app string, owner string) *cellv1.Deploy {
	d := understoodDeploy(name)
	d.Spec.Input = cellv1.DeployInput{Kind: kind, URL: "https://git.example.com/o/" + name, Text: "services: {}"}
	d.Spec.Start = &cellv1.DeployStart{By: "admin-user", ByID: "uid-admin-user", Name: app, Mode: "company"}
	if owner != "" {
		d.Spec.Start.By, d.Spec.Start.ByID, d.Spec.Start.Mode, d.Spec.Start.Owner = owner, "uid-"+owner, "personal", owner
	}
	d.Status.Stage = cellv1.DeployReady
	d.Status.Source = &cellv1.DeploySource{Commit: strings.Repeat("a", 40)}
	return d
}

func installOf(deploy, app, uid string) *cellv1.ChangeRequest {
	return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: deploy + "-install", Labels: map[string]string{cellv1.LabelDeploy: deploy}},
		Spec:   cellv1.ChangeRequestSpec{App: app, Action: "install"},
		Status: cellv1.ChangeRequestStatus{AppUID: uid}}
}

func appWithUID(name, uid, owner string) *cellv1.App {
	return &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}, Spec: cellv1.AppSpec{Owner: owner}}
}

// A deploy runs again as a new one that starts by itself and updates the
// app it made, or installs it again once gone; never someone else's app
// (E-195).
func TestAgainDeploy(t *testing.T) {
	running := ranDeploy("dep-run", "git", "busy", "")
	running.Status.Stage = cellv1.DeployBuild
	// One whose first read failed before anyone started it.
	early := understoodDeploy("dep-early")
	early.Status.Stage = cellv1.DeployFailed
	// A later revision installed the app again after it was removed.
	reinstalled := installOf("dep-twice", "twice", "u2")
	reinstalled.Name = "dep-twice-r1"
	h := newHarness(t,
		ranDeploy("dep-twice", "git", "twice", ""), installOf("dep-twice", "twice", "u1"), reinstalled, appWithUID("twice", "u2", ""),
		ranDeploy("dep-notes", "git", "notes", ""), installOf("dep-notes", "notes", "u1"), appWithUID("notes", "u1", ""),
		ranDeploy("dep-ada", "git", "ada-app", "ada"),
		ranDeploy("dep-gone", "image", "gone-app", ""),
		ranDeploy("dep-taken", "git", "taken", ""), appWithUID("taken", "u9", ""),
		ranDeploy("dep-compose", "compose", "stack", ""),
		ranDeploy("dep-cat", "catalog", "cat", ""), ranDeploy("dep-up", "upload", "up", ""), running, early, understoodDeploy("dep-wait"))

	code, body := h.do("POST", "/v0/deploys/dep-notes/again", "admin", nil)
	if code != 201 || field(body, "start", "follows") != "dep-notes" || field(body, "start", "appUID") != "u1" ||
		field(body, "start", "by") != "admin-user" || field(body, "input", "url") != "https://git.example.com/o/dep-notes" {
		t.Fatalf("again: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/deploys/dep-notes/again", "admin", nil); code != 409 || !strings.Contains(field(body, "error").(string), "already") {
		t.Errorf("run again twice: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/deploys/dep-twice/again", "admin", nil); code != 201 || field(body, "start", "appUID") != "u2" {
		t.Errorf("an app installed again: %d %v", code, body)
	}
	code, body = h.do("POST", "/v0/deploys/dep-gone/again", "admin", nil)
	if code != 201 || field(body, "start", "appUID") != nil {
		t.Errorf("a gone app installs again: %d %v", code, body)
	}
	code, body = h.do("POST", "/v0/deploys/dep-early/again", "admin", nil)
	if code != 201 || field(body, "start") != nil || field(body, "input", "url") != "ghcr.io/o/dep-early:1" {
		t.Errorf("a deploy that failed before its start: %d %v", code, body)
	}
	code, body = h.do("POST", "/v0/deploys/dep-compose/again", "admin", map[string]any{"text": "services: {web: {image: x}}"})
	if code != 201 || field(body, "input", "text") != "services: {web: {image: x}}" {
		t.Errorf("a new compose file: %d %v", code, body)
	}
	for name, want := range map[string]int{"dep-ada": 403, "dep-taken": 409, "dep-run": 409, "dep-cat": 400, "dep-up": 400, "dep-none": 404, "dep-wait": 409} {
		if code, body := h.do("POST", "/v0/deploys/"+name+"/again", "admin", nil); code != want {
			t.Errorf("%s: %d %v", name, code, body)
		}
	}
	if code, _ := h.do("POST", "/v0/deploys/dep-taken/again", "viewer", nil); code != 403 {
		t.Errorf("viewer ran a deploy again: %d", code)
	}
	if code, _ := h.do("POST", "/v0/deploys/dep-gone/again", "admin", map[string]any{"text": "x"}); code != 400 {
		t.Errorf("a file for an image deploy: %d", code)
	}
	// Two runs at once: the one that comes second finds the name taken.
	var old cellv1.Deploy
	if err := h.server.Kube.Get(context.Background(), client.ObjectKey{Name: "dep-cat"}, &old); err != nil {
		t.Fatal(err)
	}
	old.Spec.Input.Kind = "image"
	if err := h.server.Kube.Update(context.Background(), &old); err != nil {
		t.Fatal(err)
	}
	if err := h.server.Kube.Create(context.Background(), ranDeploy(followName(&old), "git", "elsewhere", "")); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("POST", "/v0/deploys/dep-cat/again", "admin", nil); code != 409 || !strings.Contains(field(body, "error").(string), "already") {
		t.Errorf("run again at once: %d %v", code, body)
	}
}

func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// gitFake advertises a repository's refs as smart HTTP does.
func gitFake(t *testing.T, refs ...string) *httptest.Server {
	body := pkt("# service=git-upload-pack\n") + "0000"
	for i, r := range refs {
		if i == 0 {
			r += "\x00multi_ack symref=HEAD:refs/heads/main"
		}
		body += pkt(r + "\n")
	}
	body += "0000"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/o/a/info/refs" || r.URL.Query().Get("service") != "git-upload-pack" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A branch's new commit runs its deploy again, once; a pinned commit, the
// same commit and a gone app do not (E-195).
func TestWatchCommits(t *testing.T) {
	head, tag, peeled := strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
	srv := gitFake(t, head+" HEAD", head+" refs/heads/main", tag+" refs/tags/v1", peeled+" refs/tags/v1^{}")
	old := gitClient
	gitClient = srv.Client()
	t.Cleanup(func() { gitClient = old })
	ctx := context.Background()
	for ref, want := range map[string]string{"": head, "main": head, "refs/heads/main": head, "v1": peeled, "nope": ""} {
		if got, err := remoteCommit(ctx, srv.URL+"/o/a", ref); err != nil || got != want {
			t.Errorf("ref %q: %q %v", ref, got, err)
		}
	}
	if _, err := remoteCommit(ctx, srv.URL+"/o/b", ""); err == nil {
		t.Error("a missing repository answered")
	}

	git := func(name, ref, app, commit string) *cellv1.Deploy {
		d := ranDeploy(name, "git", app, "ada")
		d.Spec.Input.URL, d.Spec.Input.Ref, d.Status.Source.Commit = srv.URL+"/o/a", ref, commit
		return d
	}
	h := newHarness(t,
		git("w-new", "main", "wa", strings.Repeat("a", 40)), installOf("w-new", "wa", "ua"), appWithUID("wa", "ua", "ada"),
		git("w-same", "", "wb", head), appWithUID("wb", "ub", "ada"),
		git("w-pinned", strings.Repeat("a", 40), "wc", strings.Repeat("a", 40)), appWithUID("wc", "uc", "ada"),
		git("w-gone", "main", "wd", strings.Repeat("a", 40)),
		// Runs that failed before they read their commit: one an hour ago
		// tries again, one just now waits.
		git("w-base", "main", "we", strings.Repeat("a", 40)), installOf("w-base", "we", "ue"), appWithUID("we", "ue", "ada"),
		failedEarly(git("w-retry", "main", "we", ""), "w-base", "ue", 2*time.Hour),
		git("w-base2", "main", "wf", strings.Repeat("a", 40)), installOf("w-base2", "wf", "uf"), appWithUID("wf", "uf", "ada"),
		failedEarly(git("w-wait", "main", "wf", ""), "w-base2", "uf", 10*time.Minute),
		// A locked account and one that lost the right update nothing.
		git("w-locked", "main", "wg", strings.Repeat("a", 40)), appWithUID("wg", "ug", "bob"),
		git("w-demoted", "main", "wh", strings.Repeat("a", 40)), appWithUID("wh", "uh", "cy"))
	h.server.Identity.(*fakeIdentity).users = map[string]keycloak.User{
		"ada": {UID: "uid-ada", Username: "ada", Groups: []string{GroupAdmins}, Active: true},
		"bob": {UID: "uid-bob", Username: "bob", Groups: []string{GroupAdmins}},
		"cy":  {UID: "uid-cy", Username: "cy", Groups: []string{GroupViewers}, Active: true}}
	for _, n := range []string{"w-locked", "w-demoted"} {
		var d cellv1.Deploy
		if err := h.kube.Get(ctx, client.ObjectKey{Name: n}, &d); err != nil {
			t.Fatal(err)
		}
		d.Spec.Start.By = map[string]string{"w-locked": "bob", "w-demoted": "cy"}[n]
		d.Spec.Start.Owner, d.Spec.Start.ByID = d.Spec.Start.By, "uid-"+d.Spec.Start.By
		if err := h.kube.Update(ctx, &d); err != nil {
			t.Fatal(err)
		}
	}
	mem := &store.Memory{}
	h.server.Actions = mem
	for range 2 {
		if err := h.server.watchCommits(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if all, _ := mem.Actions(ctx, store.ActionFilter{Limit: 10}); len(all) != 2 || all[0].Action != "redeploy" ||
		all[0].Outcome != store.Succeeded || all[1].Outcome != store.Succeeded {
		t.Errorf("runs again on the record: %+v", all)
	}
	var list cellv1.DeployList
	if err := h.kube.List(ctx, &list); err != nil {
		t.Fatal(err)
	}
	again := map[string]cellv1.Deploy{}
	for _, d := range list.Items {
		if d.Spec.Requester.Kind == "Operator" {
			again[d.Spec.Start.Follows] = d
		}
	}
	if n := again["w-new"]; len(again) != 2 || n.Spec.Start.AppUID != "ua" || n.Spec.Start.By != "ada" || n.Spec.Start.Owner != "ada" ||
		again["w-retry"].Spec.Start.AppUID != "ue" {
		t.Fatalf("runs again: %+v", again)
	}
}

// failedEarly makes d a follow-up of follows that failed before it read
// its commit, started age before the harness's clock.
func failedEarly(d *cellv1.Deploy, follows, uid string, age time.Duration) *cellv1.Deploy {
	d.Status.Stage, d.Status.Source = cellv1.DeployFailed, nil
	d.Spec.Start.Follows, d.Spec.Start.AppUID = follows, uid
	d.CreationTimestamp = metav1.NewTime(time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC).Add(-age))
	return d
}

// The packer reads the source a deploy fetched: a folder's entries, a
// file's text, never anything past the source (E-195).
func TestListDeployFiles(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(&registryFake{manifests: map[string][]byte{}})
	t.Cleanup(srv.Close)
	reg := &oci.Registry{URL: srv.URL, Password: "password-of-16-chars"}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	files := []struct{ name, body, link string }{
		{"app/compose.yaml", "services:\n  web:\n    env_file: [{path: conf/web.conf}]\nsecrets:\n  db:\n    file: ./conf/db.txt\n  api:\n    file: conf/api.txt\n  key:\n    file: conf/d/key.txt\n", ""},
		{"app/conf/api.txt", "", "real.txt"}, {"app/conf/real.txt", "hunter2", ""},
		// Links into files and folders: what they are named for holds
		// where they lead.
		{"app/conf/d", "", "../../x/real"}, {"x/real/key.txt", "hunter2", ""},
		{"x/secrets", "", "vault"}, {"x/vault/db.yaml", "user: a", ""},
		{"app/conf/.npmrc", "", "plain.txt"}, {"app/conf/plain.txt", "_auth=hunter2", ""},
		{"x/ext.yaml", "services:\n  w:\n    extends: {file: base.yaml, service: w}\n", ""},
		{"x/var.yaml", "secrets:\n  a:\n    file: ${DIR}/a\n", ""},
		{"o/.docker/config.json", `{"auths":{"ghcr.io":{"auth":"dTpw"}}}`, ""},
		{"o/tokens.json", `{"allowedTokens":["tok-one","tok-two"],"port":80}`, ""},
		{"o/big.json", `{"allowedTokens":["tok-one","tok-two"],"pad":"` + strings.Repeat("a", maxFileText) + `"}`, ""},
		{"o/secret.yaml", "data:\n  a: " + strings.Repeat("QQ", maxFileText) + "\nkind: Secret\n", ""},
		{"o/compose.yaml", "services:\n  w: {}\n", ""}, {"o/compose.override.yaml", "secrets:\n  k:\n    file: ./k.txt\n", ""}, {"o/k.txt", "hunter2", ""},
		{"app/conf/nginx.conf", "server {}", ""}, {"app/conf/db.txt", "hunter2", ""}, {"app/conf/web.conf", "A=hunter2", ""},
		{"app/latest", "", "compose.yaml"}, {"app/logo.png", "\xff\xfe", ""}, {"app/empty/", "", ""},
		// Past the most read: a picture stays binary, a text cut inside a
		// character stays text.
		{"big/logo.png", "\x89PNG" + strings.Repeat("\xff", maxFileText), ""},
		{"big/conf.xml", strings.Repeat("<a/>", maxFileText/4), ""},
		{"big/notes.txt", strings.Repeat("a", maxFileText-1) + "\u00e9 and more", ""},
		// Secrets stay back: an env file gives its names only.
		{"app/.env", "# db\nexport DB_URL=postgres://u:pw@db/app\nKEY=\"-----BEGIN\nAAAA==\n-----END\"\nPORT = 80\n", ""},
		{"app/tls.KEY", "-----BEGIN PRIVATE KEY-----", ""},
		{"app/conf/secrets/db.yaml", "password: pw", ""},
		{"app/kube/db.yaml", "apiVersion: v1\nkind: Secret\ndata:\n  DATABASE_URL: cG9zdGdyZXM6Ly9h\n", ""},
		{"app/conf/datasources.yaml", "datasources:\n  - url: postgres://grafana:hunter2@db:5432/g\n    basicAuthPassword: hunter2\n    secureJsonData:\n      \"api_key\": \"hunter2\"\n    user: grafana\n    json: {\"user\":\"a\",\"clientSecret\":\"hun\\\"ter2\",\"port\":5}\n    conn: Server=db;User Id=sa;Password=hunter2;\n    clientSecret: |\n      hunter2\n\n      hunter3\n    port: 5\n    conn2: Server=db;Password=\"hun;ter 2\";\n", ""},
	}
	for i := range 200 {
		files = append(files, struct{ name, body, link string }{fmt.Sprintf("many/%0200d", i), "", ""})
	}
	for _, f := range files {
		h := &tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg}
		switch {
		case f.link != "":
			h.Typeflag, h.Linkname = tar.TypeSymlink, f.link
		case strings.HasSuffix(f.name, "/"):
			h.Typeflag = tar.TypeDir
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(f.body))
	}
	_ = tw.Close()
	_ = gz.Close()
	ref, err := reg.PushSource(ctx, "sources/dep-src", "dep-src", oci.SourceType, oci.MediaTarGz, &archive, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	d := ranDeploy("dep-src", "git", "src", "")
	d.Status.Source.Artifact = ref
	d.Status.Detected = &cellv1.DeployDetected{Kind: "compose", Path: "app/compose.yaml"}
	// A Compose file behind a link: read where the link leads.
	link := ranDeploy("dep-link", "git", "src", "")
	link.Status.Source.Artifact, link.Status.Detected = ref, &cellv1.DeployDetected{Kind: "compose", Path: "app/latest"}
	ext, vars := ranDeploy("dep-ext", "git", "src", ""), ranDeploy("dep-var", "git", "src", "")
	ext.Status.Source.Artifact, ext.Status.Detected = ref, &cellv1.DeployDetected{Kind: "compose", Path: "x/ext.yaml"}
	vars.Status.Source.Artifact, vars.Status.Detected = ref, &cellv1.DeployDetected{Kind: "compose", Path: "x/var.yaml"}
	// A secret the override file beside it names stays back too.
	ovr := ranDeploy("dep-ovr", "git", "src", "")
	ovr.Status.Source.Artifact, ovr.Status.Detected = ref, &cellv1.DeployDetected{Kind: "compose", Path: "o/compose.yaml"}
	// A Compose file beside an app found by its manifest names secrets too.
	man := ranDeploy("dep-man", "git", "src", "")
	man.Status.Source.Artifact, man.Status.Detected = ref, &cellv1.DeployDetected{Kind: "manifest", Path: "app/cell.yaml"}
	h := newHarness(t, d, link, ext, vars, ovr, man, ranDeploy("dep-none", "git", "none", ""))
	if code, _ := h.do("GET", "/v0/deploys/dep-src/files", "admin", nil); code != 503 {
		t.Errorf("no registry: %d", code)
	}
	h.server.Registry = reg

	code, body := h.do("GET", "/v0/deploys/dep-src/files?path=app/", "admin", nil)
	got := []string{}
	for _, f := range field(body, "files").([]any) {
		m := f.(map[string]any)
		got = append(got, fmt.Sprint(m["name"], " ", m["kind"], " ", m["target"]))
	}
	if code != 200 || field(body, "path") != "app" || strings.Join(got, ", ") !=
		".env file <nil>, compose.yaml file <nil>, conf folder <nil>, empty folder <nil>, kube folder <nil>, latest link compose.yaml, logo.png file <nil>, tls.KEY file <nil>" {
		t.Errorf("folder: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/deploys/dep-src/files", "admin", nil); code != 200 || len(field(body, "files").([]any)) != 5 {
		t.Errorf("top: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/deploys/dep-src/files?path=big/logo.png", "admin", nil); code != 200 || field(body, "binary") != true || field(body, "text") != nil {
		t.Errorf("big picture: %d %v", code, field(body, "binary"))
	}
	if code, body := h.do("GET", "/v0/deploys/dep-src/files?path=big/notes.txt", "admin", nil); code != 200 || field(body, "truncated") != true ||
		field(body, "text") != strings.Repeat("a", maxFileText-1) {
		t.Errorf("big text: %d %v %v", code, field(body, "truncated"), field(body, "binary"))
	}
	if code, body := h.do("GET", "/v0/deploys/dep-src/files?path=big/conf.xml", "admin", nil); code != 200 || field(body, "truncated") != true ||
		!strings.HasPrefix(fmt.Sprint(field(body, "text")), "<a/><a/>") || len(mustJSON(body)) > maxAnswer {
		t.Errorf("escaped text: %d %v %d", code, field(body, "truncated"), len(mustJSON(body)))
	}
	if code, body := h.do("GET", "/v0/deploys/dep-src/files?path=many", "admin", nil); code != 200 || field(body, "truncated") != true ||
		len(field(body, "files").([]any)) < 50 || len(mustJSON(body)) > maxAnswer {
		t.Errorf("long names: %d %v %d", code, field(body, "truncated"), len(mustJSON(body)))
	}
	if code, body := h.do("GET", "/v0/deploys/dep-src/files?path=app/empty", "admin", nil); code != 200 || field(body, "files") != nil {
		t.Errorf("empty folder: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/deploys/dep-src/files?path=app/conf/nginx.conf", "admin", nil); code != 200 || field(body, "text") != "server {}" {
		t.Errorf("file: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/deploys/dep-src/files?path=app/logo.png", "admin", nil); code != 200 || field(body, "binary") != true || field(body, "text") != nil {
		t.Errorf("binary: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/deploys/dep-src/files?path=app/.env", "admin", nil); code != 200 || field(body, "text") != "DB_URL=\nKEY=\nPORT=" || field(body, "withheld") == nil {
		t.Errorf("env file: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/deploys/dep-src/files?path=app/conf/datasources.yaml", "admin", nil); code != 200 || field(body, "withheld") == nil ||
		field(body, "text") != "datasources:\n  - url: postgres://grafana:<withheld>@db:5432/g\n    basicAuthPassword: <withheld>\n    secureJsonData:\n      \"api_key\": <withheld>\n    user: grafana\n    json: {\"user\":\"a\",\"clientSecret\":\"<withheld>\",\"port\":5}\n    conn: Server=db;User Id=sa;Password=<withheld>;\n    clientSecret: <withheld>\n\n    port: 5\n    conn2: Server=db;Password=<withheld>;\n" {
		t.Errorf("secret values: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/deploys/dep-src/files?path=app/conf/web.conf", "admin", nil); code != 200 || field(body, "text") != "A=" {
		t.Errorf("compose env file: %d %v", code, body)
	}
	for _, p := range []string{"app/tls.KEY", "app/conf/secrets/db.yaml", "app/conf/db.txt", "app/conf/real.txt", "x/real/key.txt", "app/conf/plain.txt", "x/vault/db.yaml", "app/kube/db.yaml"} {
		if code, body := h.do("GET", "/v0/deploys/dep-src/files?path="+p, "admin", nil); code != 200 || field(body, "text") != nil || field(body, "withheld") == nil {
			t.Errorf("%s: %d %v", p, code, body)
		}
	}
	for path, want := range map[string]int{"dep-ext/files": 409, "dep-var/files": 409, "dep-src/files?path=../../etc/passwd": 404, "dep-src/files?path=app/nope": 404, "dep-none/files": 409} {
		if code, body := h.do("GET", "/v0/deploys/"+path, "admin", nil); code != want {
			t.Errorf("%s: %d %v", path, code, body)
		}
	}
	if code, body := h.do("GET", "/v0/deploys/dep-link/files?path=app/conf/db.txt", "admin", nil); code != 200 || field(body, "withheld") == nil {
		t.Errorf("linked Compose file: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/deploys/dep-ovr/files?path=o/k.txt", "admin", nil); code != 200 || field(body, "withheld") == nil {
		t.Errorf("override file: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/deploys/dep-man/files?path=app/conf/db.txt", "admin", nil); code != 200 || field(body, "withheld") == nil {
		t.Errorf("Compose file beside a manifest: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/deploys/dep-ovr/files?path=o/.docker/config.json", "admin", nil); code != 200 || field(body, "withheld") == nil || field(body, "text") != nil {
		t.Errorf("Docker login: %d %v", code, field(body, "withheld"))
	}
	if code, body := h.do("GET", "/v0/deploys/dep-ovr/files?path=o/tokens.json", "admin", nil); code != 200 || field(body, "withheld") == nil ||
		strings.Contains(fmt.Sprint(field(body, "text")), "tok-") {
		t.Errorf("a list of tokens: %d %v", code, field(body, "text"))
	}
	if code, body := h.do("GET", "/v0/deploys/dep-ovr/files?path=o/big.json", "admin", nil); code != 200 || field(body, "withheld") == nil ||
		field(body, "truncated") != true || strings.Contains(fmt.Sprint(field(body, "text")), "tok-") {
		t.Errorf("a list of tokens past the preview: %d %v", code, field(body, "withheld"))
	}
	if code, body := h.do("GET", "/v0/deploys/dep-ovr/files?path=o/secret.yaml", "admin", nil); code != 200 || field(body, "withheld") == nil || field(body, "text") != nil {
		t.Errorf("Secret with its kind past the preview: %d %v", code, field(body, "withheld"))
	}
}

// A person enters what only they know for an app: written to the cell's
// store, never shown back; a personal app's are its owner's alone (E-199).
func TestDeployCredentials(t *testing.T) {
	asked := []cellv1.DeployCredential{{Name: "API_KEY", Description: "The mail service's key."}, {Name: "TOKEN"}}
	company := ranDeploy("dep-key", "image", "keyed", "")
	company.Status.Credentials, company.Spec.Start.At = asked, metav1.Now()
	personal := ranDeploy("dep-mine", "image", "mine", "ada")
	personal.Status.Credentials = asked
	// An older deploy of the same app (removed, then installed anew).
	older := ranDeploy("dep-old", "image", "keyed", "")
	older.Status.Credentials = asked
	company.CreationTimestamp = metav1.Now()
	older.CreationTimestamp = metav1.NewTime(company.CreationTimestamp.Add(-time.Hour))
	// A deploy whose app was removed since.
	removed := ranDeploy("dep-gone", "image", "gone", "")
	removed.Status.Credentials = asked
	// A failed install that made its app takes a corrected value; a run
	// again of another app of the name takes none.
	failed := ranDeploy("dep-fail", "image", "flaky", "")
	failed.Status.Stage, failed.Status.Credentials = cellv1.DeployFailed, asked
	other := ranDeploy("dep-other", "image", "keyed", "")
	other.Status.Stage, other.Status.Credentials, other.Spec.Start.AppUID = cellv1.DeployBuild, asked, "u-before"
	// A company update waiting for its admin: a value the running app reads
	// changes with the update, a new one before it.
	update := ranDeploy("dep-upd", "image", "live", "")
	update.Status.Stage, update.Spec.Start.AppUID = cellv1.DeployWaitingForApproval, "u-live"
	update.Status.Credentials = append(asked, cellv1.DeployCredential{Name: "NEW_KEY"})
	live := appWithUID("live", "u-live", "")
	live.Spec.Needs.Credentials = []cellv1.Credential{{Name: "API_KEY"}}
	flaky := appWithUID("flaky", "u-flaky", "")
	flaky.Spec.Needs.Credentials = live.Spec.Needs.Credentials
	// An approved update that is not yet written to its app (its backup
	// runs) keeps the running app's value; once written, it takes one.
	running := ranDeploy("dep-run", "image", "live", "")
	running.Status.Stage, running.Spec.Start.AppUID, running.Status.Change = cellv1.DeployStartStage, "u-live", "chg-run"
	running.Status.Credentials = asked
	applied := running.DeepCopy()
	applied.Name, applied.Status.Change = "dep-applied", "chg-applied"
	typo := ranDeploy("dep-typo", "image", "typo", "")
	typo.Spec.Revision, typo.Status.Stage, typo.Status.Credentials = 1, cellv1.DeployWaitingForYou, []cellv1.DeployCredential{{Name: "API_KY"}}
	typo.Spec.Start.At = metav1.Now()
	rolled := running.DeepCopy()
	rolled.Name, rolled.Status.Change = "dep-rolled", "chg-rolled"
	at := metav1.Now()
	chgRun := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "chg-run"}, Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRunning}}
	chgApplied := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "chg-applied"}, Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRunning, AppliedAt: &at}}
	chgRolled := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "chg-rolled"}, Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRolledBack, AppliedAt: &at}}
	// A company install whose app runs and is checked takes a correction.
	checked := ranDeploy("dep-chk", "image", "checked", "")
	checked.Status.Stage, checked.Status.Credentials = cellv1.DeployCheck, asked
	checkedApp := appWithUID("checked", "u-chk", "")
	checkedApp.Spec.Needs.Credentials = live.Spec.Needs.Credentials
	h := newHarness(t, company, personal, older, understoodDeploy("dep-new"), removed, failed, other, update, live,
		appWithUID("keyed", "u-keyed", ""), installOf("dep-key", "keyed", "u-keyed"),
		flaky, installOf("dep-fail", "flaky", "u-flaky"), checked, checkedApp, installOf("dep-chk", "checked", "u-chk"),
		running, applied, rolled, chgRun, chgApplied, chgRolled, typo)
	ctx := context.Background()
	put := func(deploy, token string, values map[string]string) (int, any) {
		return h.do("PUT", "/v0/deploys/"+deploy+"/credentials", token, map[string]any{"values": values})
	}

	if code, body := put("dep-key", "admin", map[string]string{"API_KEY": "s3cret"}); code != 204 {
		t.Fatalf("enter: %d %v", code, body)
	}
	// A second entry adds to the first and corrects it.
	if code, body := put("dep-key", "admin", map[string]string{"TOKEN": "t0ken"}); code != 204 {
		t.Fatalf("enter another: %d %v", code, body)
	}
	var store corev1.Secret
	key := client.ObjectKey{Namespace: cell.CredentialsNamespace, Name: cell.CredentialStore("keyed", "")}
	if err := h.kube.Get(ctx, key, &store); err != nil || string(store.Data["API_KEY"]) != "s3cret" || string(store.Data["TOKEN"]) != "t0ken" {
		t.Fatalf("store: %v %v", err, store.Data)
	}
	code, body := h.do("GET", "/v0/deploys/dep-key", "admin", nil)
	if code != 200 || len(field(body, "credentials").([]any)) != 2 || strings.Contains(fmt.Sprint(body), "s3cret") {
		t.Errorf("deploy shows its credentials, never a value: %d %v", code, body)
	}
	// Only a deploy takes credentials: a direct install of an app that
	// asks for them would wait forever.
	manifest := map[string]any{"needs": map[string]any{"credentials": []any{map[string]any{"name": "API_KEY"}}}}
	if code, body := h.do("POST", "/v0/apps", "admin", map[string]any{"name": "direct", "manifest": manifest}); code != 400 {
		t.Errorf("direct install with credentials: %d %v", code, body)
	}
	// A manifest that misspells a credential is corrected while it waits.
	if code, body := h.do("PUT", "/v0/deploys/dep-typo/manifest", "admin", map[string]any{"manifest": manifest}); code != 202 {
		t.Errorf("correct a manifest waiting for credentials: %d %v", code, body)
	}
	patch := map[string]any{"needs": map[string]any{"credentials": []any{map[string]any{"name": "API_KEY"}, map[string]any{"name": "NEW_KEY"}}}}
	if code, body := h.do("PATCH", "/v0/apps/live", "admin", map[string]any{"patch": patch}); code != 400 {
		t.Errorf("direct update with a new credential: %d %v", code, body)
	}
	for _, c := range []struct {
		deploy, token string
		values        map[string]string
		want          int
	}{
		{"dep-key", "admin", map[string]string{"OTHER": "x"}, 400},
		{"dep-key", "viewer", map[string]string{"API_KEY": "x"}, 403},
		{"dep-mine", "admin", map[string]string{"API_KEY": "x"}, 403},
		{"dep-new", "admin", map[string]string{"API_KEY": "x"}, 409},
		{"dep-old", "admin", map[string]string{"API_KEY": "x"}, 409},
		{"dep-gone", "admin", map[string]string{"API_KEY": "x"}, 409},
		{"dep-other", "admin", map[string]string{"API_KEY": "x"}, 409},
		{"dep-fail", "admin", map[string]string{"API_KEY": "x"}, 204},
		{"dep-fail", "admin", map[string]string{"TOKEN": "x"}, 409},
		{"dep-chk", "admin", map[string]string{"API_KEY": "x"}, 204},
		{"dep-upd", "admin", map[string]string{"API_KEY": "x"}, 409},
		{"dep-upd", "admin", map[string]string{"NEW_KEY": "x"}, 204},
		{"dep-run", "admin", map[string]string{"API_KEY": "x"}, 409},
		{"dep-applied", "admin", map[string]string{"API_KEY": "x"}, 204},
		{"dep-rolled", "admin", map[string]string{"API_KEY": "x"}, 409},
	} {
		if code, body := put(c.deploy, c.token, c.values); code != c.want {
			t.Errorf("%s by %s %v: %d %v, want %d", c.deploy, c.token, c.values, code, body, c.want)
		}
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// Adjust starts what a deploy prepared again with the person's change
// (E-355): a new deploy of the same input, the setup chosen before kept
// under the new one, an upload read from the first deploy's files; the
// first one ends.
func TestAdjustDeploy(t *testing.T) {
	up := understoodDeploy("dep-up")
	up.Spec.Input = cellv1.DeployInput{Kind: "upload", Source: "sources/dep-up@sha256:" + strings.Repeat("a", 64), File: "app.zip"}
	up.Spec.Start = &cellv1.DeployStart{By: "admin-user", ByID: "uid-admin-user", Name: "board", Mode: "company",
		Setup: &cellv1.DeploySetup{Cache: &cellv1.SetupBlock{Use: true}}}
	up.Status.Stage = cellv1.DeployWaitingForApproval
	h := newHarness(t, up, understoodDeploy("dep-fresh"))
	ctx := context.Background()
	if code, body := h.do("POST", "/v0/deploys/dep-fresh/adjust", "admin", map[string]any{"name": "fresh", "mode": "company"}); code != 409 {
		t.Errorf("adjusting a deploy not started: %d %v", code, body)
	}
	code, body := h.do("POST", "/v0/deploys/dep-up/adjust", "admin", map[string]any{"name": "board", "mode": "company",
		"setup": map[string]any{"database": map[string]any{"use": true, "engine": "mariadb"}}})
	if code != 201 {
		t.Fatalf("adjust: %d %v", code, body)
	}
	var made cellv1.Deploy
	if err := h.kube.Get(ctx, client.ObjectKey{Name: field(body, "name").(string)}, &made); err != nil {
		t.Fatal(err)
	}
	if st := made.Spec.Start; made.Spec.Input.From != "dep-up" || st.By != "admin-user" || st.Setup.Cache == nil || st.Setup.Database.Engine != "mariadb" {
		t.Errorf("adjusted deploy: %+v %+v", made.Spec.Input, made.Spec.Start)
	}
	var old cellv1.Deploy
	if err := h.kube.Get(ctx, client.ObjectKey{Name: "dep-up"}, &old); err != nil || !old.Spec.Cancelled {
		t.Errorf("the first deploy runs on: %v %v", err, old.Spec.Cancelled)
	}
	if code, _ := h.do("POST", "/v0/deploys/dep-up/adjust", "admin", map[string]any{"name": "board", "mode": "company"}); code != 409 {
		t.Errorf("adjusting a cancelled deploy: %d", code)
	}
}

// An image that names no port starts without one when an agent runs: the
// packer looks it up (E-355). Without one the person is asked plainly.
func TestStartImageWithoutPort(t *testing.T) {
	d := understoodDeploy("dep-noport")
	d.Status.Detected.Port = 0
	h := newHarness(t, d)
	if code, body := h.do("POST", "/v0/deploys/dep-noport/start", "admin", map[string]any{"name": "noport", "mode": "company"}); code != 400 ||
		!strings.Contains(fmt.Sprint(body), "Which port") {
		t.Fatalf("no agent, no port: %d %v", code, body)
	}
	status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsStatus},
		Data: map[string]string{cell.ModelsStatusKey: `{"configured":true,"model":"anthropic/m1","providers":[{"name":"anthropic","provider":"anthropic","model":"m1"}]}`}}
	if err := h.kube.Create(context.Background(), status); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("POST", "/v0/deploys/dep-noport/start", "admin", map[string]any{"name": "noport", "mode": "company"}); code != 202 {
		t.Fatalf("an agent looks the port up: %d %v", code, body)
	}
}

// An agent's deploy is a proposal of an image, a repository or a catalog
// app, nothing pasted (E-355).
func TestProposeDeploy(t *testing.T) {
	for body, ok := range map[string]bool{
		`{"kind":"image","url":"mattermost/mattermost-team-edition:10.5"}`: true,
		`{"kind":"git","url":"https://codeberg.org/o/app"}`:                true,
		`{"kind":"catalog","catalog":"forgejo"}`:                           true,
		`{"kind":"image"}`:                                                 false,
		`{"kind":"compose","text":"services: {}"}`:                         false,
	} {
		if _, _, err := proposeDeploy([]byte(body)); (err == nil) != ok {
			t.Errorf("%s: %v", body, err)
		}
	}
}
