package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/oci"
)

func TestDetect(t *testing.T) {
	for _, c := range []struct {
		files      []string
		kind, file string
	}{
		{[]string{"cell.yaml", "compose.yaml", "Dockerfile"}, "manifest", "cell.yaml"},
		{[]string{"docker-compose.yml", "Dockerfile", "package.json"}, "compose", "docker-compose.yml"},
		{[]string{"Dockerfile", "package.json"}, "dockerfile", "Dockerfile"},
		{[]string{"README.md", "go.mod"}, "language", "go.mod"},
		{[]string{"README.md"}, "unknown", ""},
	} {
		files := map[string]string{}
		for _, f := range c.files {
			files[f] = ""
		}
		if kind, file := detect(files); kind != c.kind || file != c.file {
			t.Errorf("%v: %s %s", c.files, kind, file)
		}
	}
}

// A file detection reads in full or not at all: a Compose file past the
// limit fails instead of losing its last services.
func TestSourceFilesTooLarge(t *testing.T) {
	reg, artifact := sourceRegistry(t, "sources/big", map[string]string{
		"app/compose.yaml": strings.Repeat("#", maxDetectText+1), "app/README.md": strings.Repeat("#", maxDetectText+1)})
	_, err := sourceFiles(context.Background(), reg, artifact, "app", readsText)
	if !errors.Is(err, oci.ErrPermanent) || !strings.Contains(err.Error(), "app/compose.yaml is larger than 1 MiB") {
		t.Fatalf("read in part: %v", err)
	}
}

// A detection file that is a link reads as the file it leads to, through
// links of folders too; one that leads to no file, or in a loop, fails.
func TestSourceFilesLinks(t *testing.T) {
	ctx := context.Background()
	reg, artifact := sourceRegistry(t, "sources/links", map[string]string{
		"app/compose.yaml": "-> ../shared/c.yaml", "shared/c.yaml": "services: {}",
		"conf": "-> config", "app/cell.yaml": "-> ../conf/cell.yaml", "config/cell.yaml": "kind: App"})
	files, err := sourceFiles(ctx, reg, artifact, "app", readsText)
	if err != nil || files["compose.yaml"] != "services: {}" || files["cell.yaml"] != "kind: App" {
		t.Fatalf("links: %v %q", err, files)
	}
	// The app's folder is a link.
	reg, artifact = sourceRegistry(t, "sources/folder", map[string]string{
		"web": "-> packages/web", "packages/web/Dockerfile": "FROM nginx", "packages/web/index.html": "hi"})
	if files, err = sourceFiles(ctx, reg, artifact, "web", readsText); err != nil || files["Dockerfile"] != "FROM nginx" || len(files) != 2 {
		t.Fatalf("linked folder: %v %q", err, files)
	}
	for want, tree := range map[string]map[string]string{
		"app/Dockerfile leads to config, which is no file": {"app/Dockerfile": "-> ../config", "config/x": "x"},
		"too many links": {"app/compose.yaml": "-> compose.yml", "app/compose.yml": "-> compose.yaml"},
	} {
		reg, artifact := sourceRegistry(t, "sources/bad", tree)
		if _, err := sourceFiles(ctx, reg, artifact, "app", readsText); !errors.Is(err, oci.ErrPermanent) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

// A fetched Compose file the packer's task cannot quote fails at detection.
func TestComposeTooLargeForPacker(t *testing.T) {
	ctx := context.Background()
	reg, artifact := sourceRegistry(t, "sources/deploy-c", map[string]string{
		"compose.yaml": "services:\n  web:\n    image: nginx\n" + strings.Repeat("#", maxPackerText)})
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "deploy-c"}, Spec: cellv1.DeploySpec{
		Input: cellv1.DeployInput{Kind: "git", URL: "https://example.com/o/stack.git"}}}
	c := fakeClient(k8s.Scheme(), d)
	r := &DeployReconciler{Client: c, Reader: c, Now: time.Now,
		Builder: &Builder{BuildKit: "buildkit", Railpack: "railpack", Source: "platform", Registry: reg}}
	if _, err := r.read(ctx, d); err != nil {
		t.Fatal(err)
	}
	finish(t, c, "deploy-c-fetch", `{"artifact":"`+artifact+`"}`)
	if _, err := r.read(ctx, d); err != nil || !strings.Contains(d.Status.Summary, "more than the packer reads") {
		t.Fatalf("read: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
}

// sourceRegistry serves one source artifact, as the fetch leaves it, and
// returns its reference. A text "-> target" is a link.
func sourceRegistry(t *testing.T, repo string, files map[string]string) (*oci.Registry, string) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, text := range files {
		if target, ok := strings.CutPrefix(text, "-> "); ok {
			_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target})
			continue
		}
		_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(text))})
		_, _ = tw.Write([]byte(text))
	}
	_ = tw.Close()
	_ = gz.Close()
	blob := buf.Bytes()
	m, _ := json.Marshal(oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaImage, ArtifactType: oci.SourceType,
		Layers: []oci.Descriptor{{MediaType: oci.MediaTarGz, Digest: oci.Digest(blob), Size: int64(len(blob))}}})
	serve := map[string][]byte{
		"/v2/" + repo + "/manifests/" + oci.Digest(m): m,
		"/v2/" + repo + "/blobs/" + oci.Digest(blob):  blob,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := serve[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return &oci.Registry{URL: srv.URL, Password: "password-of-16-chars"}, repo + "@" + oci.Digest(m)
}

// finish ends a Job as the cluster would: complete, with its main
// container's termination message.
func finish(t *testing.T, c client.Client, name, message string) {
	ctx := context.Background()
	var job batchv1.Job
	if err := c.Get(ctx, client.ObjectKey{Namespace: buildNamespace, Name: name}, &job); err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(ctx, &job); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-pod", Namespace: buildNamespace,
			Labels: map[string]string{"batch.kubernetes.io/controller-uid": string(job.UID)}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "x"}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "main",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: message}}}}},
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

