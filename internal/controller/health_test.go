package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/health"
)

// The checker keeps its status where the API reads it, and a finding keeps
// its start from one check to the next.
func TestHealthChecker(t *testing.T) {
	ctx := context.Background()
	c := fakeClient(healthScheme(), append(healthyCell(),
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "slider-1"}, Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}}})...)
	h := &HealthChecker{Client: c, Reader: c}
	t0 := time.Now()
	for _, at := range []time.Time{t0, t0.Add(3 * time.Minute)} {
		if err := h.Check(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	st, err := health.Load(ctx, c, t0.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	var machine *health.Finding
	for i, f := range st.Findings {
		if f.ID == "machine/slider-1" {
			machine = &st.Findings[i]
		}
	}
	if st.State != health.StateDegraded || machine == nil || !machine.Since.Equal(t0) || !machine.Confirmed {
		t.Fatalf("status: %+v", st)
	}
}

// An incident opens one diagnose task about the cell, however its findings
// change; one that comes back within the hour opens none, a later one does.
func TestHealthCheckerAsksAgent(t *testing.T) {
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "slider-1"}, Status: corev1.NodeStatus{
		Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}}}
	c := fake.NewClientBuilder().WithScheme(healthScheme()).WithObjects(append(healthyCell(), node)...).
		// The API server stamps what it creates, the fake does not.
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetCreationTimestamp().Time.IsZero() {
				obj.SetCreationTimestamp(metav1.Now())
			}
			return c.Create(ctx, obj, opts...)
		}}).Build()
	h := &HealthChecker{Client: c, Reader: c}
	t0 := time.Now()
	ready := func(s corev1.ConditionStatus) {
		node.Status.Conditions[0].Status = s
		if err := c.Status().Update(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	tasks := func(at ...time.Duration) []cellv1.Task {
		t.Helper()
		for _, d := range at {
			if err := h.Check(ctx, t0.Add(d)); err != nil {
				t.Fatal(err)
			}
		}
		var l cellv1.TaskList
		if err := c.List(ctx, &l); err != nil {
			t.Fatal(err)
		}
		return l.Items
	}
	if got := tasks(0, time.Minute); len(got) != 0 {
		t.Fatalf("within the grace: %+v", got)
	}
	got := tasks(3*time.Minute, 4*time.Minute)
	if len(got) != 1 || got[0].Spec.App != "" || got[0].Spec.Kind != "diagnose" || got[0].Spec.Requester.Kind != "Operator" ||
		!strings.HasPrefix(got[0].Spec.Input, "Cause: the cell is degraded since ") || !strings.Contains(got[0].Spec.Input, "slider-1: ") {
		t.Fatalf("incident: %+v", got)
	}
	// It comes back after a short heal: the same incident to IT.
	ready(corev1.ConditionTrue)
	tasks(5 * time.Minute)
	ready(corev1.ConditionFalse)
	if got := tasks(6*time.Minute, 9*time.Minute); len(got) != 1 {
		t.Fatalf("back within the hour: %+v", got)
	}
	// A day later it is a new one.
	first := got[0]
	first.CreationTimestamp = metav1.NewTime(t0.Add(-24 * time.Hour))
	if err := c.Delete(ctx, &first); err != nil {
		t.Fatal(err)
	}
	first.ResourceVersion = ""
	if err := c.Create(ctx, &first); err != nil {
		t.Fatal(err)
	}
	ready(corev1.ConditionTrue)
	tasks(10 * time.Minute)
	ready(corev1.ConditionFalse)
	if got := tasks(11*time.Minute, 14*time.Minute); len(got) != 2 {
		t.Fatalf("a new incident: %+v", got)
	}
}

// healthyCell is a cell every check passes but those of its machines.
func healthyCell() []client.Object {
	objs := []client.Object{
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: "cell-config"}, Data: map[string]string{"domain": "example.com", "storage": "local-path"}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "local-path", Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}}},
	}
	for _, d := range [][2]string{{"kube-system", "coredns"}, {"cert-manager", "cert-manager"}, {"cnpg-system", "cnpg"},
		{"flux-system", "source-controller"}, {"flux-system", "helm-controller"}, {cell.SystemNamespace, "api"}, {"cell-build", "registry"}} {
		objs = append(objs, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: d[0], Name: d[1]},
			Status: appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}})
	}
	for _, r := range []struct{ group, kind, ns, name string }{
		{"cert-manager.io", "ClusterIssuer", "", cell.Issuer},
		{"postgresql.cnpg.io", "Cluster", cell.SystemNamespace, "identity-db"},
		{"postgresql.cnpg.io", "Cluster", cell.SystemNamespace, "cell-db"},
		{"cert-manager.io", "Certificate", cell.SystemNamespace, "auth-tls"},
	} {
		u := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}}
		u.SetGroupVersionKind(schema.GroupVersionKind{Group: r.group, Version: "v1", Kind: r.kind})
		u.SetNamespace(r.ns)
		u.SetName(r.name)
		objs = append(objs, u)
	}
	return objs
}

// healthScheme is a scheme of its own: the fake client registers the
// unstructured kinds of healthyCell in it, which must not race with the
// envtest manager reading the shared one.
func healthScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(cellv1.AddToScheme(s))
	return s
}
