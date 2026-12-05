package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

func TestRender(t *testing.T) {
	data := map[string]any{
		"database": map[string]any{"host": "db-rw.app-x.svc", "secretName": "db-credentials"},
		"access":   map[string]any{"host": "x.cell.localhost"},
	}
	in := cellv1.ImageSource{
		Repository: "nextcloud",
		Env: []corev1.EnvVar{
			{Name: "HOST", Value: "{{ .database.host }}"},
			{Name: "URL", Value: `https://{{ .access.host }}/"quoted"`},
			{Name: "PW", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "{{ .database.secretName }}"}, Key: "password"}}},
		},
		Files: []cellv1.File{{Path: "/hook.sh", Content: "#!/bin/sh\necho ${HOME} {{ .access.host }}\n"}},
	}
	out, err := render(in, data)
	if err != nil {
		t.Fatal(err)
	}
	if out.Env[0].Value != "db-rw.app-x.svc" || out.Env[1].Value != `https://x.cell.localhost/"quoted"` ||
		out.Env[2].ValueFrom.SecretKeyRef.Name != "db-credentials" {
		t.Errorf("env not rendered: %+v", out.Env)
	}
	if out.Files[0].Content != "#!/bin/sh\necho ${HOME} x.cell.localhost\n" {
		t.Errorf("file not rendered: %q", out.Files[0].Content)
	}
	if in.Env[0].Value != "{{ .database.host }}" {
		t.Error("input was modified")
	}

	_, err = render(cellv1.ImageSource{Tag: "{{ .auth.clientId }}"}, data)
	if err == nil || !strings.Contains(err.Error(), "auth") {
		t.Errorf("missing placeholder not reported: %v", err)
	}
}

func jsonValue(t *testing.T, s string) *apiextensionsv1.JSON {
	t.Helper()
	return &apiextensionsv1.JSON{Raw: []byte(s)}
}

func TestHelmReady(t *testing.T) {
	obj := func(kind string, gen, observed int64, status map[string]any) *unstructured.Unstructured {
		status["observedGeneration"] = observed
		status["conditions"] = []any{map[string]any{"type": "Ready", "status": "True"}}
		u := &unstructured.Unstructured{Object: map[string]any{"kind": kind, "status": status}}
		u.SetGeneration(gen)
		return u
	}
	oci := func(gen, observed int64, revision string) *unstructured.Unstructured {
		return obj("OCIRepository", gen, observed, map[string]any{"artifact": map[string]any{"revision": revision}})
	}
	hr := func(gen, observed int64, chart, status string) *unstructured.Unstructured {
		return obj("HelmRelease", gen, observed, map[string]any{"history": []any{map[string]any{"chartVersion": chart, "status": status}}})
	}
	current := oci(1, 1, "1.1@sha256:73accaef0604ffff")
	repo := obj("HelmRepository", 1, 1, map[string]any{})
	for name, c := range map[string]struct {
		source, hr *unstructured.Unstructured
		want       bool
	}{
		"deployed current OCI artifact": {current, hr(2, 2, "1.1+73accaef0604", "deployed"), true},
		"deployed from HTTP repository": {repo, hr(2, 2, "1.1", "deployed"), true},
		"old chart still deployed":      {current, hr(2, 2, "1.0+73accaef0604", "deployed"), false},
		"new chart failed":              {current, hr(2, 2, "1.1+73accaef0604", "failed"), false},
		"release spec not observed":     {current, hr(3, 2, "1.1+73accaef0604", "deployed"), false},
		"source spec not observed":      {oci(2, 1, "1.1@sha256:73accaef0604ffff"), hr(2, 2, "1.1+73accaef0604", "deployed"), false},
		"same version, other artifact":  {oci(2, 2, "1.1@sha256:0000aaaa1111ffff"), hr(2, 2, "1.1+73accaef0604", "deployed"), false},
	} {
		if got, _, _ := helmReady(c.source, c.hr, "1.1"); got != c.want {
			t.Errorf("%s: ready=%v", name, got)
		}
	}
	// A release Flux is still on tells the change to hold its health clock.
	if _, msg, _ := helmReady(current, hr(3, 2, "1.1+73accaef0604", "deployed"), "1.1"); !strings.HasPrefix(msg, fluxPrefix) {
		t.Errorf("release in progress: %q", msg)
	}
}

