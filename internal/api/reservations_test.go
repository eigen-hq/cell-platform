package api

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestReservations(t *testing.T) {
	c := func(req, lim string) corev1.Container {
		r := corev1.ResourceRequirements{Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{}}
		if req != "" {
			r.Requests[corev1.ResourceMemory] = resource.MustParse(req)
			r.Requests[corev1.ResourceCPU] = resource.MustParse("100m")
		}
		if lim != "" {
			r.Limits[corev1.ResourceMemory] = resource.MustParse(lim)
			r.Limits[corev1.ResourceCPU] = resource.MustParse("500m")
		}
		return corev1.Container{Resources: r}
	}
	pod := func(phase corev1.PodPhase, cs ...corev1.Container) corev1.Pod {
		return corev1.Pod{Spec: corev1.PodSpec{Containers: cs}, Status: corev1.PodStatus{Phase: phase}}
	}
	run := corev1.PodRunning
	got := reservations([]corev1.Pod{pod(run, c("128Mi", "256Mi"), c("128Mi", "256Mi")), pod(run, c("1Mi", "")), pod(corev1.PodSucceeded, c("1Gi", "1Gi"))})
	if got["memoryRequest"] != int64(257<<20) {
		t.Errorf("requests: %v", got)
	}
	if _, ok := got["memoryLimit"]; ok {
		t.Errorf("a container without a limit leaves the sum out: %v", got)
	}
	got = reservations([]corev1.Pod{pod(run, c("128Mi", "256Mi")), pod(run, c("", "256Mi"))})
	if got["memoryLimit"] != int64(512<<20) || got["cpuLimit"] != 1.0 || got["memoryRequest"] != int64(128<<20) {
		t.Errorf("limits: %v", got)
	}
	if got = reservations(nil); len(got) != 0 {
		t.Errorf("no pods: %v", got)
	}
}