// A repository's folder with a Dockerfile: the fetch Job brings it in,
// rules read it, the build Job builds it, and the install pins the built
// image by digest from the cell's registry.
func TestDeployBuildsFromGit(t *testing.T) {
	ctx := context.Background()
	reg, artifact := sourceRegistry(t, "sources/deploy-g", map[string]string{
		"README.md": "hi", "web/Dockerfile": "FROM node AS assets\nEXPOSE 9000\nFROM nginx\nEXPOSE 3000\n", "web/index.html": "hi"})
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "deploy-g"}, Spec: cellv1.DeploySpec{
		Input: cellv1.DeployInput{Kind: "git", URL: "https://example.com/o/site.git", Path: "web"}}}
	c := fakeClient(k8s.Scheme(), d)
	r := &DeployReconciler{Client: c, Reader: c, Now: time.Now,
		Builder: &Builder{BuildKit: "buildkit", Railpack: "railpack", Source: "platform", Registry: reg}}

	if _, err := r.read(ctx, d); err != nil || d.Status.Stage != cellv1.DeployReading || d.Status.Job != "deploy-g-fetch" {
		t.Fatalf("fetch: %v %s %s", err, d.Status.Stage, d.Status.Job)
	}
	commit := strings.Repeat("ab", 20)
	finish(t, c, "deploy-g-fetch", `{"commit":"`+commit+`","artifact":"`+artifact+`"}`)
	if _, err := r.read(ctx, d); err != nil || d.Status.Stage != cellv1.DeployUnderstood {
		t.Fatalf("read: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	if det := d.Status.Detected; det.Kind != "dockerfile" || det.Path != "web/Dockerfile" || det.Port != 3000 ||
		d.Status.Name != "web" || !strings.HasPrefix(d.Status.Summary, "Commit abababababab. ") {
		t.Fatalf("detected %+v %s %q", det, d.Status.Name, d.Status.Summary)
	}

	d.Spec.Start = &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "web", Mode: "personal", Owner: "ada"}
	if _, err := r.start(ctx, d); err != nil || d.Status.Stage != cellv1.DeployBuild {
		t.Fatalf("build: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	var job batchv1.Job
	if err := c.Get(ctx, client.ObjectKey{Namespace: buildNamespace, Name: "deploy-g-build"}, &job); err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	if len(spec.InitContainers) != 2 || spec.InitContainers[0].Command[2] != artifact ||
		!strings.Contains(strings.Join(spec.InitContainers[1].Args, " "), "context=/work/src/web") ||
		strings.Join(spec.Containers[0].Command, " ") != "/source push /work/out apps/web:deploy-g" ||
		*spec.AutomountServiceAccountToken {
		t.Fatalf("build job %+v", spec)
	}
	// The operator holds no update on deploys/finalizers.
	if o := job.OwnerReferences; len(o) != 1 || o[0].Name != "deploy-g" || o[0].BlockOwnerDeletion == nil || *o[0].BlockOwnerDeletion {
		t.Fatalf("owner %+v", o)
	}

	finish(t, c, "deploy-g-build", `{"digest":"`+testDigest+`","platforms":["linux/amd64","linux/arm64"],"ports":[80,3000]}`)
	if _, err := r.follow(ctx, d); err != nil || d.Status.Change != "deploy-g-r0" {
		t.Fatalf("install: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	var cr cellv1.ChangeRequest
	if err := c.Get(ctx, client.ObjectKey{Name: "deploy-g-r0"}, &cr); err != nil {
		t.Fatal(err)
	}
	var app cellv1.AppSpec
	if err := json.Unmarshal(cr.Spec.Patch.Raw, &app); err != nil {
		t.Fatal(err)
	}
	img := app.Source.Image
	if img.Repository != "apps.cell.internal/apps/web" || img.Tag != "deploy-g" || app.Version != "abababababab" ||
		app.Digests["abababababab"] != testDigest || app.Access.Port != 3000 {
		t.Fatalf("install %+v %+v", app, img)
	}
}

// An app without a Dockerfile builds with Railpack's plan and listens on
// the PORT the build sets.
func TestBuildJobLanguage(t *testing.T) {
	b := &Builder{BuildKit: "buildkit", Railpack: "railpack", Source: "platform"}
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "deploy-l"},
		Spec: cellv1.DeploySpec{Start: &cellv1.DeployStart{ByID: "uid-ada", Name: "notes"}},
		Status: cellv1.DeployStatus{Source: &cellv1.DeploySource{Artifact: "sources/deploy-l@" + testDigest},
			Detected: &cellv1.DeployDetected{Kind: "language"}}}
	spec := b.buildJob(d).Spec.Template.Spec
	if spec.NodeSelector["node-role.kubernetes.io/control-plane"] != "true" {
		t.Errorf("build runs off the platform image's machine: %v", spec.NodeSelector)
	}
	if len(spec.InitContainers) != 3 || spec.InitContainers[1].Name != "plan" ||
		!strings.Contains(strings.Join(spec.InitContainers[2].Args, " "), "--frontend gateway.v0 --opt source=railpack") {
		t.Fatalf("language build %+v", spec.InitContainers)
	}
}

// With a model provider the packer writes the manifest of a built app
// from the build and the scan (E-316): the image is built once, the
// packer's manifest is recorded with the built image pinned, whatever
// the packer wrote of its tag and digest.
func TestDeployBuildThenPacker(t *testing.T) {
	ctx := context.Background()
	reg, artifact := sourceRegistry(t, "sources/deploy-p", map[string]string{
		"Dockerfile": "FROM node\nEXPOSE 3000\n", ".env.example": "OFFICE_SECRET=\nPORT=3000\n",
		"deploy/docker-compose.yml": "services:\n  office:\n    build: ..\n  postgres:\n    image: postgres:17\n"})
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "deploy-p"}, Spec: cellv1.DeploySpec{
		Input: cellv1.DeployInput{Kind: "git", URL: "https://example.com/o/office.git"}}}
	c := fakeClient(k8s.Scheme(), d, modelsSet())
	r := &DeployReconciler{Client: c, Reader: c, Now: time.Now,
		Builder: &Builder{BuildKit: "buildkit", Railpack: "railpack", Source: "platform", Registry: reg}}
	if _, err := r.read(ctx, d); err != nil {
		t.Fatal(err)
	}
	finish(t, c, "deploy-p-fetch", `{"commit":"`+strings.Repeat("cd", 20)+`","artifact":"`+artifact+`"}`)
	if _, err := r.read(ctx, d); err != nil || d.Status.Detected.Kind != "dockerfile" || d.Status.Detected.Scan == nil ||
		len(d.Status.Detected.Scan.Services) != 2 {
		t.Fatalf("read: %v %s %+v", err, d.Status.Summary, d.Status.Detected)
	}
	d.Spec.Start = &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "office", Mode: "personal", Owner: "ada"}
	if _, err := r.start(ctx, d); err != nil || d.Status.Stage != cellv1.DeployBuild {
		t.Fatalf("build: %v %s", err, d.Status.Summary)
	}
	finish(t, c, "deploy-p-build", `{"digest":"`+testDigest+`","platforms":["linux/amd64","linux/arm64"],"ports":[3000]}`)
	if _, err := r.follow(ctx, d); err != nil || d.Status.Task != "deploy-p-package" || d.Status.Change != "" || d.Status.Stage != cellv1.DeployBuild {
		t.Fatalf("packer: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	var task cellv1.Task
	if err := c.Get(ctx, client.ObjectKey{Name: d.Status.Task}, &task); err != nil ||
		!strings.Contains(task.Spec.Input, "OFFICE_SECRET") || !strings.Contains(task.Spec.Input, "apps.cell.internal/apps/office:deploy-p@"+testDigest) {
		t.Fatalf("packer task: %v %q", err, task.Spec.Input)
	}
	// Built once: a Job gone after its hour builds nothing again.
	var job batchv1.Job
	if err := c.Get(ctx, client.ObjectKey{Namespace: buildNamespace, Name: "deploy-p-build"}, &job); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, &job); err != nil {
		t.Fatal(err)
	}
	if _, err := r.follow(ctx, d); err != nil || d.Status.Stage != cellv1.DeployBuild {
		t.Fatalf("waiting for the packer: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: buildNamespace, Name: "deploy-p-build"}, &job); err == nil {
		t.Fatal("built again")
	}

	task.Status.Assignee = cell.AgentAccount("packer", "uid-p")
	task.Status.Phase = cellv1.RunRunning
	if err := c.Update(ctx, &task); err != nil {
		t.Fatal(err)
	}
	spec := cellv1.AppSpec{Version: "2.1", Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "apps.cell.internal/apps/office", Tag: "latest",
		Env: []corev1.EnvVar{{Name: "PORT", Value: "3000"}}}}, Access: cellv1.Access{Port: 3000},
		Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "postgres"}, Secrets: []string{"office-secret"}}}
	raw, _ := json.Marshal(spec)
	d.Spec.Manifest, d.Spec.Revision = &apiextensionsv1.JSON{Raw: raw}, 1
	d.Spec.ManifestBy = &cellv1.Requester{Kind: "Agent", Name: "packer"}
	if _, err := r.follow(ctx, d); err != nil || d.Status.Change != "deploy-p-r1" {
		t.Fatalf("record: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	var cr cellv1.ChangeRequest
	if err := c.Get(ctx, client.ObjectKey{Name: "deploy-p-r1"}, &cr); err != nil {
		t.Fatal(err)
	}
	var app cellv1.AppSpec
	if err := json.Unmarshal(cr.Spec.Patch.Raw, &app); err != nil {
		t.Fatal(err)
	}
	if img := app.Source.Image; img.Tag != "deploy-p" || app.Version != "2.1" || app.Digests["2.1"] != testDigest ||
		app.Needs.Database == nil || len(app.Needs.Secrets) != 1 || cr.Spec.Requester.Kind != "Agent" {
		t.Fatalf("recorded %+v %+v", app, img)
	}
}

// Detection looks below the folder when it holds nothing it knows, and
// builds the folder's Dockerfile when its Compose file builds it (E-316).
func TestDetectDeep(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		files      map[string]string
		kind, path string
	}{
		{map[string]string{"README.md": "x", "ops/docker/stack/compose.yaml": "services:\n  web:\n    image: nginx\n", "ops/Dockerfile": "FROM x\n"}, "compose", "ops/docker/stack/compose.yaml"},
		{map[string]string{"README.md": "x", "server/Dockerfile": "FROM x\nEXPOSE 8080\n"}, "dockerfile", "server/Dockerfile"},
		{map[string]string{"compose.yaml": "services:\n  web:\n    build: .\n  db:\n    image: postgres\n", "Dockerfile": "FROM x\nEXPOSE 80\n"}, "dockerfile", "Dockerfile"},
		{map[string]string{"compose.yaml": "services:\n  web:\n    image: nginx\n", "Dockerfile": "FROM x\n"}, "compose", "compose.yaml"},
		{map[string]string{"docker-compose.yml": "services:\n  mysql:\n    image: mysql:9\n  postgres:\n    image: postgres:17\n", "pom.xml": "<project/>"}, "language", "pom.xml"},
		{map[string]string{"CMakeLists.txt": "project(x)\n"}, "language", "CMakeLists.txt"},
		{map[string]string{"Api.csproj": "<Project/>", "README.md": "x"}, "language", "Api.csproj"},
		{map[string]string{"gradlew": "#!/bin/sh\n", "build.gradle": "x"}, "language", "gradlew"},
		{map[string]string{"README.md": "run it with docker run ghcr.io/x/y"}, "unknown", ""},
	} {
		reg, artifact := sourceRegistry(t, "sources/deploy-d", tc.files)
		d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "deploy-d"}, Spec: cellv1.DeploySpec{
			Input: cellv1.DeployInput{Kind: "git", URL: "https://example.com/o/x.git"}},
			Status: cellv1.DeployStatus{Source: &cellv1.DeploySource{Artifact: artifact}}}
		c := fakeClient(k8s.Scheme(), d)
		r := &DeployReconciler{Client: c, Reader: c, Now: time.Now,
			Builder: &Builder{BuildKit: "buildkit", Railpack: "railpack", Source: "platform", Registry: reg}}
		if _, err := r.read(ctx, d); err != nil || d.Status.Stage != cellv1.DeployUnderstood || d.Status.Detected == nil || d.Status.Detected.Kind != tc.kind || d.Status.Detected.Path != tc.path {
			t.Errorf("%v: %v %s %+v", tc.files, err, d.Status.Summary, d.Status.Detected)
			continue
		}
		if tc.kind == "dockerfile" {
			d.Spec.Start = &cellv1.DeployStart{Name: "x"}
			args := strings.Join(r.Builder.buildJob(d).Spec.Template.Spec.InitContainers[1].Args, " ")
			if want := "context=" + path.Join("/work/src", path.Dir(tc.path)); !strings.Contains(args, want) {
				t.Errorf("build %s, want %s", args, want)
			}
		}
	}
}