func TestReadyConditionPerConditionGeneration(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{"kind": "Certificate", "status": map[string]any{
		"conditions": []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": int64(1)}},
	}}}
	u.SetGeneration(2)
	if ok, _, _ := readyCondition(u); ok {
		t.Error("stale per-condition generation counted as ready")
	}
	u.SetGeneration(1)
	if ok, _, _ := readyCondition(u); !ok {
		t.Error("current condition not ready")
	}
}

func TestDatabaseUsesThePinnedImage(t *testing.T) {
	app := &cellv1.App{Spec: cellv1.AppSpec{Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "postgres"}}}}
	app.Name = "x"
	spec := func() map[string]any { return database(app, "").Object["spec"].(map[string]any) }
	if _, ok := spec()["imageName"]; ok {
		t.Error("imageName set without a pinned image")
	}
	PostgresImage = "registry.example/pg:1@sha256:abc"
	t.Cleanup(func() { PostgresImage = "" })
	if got := spec()["imageName"]; got != PostgresImage {
		t.Errorf("imageName = %v, want %s", got, PostgresImage)
	}
	if _, ok := spec()["resources"]; ok {
		t.Error("resources set without needs.database.memory")
	}
	m := resource.MustParse("768Mi")
	app.Spec.Needs.Database.Memory = &m
	if got := fmt.Sprint(spec()["resources"]); got != "map[limits:map[memory:768Mi] requests:map[memory:768Mi]]" {
		t.Errorf("resources = %s", got)
	}
}

// A database created before the pin gets the image on the next reconcile.
func TestExistingDatabaseGetsThePinnedImage(t *testing.T) {
	ctx := context.Background()
	app := &cellv1.App{Spec: cellv1.AppSpec{Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "postgres"}}}}
	app.Name = "x"
	old := database(app, "")
	c := fakeClient(k8s.Scheme(), old)
	PostgresImage = "registry.example/pg:1@sha256:abc"
	t.Cleanup(func() { PostgresImage = "" })
	r := &AppReconciler{Client: c}
	if _, _, err := r.ensureDatabase(ctx, app, nil); err != nil {
		t.Fatal(err)
	}
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(old.GroupVersionKind())
	if err := c.Get(ctx, client.ObjectKeyFromObject(old), got); err != nil {
		t.Fatal(err)
	}
	if img, _, _ := unstructured.NestedString(got.Object, "spec", "imageName"); img != PostgresImage {
		t.Errorf("imageName = %q, want %s", img, PostgresImage)
	}
	if db, _, _ := unstructured.NestedString(got.Object, "spec", "bootstrap", "initdb", "database"); db == "" {
		t.Error("bootstrap configuration lost")
	}
}

// The digest belongs to its version: after a version-only update the image
// must not keep the digest of the old one.
func TestDigestFollowsTheVersion(t *testing.T) {
	const d1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const d2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	app := &cellv1.App{Spec: cellv1.AppSpec{Version: "1", Digests: map[string]cellv1.Digest{"1": d1, "2": d2}}}
	app.Name = "x"
	image := func() string {
		objs := imageWorkload(app, cellv1.ImageSource{Repository: "r/x"}, "", "", nil)
		for _, o := range objs {
			if d, ok := o.(*appsv1.Deployment); ok {
				return d.Spec.Template.Spec.Containers[0].Image
			}
		}
		t.Fatal("no deployment")
		return ""
	}
	if got := image(); got != "r/x:1@"+d1 {
		t.Errorf("version 1: %s", got)
	}
	app.Spec.Version = "2"
	if got := image(); got != "r/x:2@"+d2 || versionDigest(app) != d2 {
		t.Errorf("version 2: %s", got)
	}
	app.Spec.Version = "3"
	if got := image(); got != "r/x:3" || versionDigest(app) != "" {
		t.Errorf("version without a digest keeps an old one: %s", got)
	}
}

