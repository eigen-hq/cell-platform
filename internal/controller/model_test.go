package controller

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// A model runs as many copies of llama.cpp as it asks for, each with its
// own copy of the file and only the gateway in front; a copy no machine can
// take says why (E-230).
func TestModel(t *testing.T) {
	ctx := context.Background()
	storage := resource.MustParse("10Gi")
	m := &cellv1.Model{ObjectMeta: metav1.ObjectMeta{Name: "qwen", UID: "qwen-1"}, Spec: cellv1.ModelSpec{
		File: "https://huggingface.co/org/repo/resolve/abc123/qwen-q4.gguf", Replicas: ptr(int32(2)), Storage: &storage,
		Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("6Gi")}},
	}}
	waiting := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-model-qwen-1", Labels: map[string]string{"app.kubernetes.io/name": "cell-model-qwen"}},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
			Reason: corev1.PodReasonUnschedulable, Message: "0/1 nodes are available: 1 Insufficient memory."}}},
	}
	c := fakeClient(k8s.Scheme(), m, waiting)
	r := &ModelReconciler{Client: c, Image: "llama:1"}
	reconcile := func() (ctrl.Result, cellv1.ModelStatus) {
		t.Helper()
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "qwen"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, client.ObjectKey{Name: "qwen"}, m); err != nil {
			t.Fatal(err)
		}
		return res, m.Status
	}
	// Starting: one copy finds no machine and says so; look again soon.
	if res, st := reconcile(); res.RequeueAfter != 15*time.Second || st.Ready != 0 || st.Waiting != "0/1 nodes are available: 1 Insufficient memory." {
		t.Errorf("starting: %+v %+v", res, st)
	}
	var sts appsv1.StatefulSet
	if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-model-qwen"}, &sts); err != nil {
		t.Fatal(err)
	}
	if !metav1.IsControlledBy(&sts, m) || *sts.Spec.Replicas != 2 || sts.Spec.PodManagementPolicy != appsv1.ParallelPodManagement {
		t.Errorf("statefulset %+v", sts.Spec)
	}
	if p := sts.Spec.PersistentVolumeClaimRetentionPolicy; p == nil || p.WhenDeleted != appsv1.DeletePersistentVolumeClaimRetentionPolicyType {
		t.Errorf("the copies' files stay behind: %+v", p)
	}
	if v := sts.Spec.VolumeClaimTemplates; len(v) != 1 || v[0].Name != "models" || !v[0].Spec.Resources.Requests.Storage().Equal(storage) {
		t.Errorf("volume %+v", v)
	}
	if l := sts.Spec.Template.Labels; l["app.kubernetes.io/name"] != "cell-model-qwen" || l["app.kubernetes.io/component"] != "model" {
		t.Errorf("labels %v: the network policy lets nobody but the gateway in by them", l)
	}
	pod := sts.Spec.Template.Spec
	ct := pod.Containers[0]
	file := ct.Args[1]
	if ct.Image != "llama:1" || ct.Args[0] != "-m" || !strings.HasPrefix(file, "/models/") || !strings.Contains(strings.Join(ct.Args, " "), "-mu "+m.Spec.File+" -a cell-qwen ") {
		t.Errorf("container %s %v", ct.Image, ct.Args)
	}
	// Another commit of the same file is kept apart: a mistyped new address
	// fails instead of serving the old file, and the old file goes.
	if other := llamaPod("llama:1", strings.Replace(m.Spec.File, "abc123", "def456", 1), "qwen", m.Spec.Resources).Containers[0].Args[1]; other == file {
		t.Errorf("both commits load %s", file)
	}
	dir := path.Dir(file)
	if ic := pod.InitContainers; len(ic) != 1 || !strings.Contains(ic[0].Command[2], "! -name "+path.Base(dir)+" ") || !strings.HasSuffix(ic[0].Command[2], "mkdir -p "+dir) {
		t.Errorf("an earlier file stays: %+v", ic)
	}
	// A file split in parts lands next to its first part, and llama.cpp's
	// cache stays off the read-only root.
	if len(ct.Env) != 1 || ct.Env[0] != (corev1.EnvVar{Name: "LLAMA_CACHE", Value: dir}) {
		t.Errorf("env %+v", ct.Env)
	}
	if !ct.Resources.Requests.Memory().Equal(resource.MustParse("6Gi")) {
		t.Errorf("resources %+v", ct.Resources)
	}
	var svc corev1.Service
	if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-model-qwen"}, &svc); err != nil {
		t.Fatal(err)
	}
	if !metav1.IsControlledBy(&svc, m) || svc.Spec.Selector["app.kubernetes.io/name"] != "cell-model-qwen" {
		t.Errorf("service %+v", svc)
	}
	// Both copies answer: nothing waits, and a crash shows within a minute.
	// A changed spec replaces the copies: one counts once it runs the update
	// revision, none before the StatefulSet saw the change.
	for i, tc := range []struct {
		revision   string
		generation int64
		pods       map[string]bool
		ready      int32
		requeue    time.Duration
	}{
		{"r1", 0, map[string]bool{"r1": true}, 2, time.Minute},
		{"r2", 0, map[string]bool{"r1": true, "r2": false}, 0, 15 * time.Second},
		{"r2", 0, map[string]bool{"r1": true, "r2": true}, 1, 15 * time.Second},
		{"r2", 1, map[string]bool{"r2": true}, 0, 15 * time.Second},
	} {
		if err := c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace("cell-system")); err != nil {
			t.Fatal(err)
		}
		n := 0
		for rev, ready := range tc.pods {
			status := corev1.ConditionFalse
			if ready {
				status = corev1.ConditionTrue
			}
			for range 2 / len(tc.pods) {
				p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: fmt.Sprintf("cell-model-qwen-%d", n),
					Labels: map[string]string{"app.kubernetes.io/name": "cell-model-qwen", appsv1.ControllerRevisionHashLabelKey: rev}},
					Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}}}
				if err := c.Create(ctx, p); err != nil {
					t.Fatal(err)
				}
				n++
			}
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(&sts), &sts); err != nil {
			t.Fatal(err)
		}
		sts.Status.UpdateRevision, sts.Status.ObservedGeneration = tc.revision, sts.Generation-tc.generation
		if err := c.Status().Update(ctx, &sts); err != nil {
			t.Fatal(err)
		}
		if res, st := reconcile(); res.RequeueAfter != tc.requeue || st.Ready != tc.ready || st.Waiting != "" {
			t.Errorf("%d: %+v %+v", i, res, st)
		}
	}
}

