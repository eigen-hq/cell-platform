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
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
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