// Extra containers share the pod: a container without a repository runs the
// app's image with its settings, a foreign one only its own.
func TestExtraContainers(t *testing.T) {
	const d = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	app := &cellv1.App{Spec: cellv1.AppSpec{Version: "1", Digests: map[string]cellv1.Digest{"1": d},
		Access:        cellv1.Access{Port: 8080},
		Architectures: []cellv1.Architecture{"arm64"},
		Needs:         cellv1.Needs{Volumes: []cellv1.Volume{{Name: "data", MountPath: "/data"}}},
	}}
	app.Name = "x"
	src := cellv1.ImageSource{Repository: "r/x", Env: []corev1.EnvVar{{Name: "A", Value: "1"}},
		Containers: []cellv1.Container{
			{Name: "worker", Args: []string{"work"}, Env: []corev1.EnvVar{{Name: "B", Value: "2"}, {Name: "A", Value: "3"}, {Name: "SSL_CERT_FILE", Value: "/own"}},
				Mounts: []cellv1.Mount{{Volume: "data", Path: "/srv"}}},
			{Name: "web", Repository: "nginx", Tag: "1.29"},
		}}
	var dep *appsv1.Deployment
	var svc *corev1.Service
	for _, o := range imageWorkload(app, src, "", "", nil) {
		switch o := o.(type) {
		case *appsv1.Deployment:
			dep = o
		case *corev1.Service:
			svc = o
		}
	}
	pod := dep.Spec.Template.Spec
	if len(pod.Containers) != 3 {
		t.Fatalf("containers: %d", len(pod.Containers))
	}
	worker, web := pod.Containers[1], pod.Containers[2]
	if worker.Image != "r/x:1@"+d || worker.Env[0] != (corev1.EnvVar{Name: "A", Value: "3"}) || worker.Env[1].Name != "B" ||
		worker.Env[2] != (corev1.EnvVar{Name: "SSL_CERT_FILE", Value: "/own"}) || len(worker.Env) != 5 || worker.Args[0] != "work" {
		t.Errorf("worker does not run the app's image with its env, its own winning once: %s %v", worker.Image, worker.Env)
	}
	if !slices.ContainsFunc(worker.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "vol-data" && m.MountPath == "/srv" }) {
		t.Errorf("worker misses its mount: %v", worker.VolumeMounts)
	}
	if web.Image != "nginx:1.29" || slices.ContainsFunc(web.Env, func(e corev1.EnvVar) bool { return e.Name == "A" }) {
		t.Errorf("foreign container got the app's digest or env: %s %v", web.Image, web.Env)
	}
	if slices.ContainsFunc(web.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "vol-data" }) {
		t.Error("foreign container mounts a volume it did not ask for")
	}
	if len(pod.HostAliases) != 1 || pod.HostAliases[0].IP != "127.0.0.1" || !slices.Equal(pod.HostAliases[0].Hostnames, []string{"app", "worker", "web"}) {
		t.Errorf("host aliases: %v", pod.HostAliases)
	}
	if req := required(pod); len(req) != 1 || req[0].Key != corev1.LabelArchStable || req[0].Values[0] != "arm64" {
		t.Errorf("placement: %v", req)
	}
	if svc.Spec.Ports[0].TargetPort.IntValue() != 8080 {
		t.Errorf("target port: %v", svc.Spec.Ports[0].TargetPort)
	}

	app.Spec.Architectures = []cellv1.Architecture{"amd64", "arm64"}
	for _, o := range imageWorkload(app, cellv1.ImageSource{Repository: "r/x"}, "", "", nil) {
		if d, ok := o.(*appsv1.Deployment); ok && (required(d.Spec.Template.Spec) != nil || d.Spec.Template.Spec.HostAliases != nil) {
			t.Errorf("two architectures or no containers still constrain the pod: %+v", d.Spec.Template.Spec)
		}
	}

	// Entered credentials reach every container, and no env of the
	// manifest replaces one; a new version rolls the pod (E-199).
	app.Spec.Needs.Credentials = []cellv1.Credential{{Name: "A"}}
	for _, o := range imageWorkload(app, src, "", "7", nil) {
		d, ok := o.(*appsv1.Deployment)
		if !ok {
			continue
		}
		for _, c := range d.Spec.Template.Spec.Containers {
			i := slices.IndexFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == "A" })
			if i < 0 || c.Env[i].ValueFrom == nil || c.Env[i].ValueFrom.SecretKeyRef.Name != cell.AppCredentialsSecret {
				t.Errorf("%s: credential A not from its secret: %v", c.Name, c.Env)
			}
		}
		if v := d.Spec.Template.Annotations[cellv1.AnnotationCredentialsVersion]; v != "7" {
			t.Errorf("credentials version %q", v)
		}
	}
}