// The gateway sends a model's name to its copies, from any key it knows,
// whether or not a provider is set; a new model needs no restart of the
// gateway, which would hold up every agent. A name of the cell's own never
// reaches the provider, even once its model is gone (E-230).
func TestModelsRouteModels(t *testing.T) {
	ctx := context.Background()
	gw := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-models"}}
	set := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-agent-llm"}, Data: map[string][]byte{"order": []byte("anthropic"), "anthropic.apiKey": []byte("k")}}
	c := fakeClient(k8s.Scheme(), gw, set)
	r := &ModelsReconciler{Client: c}
	type entry struct {
		Name, Provider string
		Params         map[string]string
	}
	models := func() []entry {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{}); err != nil {
			t.Fatal(err)
		}
		var s corev1.Secret
		if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-models"}, &s); err != nil {
			t.Fatal(err)
		}
		var conf struct {
			LLM struct{ Models []entry } `json:"llm"`
		}
		if err := yaml.Unmarshal(s.Data["config.yaml"], &conf); err != nil {
			t.Fatal(err)
		}
		return conf.LLM.Models
	}
	route := func() string {
		t.Helper()
		if err := c.Get(ctx, client.ObjectKeyFromObject(gw), gw); err != nil {
			t.Fatal(err)
		}
		return gw.Spec.Template.Annotations[annotationRoute]
	}
	models()
	before := route()
	// A model under the open model's name takes its route.
	for _, name := range []string{"qwen", "gemma", "qwen3-4b-instruct-2507"} {
		if err := c.Create(ctx, &cellv1.Model{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cellv1.ModelSpec{File: "https://x/" + name + ".gguf"}}); err != nil {
			t.Fatal(err)
		}
	}
	m := models()
	names := []string{}
	for _, e := range m {
		names = append(names, e.Name)
	}
	if !slices.Equal(names, []string{"cell-gemma", "cell-qwen", cell.OpenModel, "cell-*", "default:anthropic", "anthropic/*", "*"}) {
		t.Fatalf("models %v: a model's name comes before the provider's catch-all", names)
	}
	if m[1].Provider != "openAI" || m[1].Params["baseUrl"] != "http://cell-model-qwen.cell-system.svc.cluster.local/v1" || m[1].Params["model"] != "cell-qwen" || m[1].Params["apiKey"] != "" {
		t.Errorf("qwen %+v", m[1])
	}
	if m[2].Params["baseUrl"] != cell.ModelURL("qwen3-4b-instruct-2507") {
		t.Errorf("the open model keeps its name: %+v", m[2])
	}
	// A name no model runs fails in the gateway: it reaches neither the
	// provider nor the open model, which answers any name.
	if m[3].Params["baseUrl"] != nowhere || m[3].Params["model"] != "" || m[3].Params["apiKey"] != "" {
		t.Errorf("a name of the cell's own may leave it: %+v", m[3])
	}
	if route() != before {
		t.Error("a new model restarted the gateway")
	}
	// Without a provider the models still answer.
	set.Data = map[string][]byte{}
	if err := c.Update(ctx, set); err != nil {
		t.Fatal(err)
	}
	if m := models(); len(m) != 4 || m[0].Name != "cell-gemma" || m[1].Name != "cell-qwen" || m[3].Name != "cell-*" {
		t.Errorf("without a provider: %+v", m)
	}
}

