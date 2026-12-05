package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Each machine's memory for pods and what the pods on it ask for, as the
// scheduler counts it (E-281).
func TestMachineRoom(t *testing.T) {
	mem := func(q string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(q)}}
	}
	node := func(name, alloc string, ready, cordoned bool) corev1.Node {
		st := corev1.ConditionFalse
		if ready {
			st = corev1.ConditionTrue
		}
		return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.NodeSpec{Unschedulable: cordoned},
			Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(alloc)},
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}}}
	}
	pods := []corev1.Pod{
		// An init container that asks more than the containers counts.
		{ObjectMeta: metav1.ObjectMeta{Namespace: "app-wiki", Name: "wiki"}, Spec: corev1.PodSpec{NodeName: "a",
			Containers: []corev1.Container{{Resources: mem("1Gi")}, {Resources: mem("1Gi")}}, InitContainers: []corev1.Container{{Resources: mem("3Gi")}}}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-model-qwen-0", Labels: map[string]string{"app.kubernetes.io/name": "cell-model-qwen", "app.kubernetes.io/component": "model"}},
			Spec: corev1.PodSpec{NodeName: "a", Containers: []corev1.Container{{Resources: mem("4Gi")}}}},
		// Done, or not placed: counts nowhere.
		{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "job"}, Spec: corev1.PodSpec{NodeName: "a", Containers: []corev1.Container{{Resources: mem("5Gi")}}},
			Status: corev1.PodStatus{Phase: corev1.PodSucceeded}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-model-qwen-1"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Resources: mem("4Gi")}}}},
	}
	got := machineRoom([]corev1.Node{node("b", "8Gi", true, true), node("a", "16Gi", true, false)}, pods)
	gi := int64(1 << 30)
	if len(got) != 2 || got[0].Name != "a" || got[0].Memory != 16*gi || got[0].Requested != 7*gi || !got[0].Open || got[0].Models["cell-qwen"] != 4*gi {
		t.Errorf("a: %+v", got)
	}
	if b := got[1]; b.Name != "b" || b.Open || b.Requested != 0 {
		t.Errorf("b: %+v", b)
	}
}