// A personal app's own pods reach nothing of the cell past their
// namespace, DNS and the ingress; a company app's egress stays open.
func TestPersonalEgress(t *testing.T) {
	app := &cellv1.App{Spec: cellv1.AppSpec{Owner: "ada"}}
	app.Name = "x"
	objs := network(app)
	if len(objs) != 2 {
		t.Fatalf("personal app: %d policies", len(objs))
	}
	np := objs[1].(*networkingv1.NetworkPolicy)
	if len(np.Spec.PodSelector.MatchLabels) != 0 || len(np.Spec.PodSelector.MatchExpressions) != 1 || len(np.Spec.Egress) != 2 ||
		!slices.Contains(np.Spec.Egress[1].To[0].IPBlock.Except, "10.0.0.0/8") || len(np.Spec.Egress[1].Ports) != 2 {
		t.Errorf("egress %+v", np.Spec)
	}
	app.Spec.Owner = ""
	if len(network(app)) != 1 {
		t.Error("company app got an egress policy")
	}
}

// required is the node affinity a pod must meet.
func required(pod corev1.PodSpec) []corev1.NodeSelectorRequirement {
	if a := pod.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		return a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions
	}
	return nil
}

// An app runs where its placement says (E-350): its site, trusted
// machines when sensitive, never a trusted one when personal.
func TestPlacementByIntent(t *testing.T) {
	app := &cellv1.App{Spec: cellv1.AppSpec{Placement: cellv1.Placement{Site: "fra", Sensitive: true}}}
	got := required(corev1.PodSpec{Affinity: placement(app)})
	if fmt.Sprint(got) != fmt.Sprint([]corev1.NodeSelectorRequirement{
		{Key: cell.LabelSite, Operator: corev1.NodeSelectorOpIn, Values: []string{"fra"}},
		{Key: cell.LabelTrusted, Operator: corev1.NodeSelectorOpIn, Values: []string{"true"}},
	}) {
		t.Errorf("site and sensitive: %v", got)
	}
	app.Spec = cellv1.AppSpec{Owner: "alice", Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "postgres"}}}
	if got := required(corev1.PodSpec{Affinity: placement(app)}); len(got) != 1 || got[0].Key != cell.LabelTrusted || got[0].Operator != corev1.NodeSelectorOpDoesNotExist {
		t.Errorf("personal app: %v", got)
	}
	if db := database(app, ""); db.Object["spec"].(map[string]any)["affinity"].(map[string]any)["nodeAffinity"].(map[string]any)["requiredDuringSchedulingIgnoredDuringExecution"] == nil {
		t.Errorf("the database runs anywhere: %v", db.Object["spec"])
	}
}