// The API server refuses a model it could not run, place or route and fills
// in one copy with room for its file, which stays as it is.
func TestModelAdmission(t *testing.T) {
	ctx := context.Background()
	mem := corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")}}
	for _, bad := range []struct {
		name, file string
		res        corev1.ResourceRequirements
	}{{"Big", "https://x/m.gguf", mem}, {"plain", "http://x/m.gguf", mem},
		{"query", "https://x/m.gguf?download=1", mem}, {"user", "https://someone@x/m.gguf", mem}, {"nomemory", "https://x/m.gguf", corev1.ResourceRequirements{}},
		{"zeromemory", "https://x/m.gguf", corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("0")}}}} {
		if err := k8s.Create(ctx, &cellv1.Model{ObjectMeta: metav1.ObjectMeta{Name: bad.name}, Spec: cellv1.ModelSpec{File: bad.file, Resources: bad.res}}); err == nil {
			t.Errorf("%+v: admitted", bad)
		}
	}
	m := &cellv1.Model{ObjectMeta: metav1.ObjectMeta{Name: "admitted"}, Spec: cellv1.ModelSpec{File: "https://huggingface.co/o/r/resolve/abc/m.gguf", Resources: mem}}
	if err := k8s.Create(ctx, m); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, m) })
	if *m.Spec.Replicas != 1 || !m.Spec.Storage.Equal(resource.MustParse("8Gi")) {
		t.Errorf("defaults %+v", m.Spec)
	}
	// A StatefulSet keeps the size of its volumes.
	bigger := resource.MustParse("16Gi")
	m.Spec.Storage = &bigger
	if err := k8s.Update(ctx, m); err == nil {
		t.Error("storage changed")
	}
}

// The open model has one route, only while a provider names it: a Model
// of its name takes it over (E-230).
func TestModelsConfigOpenModel(t *testing.T) {
	route := func(p cell.ModelProvider, own []string) []map[string]any {
		t.Helper()
		out, err := modelsConfig(cell.Models{Providers: []cell.ModelProvider{p}}, nil, own, true)
		if err != nil {
			t.Fatal(err)
		}
		var conf struct {
			LLM struct {
				Models []struct {
					Name   string
					Params map[string]any
				}
			}
		}
		if err := yaml.Unmarshal(out, &conf); err != nil {
			t.Fatal(err)
		}
		var found []map[string]any
		for _, m := range conf.LLM.Models {
			if m.Name == cell.OpenModel {
				found = append(found, m.Params)
			}
		}
		return found
	}
	open := cell.ModelProvider{Name: "own", Provider: cell.ProviderCell, Model: cell.OpenModel}
	if got := route(open, nil); len(got) != 1 || got[0]["baseUrl"] != cell.OpenModelURL {
		t.Errorf("provider cell: %+v", got)
	}
	name := strings.TrimPrefix(cell.OpenModel, cell.LocalModelPrefix)
	if got := route(open, []string{name}); len(got) != 1 || got[0]["baseUrl"] != cell.ModelURL(name) {
		t.Errorf("provider cell and a Model of its name: %+v", got)
	}
	if got := route(cell.ModelProvider{Name: "a", Provider: cell.ProviderAnthropic, Model: "claude", APIKey: "k"}, nil); len(got) != 0 {
		t.Errorf("hosted provider: %+v", got)
	}
}
