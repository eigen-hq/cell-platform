package controller

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

func volume(name string, replicas int64, at string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"numberOfReplicas": replicas},
		"status": map[string]any{"currentNodeID": at}}}
	u.SetGroupVersionKind(gvkVolume)
	u.SetNamespace("longhorn-system")
	u.SetName(name)
	return u
}

func machine(name string, ready corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelArchStable: "amd64"}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}}}
}

func sized(p *corev1.PersistentVolumeClaim, size string) *corev1.PersistentVolumeClaim {
	p.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)}
	p.Status.Phase = corev1.ClaimBound
	return p
}

// The operator keeps two copies of each volume of an app with a second
// copy and one of the others, reports how far the copying is, and waits
// when the app has no second machine to run on. Turned off, it drops the
// copy away from where the volume is in use, and only there.
func TestKeepCopies(t *testing.T) {
	ctx := context.Background()
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}, Spec: cellv1.AppSpec{SecondCopy: true}}
	c := fakeClient(healthScheme(), longhornCell(), machine("m1", corev1.ConditionTrue), machine("m2", corev1.ConditionTrue),
		sized(claim("app-notes", "files", "pv-a", nil), "1Gi"), sized(claim("app-notes", "db-1", "pv-b", nil), "2Gi"),
		volume("pv-a", 1, "m1"), volume("pv-b", 2, ""),
		// A claim that names another app's volume binds to nothing.
		claim("app-notes", "stray", "pv-x", nil), volume("pv-x", 1, "m1"),
		replica("pv-a", "m1", ""), replica("pv-b", "m1", ""), replica("pv-b", "m2", ""))
	r := &AppReconciler{Client: c}
	replicas := func(name string) int64 {
		t.Helper()
		v := volume(name, 0, "")
		if err := c.Get(ctx, client.ObjectKeyFromObject(v), v); err != nil {
			t.Fatal(err)
		}
		n, _, _ := unstructured.NestedInt64(v.Object, "spec", "numberOfReplicas")
		return n
	}
	keep := func(want cellv1.DataStatus) {
		t.Helper()
		if err := r.keepCopies(ctx, app); err != nil {
			t.Fatal(err)
		}
		if d := app.Status.Data; d == nil || d.Size.Cmp(want.Size) != 0 || d.Volumes != want.Volumes || d.Copied != want.Copied || d.SecondCopy != want.SecondCopy {
			t.Fatalf("data: %+v, want %+v", d, want)
		}
	}
	size := resource.MustParse("3Gi")
	keep(cellv1.DataStatus{Size: size, Volumes: 2, Copied: 1, SecondCopy: cellv1.CopyCopying})
	if replicas("pv-a") != 2 || replicas("pv-b") != 2 || replicas("pv-x") != 1 {
		t.Fatalf("copies: %d %d %d", replicas("pv-a"), replicas("pv-b"), replicas("pv-x"))
	}
	// An app that runs on arm64 only has no second machine here.
	app.Spec.Architectures = []cellv1.Architecture{"arm64"}
	keep(cellv1.DataStatus{Size: size, Volumes: 2, Copied: 1, SecondCopy: cellv1.CopyWaiting})
	app.Spec.Architectures = nil
	if err := c.Create(ctx, replica("pv-a", "m2", "")); err != nil {
		t.Fatal(err)
	}
	keep(cellv1.DataStatus{Size: size, Volumes: 2, Copied: 2, SecondCopy: cellv1.CopyOn})

	app.Spec.SecondCopy = false
	keep(cellv1.DataStatus{Size: size, Volumes: 2, Copied: 2, SecondCopy: cellv1.CopyOff})
	if replicas("pv-a") != 1 || replicas("pv-b") != 1 {
		t.Fatalf("copies: %d %d", replicas("pv-a"), replicas("pv-b"))
	}
	keep(cellv1.DataStatus{Size: size, Volumes: 2, Copied: 2, SecondCopy: cellv1.CopyOff})
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvkReplicaList)
	if err := c.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, rep := range list.Items {
		left = append(left, rep.GetName())
	}
	// pv-b is not in use: Longhorn keeps the copy it prefers.
	slices.Sort(left)
	if !slices.Equal(left, []string{"pv-a-m1", "pv-b-m1", "pv-b-m2"}) {
		t.Errorf("copies left: %v", left)
	}
	// A personal app keeps one copy, whatever its spec says.
	app.Spec.SecondCopy, app.Spec.Owner = true, "alice"
	keep(cellv1.DataStatus{Size: size, Volumes: 2, Copied: 1, SecondCopy: cellv1.CopyOff})
	if replicas("pv-a") != 1 {
		t.Errorf("a personal app's copies: %d", replicas("pv-a"))
	}
}