func TestHelmArchitecture(t *testing.T) {
	app := &cellv1.App{Spec: cellv1.AppSpec{Architectures: []cellv1.Architecture{"amd64"}}}
	app.Name = "x"
	objs, err := helmWorkload(app, cellv1.HelmSource{Repo: "https://charts.example", Chart: "x", Version: "1"}, "7")
	if err != nil {
		t.Fatal(err)
	}
	var patches []any
	for _, o := range objs {
		if u, ok := o.(*unstructured.Unstructured); ok && u.GetKind() == "HelmRelease" {
			pr := u.Object["spec"].(map[string]any)["postRenderers"].([]any)
			patches = pr[0].(map[string]any)["kustomize"].(map[string]any)["patches"].([]any)
		}
	}
	if len(patches) != 7 {
		t.Fatalf("patches: %v", patches)
	}
	// Its pods run where the app may run, joined machines first (E-240, E-350).
	if p := patches[1].(map[string]any)["patch"].(string); !strings.Contains(p, `"kind":"Deployment"`) || !strings.Contains(p, `"key":"kubernetes.io/arch","operator":"In","values":["amd64"]`) ||
		!strings.Contains(p, `"key":"node-role.kubernetes.io/control-plane","operator":"DoesNotExist"`) {
		t.Errorf("deployment patch: %s", p)
	}
	// A credential entered anew restarts the chart's pods.
	if p := patches[4].(map[string]any)["patch"].(string); !strings.Contains(p, "kind: Deployment") || !strings.Contains(p, `cell.internal/credentials-version: "7"`) {
		t.Errorf("credentials patch: %s", p)
	}
	if p := patches[6].(map[string]any)["patch"].(string); !strings.Contains(p, "kind: DaemonSet") || !strings.Contains(p, `cell.internal/credentials-version: "7"`) {
		t.Errorf("credentials patch of a DaemonSet: %s", p)
	}
}

// A container's variables replace the app's of the same name, and every
// variable comes after the ones it references, whichever list they are in.
func TestMergeEnv(t *testing.T) {
	v := func(n, val string) corev1.EnvVar { return corev1.EnvVar{Name: n, Value: val} }
	got := mergeEnv([]corev1.EnvVar{v("CA", "/ca"), v("OWN", "default")},
		[]corev1.EnvVar{v("URL", "http://$(HOST):$(PORT)"), v("PORT", "80"), v("OWN", "app"), v("B", "$(A)")},
		[]corev1.EnvVar{v("HOST", "worker"), v("A", "1"), v("URL", "https://$(HOST)")})
	var names []string
	for _, e := range got {
		names = append(names, e.Name+"="+e.Value)
	}
	want := []string{"HOST=worker", "URL=https://$(HOST)", "PORT=80", "OWN=app", "A=1", "B=$(A)", "CA=/ca"}
	if !slices.Equal(names, want) {
		t.Errorf("got %v, want %v", names, want)
	}
	// $$ escapes a dollar: $$(B) references nothing.
	got = mergeEnv(nil, []corev1.EnvVar{v("A", "$$(B)"), v("B", "$(A)"), v("C", "$$$(B)")})
	if got[0].Name != "A" || got[1].Name != "B" || got[2].Name != "C" {
		t.Errorf("escaped reference moved a variable: %v", got)
	}
}