// What rules cannot place, and a build that fails, go to the packer
// (E-316): it reads the source and its scan, a published image for one.
func TestDeployUnknownAndFailedBuildGoToPacker(t *testing.T) {
	ctx := context.Background()
	start := &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "x", Mode: "personal", Owner: "ada"}
	src := &cellv1.DeploySource{Artifact: "sources/d@" + testDigest}
	scan := &cellv1.DeployScan{Files: []cellv1.ScanFile{{Path: "README.md", Kind: "docs"}}}

	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "deploy-u"}, Spec: cellv1.DeploySpec{Input: cellv1.DeployInput{Kind: "git", URL: "https://example.com/o/x.git"}, Start: start},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployUnderstood, Source: src, Detected: &cellv1.DeployDetected{Kind: "unknown", Scan: scan}}}
	c := fakeClient(k8s.Scheme(), d, modelsSet())
	r := &DeployReconciler{Client: c, Reader: c, Now: time.Now}
	if _, err := r.start(ctx, d); err != nil || d.Status.Task != "deploy-u-package" || d.Status.Stage != cellv1.DeployBuild {
		t.Fatalf("unknown: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	var task cellv1.Task
	if err := c.Get(ctx, client.ObjectKey{Name: d.Status.Task}, &task); err != nil || !strings.Contains(task.Spec.Input, "published image") || !strings.Contains(task.Spec.Input, "README.md") {
		t.Fatalf("task %v %q", err, task.Spec.Input)
	}

	b := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "deploy-f"}, Spec: cellv1.DeploySpec{Input: cellv1.DeployInput{Kind: "git", URL: "https://example.com/o/x.git"}, Start: start},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployBuild, Source: src, Detected: &cellv1.DeployDetected{Kind: "dockerfile", Path: "Dockerfile", Scan: scan}}}
	c = fakeClient(k8s.Scheme(), b, modelsSet())
	reg, _ := sourceRegistry(t, "sources/d", map[string]string{"Dockerfile": "FROM x\n"})
	r = &DeployReconciler{Client: c, Reader: c, Now: time.Now, Builder: &Builder{BuildKit: "buildkit", Railpack: "railpack", Source: "platform", Registry: reg}}
	if _, err := r.follow(ctx, b); err != nil {
		t.Fatal(err)
	}
	failBuild(t, c, "deploy-f-build", "step 3/9: npm ci: exit code 1")
	if _, err := r.follow(ctx, b); err != nil || b.Status.Task != "deploy-f-package" || b.Status.Stage != cellv1.DeployBuild {
		t.Fatalf("failed build: %v %s %s", err, b.Status.Stage, b.Status.Summary)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: b.Status.Task}, &task); err != nil || !strings.Contains(task.Spec.Input, "npm ci: exit code 1") {
		t.Fatalf("task %v %q", err, task.Spec.Input)
	}
	// Without a model provider a failed build fails the deploy.
	b2 := b.DeepCopy()
	b2.Name, b2.Status.Task, b2.Status.Stage = "deploy-g", "", cellv1.DeployBuild
	c = fakeClient(k8s.Scheme(), b2)
	r.Client, r.Reader = c, c
	if _, err := r.follow(ctx, b2); err != nil {
		t.Fatal(err)
	}
	failBuild(t, c, "deploy-g-build", "boom")
	if _, err := r.follow(ctx, b2); err != nil || b2.Status.Stage != cellv1.DeployFailed {
		t.Fatalf("no models: %v %s %s", err, b2.Status.Stage, b2.Status.Summary)
	}
}

// failBuild ends a Job as failed, its build container with message.
func failBuild(t *testing.T, c client.Client, name, message string) {
	ctx := context.Background()
	var job batchv1.Job
	if err := c.Get(ctx, client.ObjectKey{Namespace: buildNamespace, Name: name}, &job); err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(ctx, &job); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-pod", Namespace: buildNamespace,
			Labels: map[string]string{"batch.kubernetes.io/controller-uid": string(job.UID)}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "x"}}},
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "build",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: message}}}}},
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
}
