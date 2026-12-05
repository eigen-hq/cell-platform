package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// A machine an admin removes is cordoned and emptied, then labelled to
// leave; once it stopped k3s its Node goes, and its entry with it. A
// removal stopped gives the machine its work back (E-352).
func TestRemoveMachines(t *testing.T) {
	ctx := context.Background()
	ready := []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	node := func(name string, labels map[string]string, unschedulable bool) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Spec: corev1.NodeSpec{Unschedulable: unschedulable},
			Status: corev1.NodeStatus{Conditions: ready}}
	}
	pod := func(ns, name, nodeName, owner string) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: corev1.PodSpec{NodeName: nodeName},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		if owner != "" {
			p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: owner, Name: "x", UID: "x", Controller: ptr(true)}}
		}
		return p
	}
	m2, m3 := node("m2", map[string]string{}, false), node("m3", map[string]string{cell.LabelLeaving: "true"}, true)
	app, collector, other := pod("app-wiki", "wiki-0", "m2", "ReplicaSet"), pod("cell-system", "collector-x", "m2", "DaemonSet"), pod("app-wiki", "wiki-1", "m1", "ReplicaSet")
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MachinesConfig},
		Data: map[string]string{"m2": `{"site":"fra","leaving":"1795000000 anna"}`, "m3": `{}`}}
	c := fakeClient(k8s.Scheme(), &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wiki"}}, m2, m3, app, collector, other, cm)
	h := &HealthChecker{Client: c, Reader: c}
	pass := func() {
		t.Helper()
		if err := h.removeMachines(ctx, cell.Config{Storage: "local-path"}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(o client.Object) error { return c.Get(ctx, client.ObjectKeyFromObject(o), o) }

	pass()
	if err := get(m2); err != nil || !m2.Spec.Unschedulable || m2.Labels[cell.LabelLeaving] != "true" || m2.Labels[cell.LabelLeave] != "" {
		t.Fatalf("first pass: %v %+v", err, m2)
	}
	if err := get(app); !apierrors.IsNotFound(err) {
		t.Errorf("the app's pod stays on the machine: %v", err)
	}
	if get(collector) != nil || get(other) != nil {
		t.Error("a DaemonSet's pod or a pod on another machine went")
	}
	if err := get(m3); err != nil || m3.Spec.Unschedulable || m3.Labels[cell.LabelLeaving] != "" {
		t.Errorf("a stopped removal keeps the machine cordoned: %+v", m3)
	}

	pass()
	if err := get(m2); err != nil || m2.Labels[cell.LabelLeave] != "true" {
		t.Fatalf("an empty machine is not labelled to leave: %v %v", err, m2.Labels)
	}

	m2.Status.Conditions[0].Status = corev1.ConditionFalse
	if err := c.Status().Update(ctx, m2); err != nil {
		t.Fatal(err)
	}
	pass()
	if err := get(m2); !apierrors.IsNotFound(err) {
		t.Errorf("the Node of a machine that stopped k3s stays: %v", err)
	}
	pass()
	if err := get(cm); err != nil || cm.Data["m2"] != "" {
		t.Errorf("the entry of a removed machine stays: %v %v", err, cm.Data)
	}
}
