package controller

import (
	"context"
	"strconv"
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

// The checker asks the watchdog of a ready machine whose pods do not stop
// to heal it, takes the ask back once they stopped, and mails what a
// watchdog did on its own once per report.
func TestHealthCheckerTalksToWatchdogs(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	deleted := metav1.NewTime(t0.Add(-20 * time.Minute))
	stuck := func(name, node string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app-a", Name: name, DeletionTimestamp: &deleted, Finalizers: []string{"x"}},
			Spec: corev1.PodSpec{NodeName: node}}
	}
	node := func(name string, ready corev1.ConditionStatus) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}}}
	}
	m := cell.Mail{Host: "smtp.example.com", Port: 587, From: "cell@example.com"}
	c := fakeClient(healthScheme(),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: "cell-config"}, Data: map[string]string{"domain": "example.com"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: "cell-mail"}, Data: m.Data()},
		node("slider-1", corev1.ConditionTrue), node("slider-2", corev1.ConditionFalse),
		stuck("a-1", "slider-1"), stuck("a-2", "slider-2"))
	var mails, admins []string
	h := &HealthChecker{Client: c, Reader: c,
		Recipients: func(context.Context) ([]string, error) { return admins, nil },
		Send: func(_ context.Context, _ cell.Mail, to []string, subject, body string) error {
			mails = append(mails, to[0]+"|"+subject+"|"+body)
			return nil
		}}
	annotations := func(at time.Duration, name string) map[string]string {
		t.Helper()
		if err := h.Check(ctx, t0.Add(at)); err != nil {
			t.Fatal(err)
		}
		var n corev1.Node
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &n); err != nil {
			t.Fatal(err)
		}
		return n.Annotations
	}
	began := strconv.FormatInt(deleted.Unix(), 10)
	if got := annotations(0, "slider-1")[HealAnnotation]; got != began+" "+strconv.FormatInt(t0.Unix(), 10) {
		t.Fatalf("heal mark: %q", got)
	}
	if got := annotations(time.Minute, "slider-1")[HealAnnotation]; got != began+" "+strconv.FormatInt(t0.Add(time.Minute).Unix(), 10) {
		t.Fatalf("the checks do not renew the mark: %q", got)
	}
	if got := annotations(90*time.Second, "slider-2"); got[HealAnnotation] != "" {
		t.Fatalf("a machine that is not ready gets a mark: %v", got)
	}
	// The restart of k3s the mark asked for takes Ready away for a while.
	var n1 corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: "slider-1"}, &n1); err != nil {
		t.Fatal(err)
	}
	n1.Status.Conditions[0].Status = corev1.ConditionFalse
	if err := c.Update(ctx, &n1); err != nil {
		t.Fatal(err)
	}
	if got := annotations(100*time.Second, "slider-1")[HealAnnotation]; got != began+" "+strconv.FormatInt(t0.Add(100*time.Second).Unix(), 10) {
		t.Fatalf("a machine that turned not ready loses its mark: %q", got)
	}
	var pod corev1.Pod
	if err := c.Get(ctx, client.ObjectKey{Namespace: "app-a", Name: "a-1"}, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Finalizers = nil
	if err := c.Update(ctx, &pod); err != nil {
		t.Fatal(err)
	}
	if got := annotations(2*time.Minute, "slider-1"); got[HealAnnotation] != "" {
		t.Fatalf("the mark stays once the pods stopped: %v", got)
	}

	report := func(r string) {
		t.Helper()
		var n corev1.Node
		if err := c.Get(ctx, client.ObjectKey{Name: "slider-1"}, &n); err != nil {
			t.Fatal(err)
		}
		n.Annotations = map[string]string{WatchdogAnnotation: r}
		if err := c.Update(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	rebooted := strconv.FormatInt(t0.Unix(), 10) + " reboot the kubelet does not answer"
	report(rebooted)
	if got := annotations(3*time.Minute, "slider-1")[WatchdogMailedAnnotation]; got != "" || len(mails) != 0 {
		t.Fatalf("a report nobody got counts as mailed: %q %q", got, mails)
	}
	admins = []string{"it@example.com"}
	annotations(3*time.Minute, "slider-1")
	if got := annotations(4*time.Minute, "slider-1")[WatchdogMailedAnnotation]; got != rebooted || len(mails) != 1 ||
		!strings.HasPrefix(mails[0], "it@example.com|Machine slider-1 rebooted itself (example.com)|") ||
		!strings.Contains(mails[0], "at 2026-12-03T09:00:00Z: the kubelet does not answer") {
		t.Fatalf("reboot mail: %q %q", got, mails)
	}
	report(strconv.FormatInt(t0.Unix(), 10) + " stop pods on it do not stop")
	annotations(5*time.Minute, "slider-1")
	if len(mails) != 2 || !strings.HasPrefix(mails[1], "it@example.com|Machine slider-1 needs a person (example.com)|") {
		t.Fatalf("stop mail: %q", mails)
	}
}