func TestCacheWorkload(t *testing.T) {
	app := &cellv1.App{Spec: cellv1.AppSpec{Needs: cellv1.Needs{Cache: &cellv1.Cache{}}}}
	app.Name = "x"
	objs := cacheWorkload(app)
	dep, svc := objs[0].(*appsv1.Deployment), objs[1].(*corev1.Service)
	if dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Errorf("strategy %q lets two caches run at once", dep.Spec.Strategy.Type)
	}
	pods := dep.Spec.Template.Labels
	if _, ok := pods[cellv1.LabelApp]; ok {
		t.Errorf("cache pods carry %s, so the app's Service would select them: %v", cellv1.LabelApp, pods)
	}
	if !maps.Equal(svc.Spec.Selector, pods) || !maps.Equal(dep.Spec.Selector.MatchLabels, pods) {
		t.Errorf("selectors %v, %v do not match the pods %v", svc.Spec.Selector, dep.Spec.Selector.MatchLabels, pods)
	}
	c := dep.Spec.Template.Spec.Containers[0]
	args := strings.Join(c.Args, " ")
	// 256Mi by default, three quarters of it for data.
	for _, want := range []string{"--maxmemory 201326592 ", "--maxmemory-policy noeviction", "--appendonly no", "--requirepass $(PASSWORD)"} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q lack %q", args, want)
		}
	}
	if i := slices.Index(c.Args, "--save"); i < 0 || c.Args[i+1] != "" {
		t.Errorf("snapshots are not off: %q", c.Args)
	}
	if m := c.Resources.Limits.Memory().String(); m != "256Mi" {
		t.Errorf("memory limit %s, want 256Mi", m)
	}
}

func TestRolledOut(t *testing.T) {
	d := &appsv1.Deployment{}
	d.Generation = 2
	for _, c := range []struct {
		s    appsv1.DeploymentStatus
		want bool
	}{
		{appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}, true},
		// The old pod still counts as available while the new one is not there.
		{appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 0, AvailableReplicas: 1}, false},
		{appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 2}, false},
		{appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}, false},
	} {
		d.Status = c.s
		if got := rolledOut(d); got != c.want {
			t.Errorf("%+v: rolled out %v, want %v", c.s, got, c.want)
		}
	}
}

// A host pinned to the web port keeps that port while the web port moves:
// the service keeps the ports the published routes reach (E-228).
func TestServicePortsKeepRouted(t *testing.T) {
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "x"}, Spec: cellv1.AppSpec{Access: cellv1.Access{Port: 9000,
		Hosts: []cellv1.Host{{Name: "a", Subdomain: "a", Port: 8080}, {Name: "b", Subdomain: "b", Port: 7000, Service: "other"}}},
		ContextCheck: &cellv1.ContextCheck{Path: "/check", Port: 8090}}}
	got := fmt.Sprint(servicePorts(app, []int32{8080, 9000, 8080, 5000}))
	want := fmt.Sprint([]corev1.ServicePort{
		{Name: "http", Port: 9000, TargetPort: intstr.FromInt32(9000)},
		{Name: "port-8090", Port: 8090, TargetPort: intstr.FromInt32(8090)},
		{Name: "port-8080", Port: 8080, TargetPort: intstr.FromInt32(8080)},
		{Name: "port-5000", Port: 5000, TargetPort: intstr.FromInt32(5000)},
	})
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// An app's pods prefer joined machines; its login stays with the platform
// on the first machine (E-240).
func TestPlacement(t *testing.T) {
	app := &cellv1.App{Spec: cellv1.AppSpec{Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "postgres"}}}}
	app.Name = "x"
	for _, o := range slices.Concat(imageWorkload(app, cellv1.ImageSource{Repository: "r/x"}, "", "", nil), loginProxyObjects(app, "x.example", "", "auth.example")) {
		d, ok := o.(*appsv1.Deployment)
		if !ok {
			continue
		}
		spec := d.Spec.Template.Spec
		switch d.Name {
		case "x":
			if a := spec.Affinity; a == nil || a.NodeAffinity == nil || len(a.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 1 ||
				a.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Preference.MatchExpressions[0].Key != serverLabel {
				t.Errorf("app affinity: %+v", spec.Affinity)
			}
		case loginProxy:
			if spec.NodeSelector[serverLabel] != "true" {
				t.Errorf("login proxy node selector: %v", spec.NodeSelector)
			}
		}
	}
	na := database(app, "").Object["spec"].(map[string]any)["affinity"].(map[string]any)["nodeAffinity"].(map[string]any)
	if term := na["preferredDuringSchedulingIgnoredDuringExecution"].([]any)[0].(map[string]any); term["weight"] != int64(100) {
		t.Errorf("database affinity: %v", na)
	}
}