// The operator has the rights the second copy needs, and only where it
// needs them: Longhorn's volumes and replicas, and the pods of its apps.
func TestSecondCopyRights(t *testing.T) {
	ctx := context.Background()
	if err := k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-copies"}}); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "app-copies", Name: "cell-operator"},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cell-operator-app"},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "cell-operator", Namespace: cell.SystemNamespace}}}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []authorizationv1.ResourceAttributes{
		{Namespace: "longhorn-system", Verb: "patch", Group: "longhorn.io", Resource: "volumes"},
		{Namespace: "longhorn-system", Verb: "delete", Group: "longhorn.io", Resource: "replicas"},
		{Namespace: "app-copies", Verb: "delete", Resource: "pods"},
	} {
		eventually(t, func() error {
			if ok, err := allowed(ctx, operatorAccount, a); err != nil || ok {
				return err
			}
			return fmt.Errorf("the operator may not %s %s in %s", a.Verb, a.Resource, a.Namespace)
		})
	}
	if err := denied(ctx, operatorAccount, []authorizationv1.ResourceAttributes{
		{Namespace: "kube-system", Verb: "delete", Resource: "pods"},
		{Namespace: "longhorn-system", Verb: "delete", Group: "longhorn.io", Resource: "volumes"},
	}); err != nil {
		t.Error(err)
	}
}

// The checker moves the evicted pods of an app with a second copy off a
// machine that is down, at once, when each of their volumes has a good copy
// elsewhere; it leaves all other pods to Kubernetes.
func TestMoveCopied(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	pod := func(ns, name, node, claim string, deleting time.Duration) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Finalizers: []string{"test"}},
			Spec: corev1.PodSpec{NodeName: node, Volumes: []corev1.Volume{{Name: "data",
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}}}}}
		if deleting != 0 {
			p.DeletionTimestamp = &metav1.Time{Time: now.Add(deleting)}
		}
		return p
	}
	base := fakeClient(healthScheme(), machine("m1", corev1.ConditionTrue), machine("m2", corev1.ConditionUnknown),
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}, Spec: cellv1.AppSpec{SecondCopy: true}},
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wiki"}},
		claim("app-notes", "files", "pv-a", nil), claim("app-notes", "db-1", "pv-c", nil), claim("app-wiki", "files", "pv-b", nil),
		replica("pv-a", "m1", ""), replica("pv-a", "m2", ""), replica("pv-c", "m2", ""), replica("pv-c", "m1", "2026-12-04T09:00:00Z"),
		replica("pv-b", "m1", ""), replica("pv-b", "m2", ""),
		pod("app-notes", "web", "m2", "files", -time.Minute),
		pod("app-notes", "db-1", "m2", "db-1", -time.Minute),   // its only good copy is on m2
		pod("app-notes", "worker", "m2", "files", time.Minute), // still in its grace period
		pod("app-notes", "cron", "m1", "files", -time.Minute),  // its machine is up
		pod("app-notes", "fresh", "m2", "files", 0),            // not evicted
		pod("app-wiki", "web", "m2", "files", -time.Minute))    // no second copy
	var deleted []string
	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
		d := &client.DeleteOptions{}
		d.ApplyOptions(opts)
		if d.GracePeriodSeconds != nil && *d.GracePeriodSeconds == 0 {
			deleted = append(deleted, o.GetNamespace()+"/"+o.GetName())
		}
		return c.Delete(ctx, o, opts...)
	}})
	h := &HealthChecker{Client: c, Reader: c}
	if err := h.moveCopied(ctx, cell.Config{Storage: "longhorn"}, now); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(deleted, []string{"app-notes/web"}) {
		t.Errorf("force-deleted: %v", deleted)
	}
}

// What an admin says about a machine reaches its Node as labels, and the
// entry of a machine whose Node is gone goes (E-351).
func TestLabelMachines(t *testing.T) {
	ctx := context.Background()
	n1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{cell.LabelTrusted: "true"}}}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MachinesConfig},
		Data: map[string]string{"n1": `{"site":"fra"}`, "old": `{"trusted":true}`}}
	c := fakeClient(k8s.Scheme(), n1, cm)
	h := &HealthChecker{Client: c, Reader: c}
	if err := h.labelMachines(ctx, cell.Config{Storage: "local-path"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(n1), n1); err != nil {
		t.Fatal(err)
	}
	if l := n1.Labels; l[cell.LabelSite] != "fra" || l[corev1.LabelTopologyZone] != "fra" || l[cell.LabelTrusted] != "" {
		t.Errorf("labels: %v", l)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(cm), cm); err != nil {
		t.Fatal(err)
	}
	if _, ok := cm.Data["old"]; ok || cm.Data["n1"] == "" {
		t.Errorf("entries: %v", cm.Data)
	}
}