// A copy reads its original's backups with keys that only read, writes
// no WAL archive, keeps the original's database and release names, and
// reaches only its namespace, DNS and, for its backup jobs, the gateway
// (E-318).
func TestCopyResources(t *testing.T) {
	app := &cellv1.App{Spec: cellv1.AppSpec{CopyOf: &cellv1.CopyOf{App: "notes", Backup: "b1"},
		Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "postgres"}}}}
	app.Name = "notes-copy"
	sec := backupResources(app, &backupTarget{Password: "p", GatewayKey: "k"})[0].(*corev1.Secret)
	if sec.StringData["AWS_ACCESS_KEY_ID"] != "notes.read" || sec.StringData["CRYPT_ACCESS_KEY_ID"] != "notes.db.read" ||
		sec.StringData["AWS_SECRET_ACCESS_KEY"] == (&backupTarget{GatewayKey: "k"}).appSecret("notes") {
		t.Errorf("copy's keys: %v", sec.StringData)
	}
	if dbName(app) != "notes" || !app.HasData() || app.Backed() {
		t.Errorf("database %s, backed %v", dbName(app), app.Backed())
	}
	job := resticJob(app, "restic", "j", "true", nil, true)
	env := map[string]string{}
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["APP"] != "notes" || env["NO_LOCK"] != "--no-lock" || job.Spec.Template.Labels[componentLabel] != backupClient {
		t.Errorf("restic job: %v %v", env, job.Spec.Template.Labels)
	}
	if plugins := recoveryDatabase(app, cellv1.DatabaseBackup{ServerName: "s", BackupID: "b"}, "", "u").Object["spec"].(map[string]any)["plugins"]; plugins != nil {
		t.Errorf("a copy's database archives: %v", plugins)
	}
	objs, err := helmWorkload(app, cellv1.HelmSource{Repo: "https://charts.example", Chart: "x", Version: "1"}, "7")
	if err != nil || objs[3].(*unstructured.Unstructured).Object["spec"].(map[string]any)["releaseName"] != "notes" {
		t.Errorf("release: %v %v", err, objs[3])
	}

	objs = network(app)
	if len(objs) != 3 {
		t.Fatalf("copy: %d policies", len(objs))
	}
	backup, egress := objs[1].(*networkingv1.NetworkPolicy), objs[2].(*networkingv1.NetworkPolicy)
	if backup.Spec.PodSelector.MatchLabels[componentLabel] != backupClient || backup.Spec.Egress[0].To[0].PodSelector.MatchLabels["app.kubernetes.io/name"] != "backup-gateway" {
		t.Errorf("backup jobs: %+v", backup.Spec)
	}
	if len(egress.Spec.Egress) != 1 || len(egress.Spec.Egress[0].To) != 2 || egress.Spec.Egress[0].Ports != nil {
		t.Errorf("copy reaches more than its namespace and DNS: %+v", egress.Spec.Egress)
	}
	// One that signs in by OIDC reaches the identity through the ingress.
	app.Spec.Access.Auth.Mode = "oidc"
	egress = network(app)[2].(*networkingv1.NetworkPolicy)
	if len(egress.Spec.Egress) != 2 || egress.Spec.Egress[1].To[0].PodSelector.MatchLabels["app.kubernetes.io/name"] != "traefik" ||
		egress.Spec.Egress[1].Ports[0].Port.IntVal != traefikHTTPS {
		t.Errorf("an OIDC copy's way to the identity: %+v", egress.Spec.Egress)
	}
}
