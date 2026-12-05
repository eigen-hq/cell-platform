package api

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The cell grows when it needs more than 80 % of its memory or processor
// at its peak, when its disks pass 65 % or reach 75 % within 30 days, or
// when a joined machine's apps would not fit on the others (E-357).
func TestJudgeCapacity(t *testing.T) {
	const g = 1 << 30
	f := func(v float64) *float64 { return &v }
	machines := func(appsOnM2 float64) []machineLoad {
		return []machineLoad{
			{Name: "m1", Server: true, Memory: 16 * g, CPU: 8, MemReq: 6 * g, CPUReq: 1, AppMem: map[string]float64{}},
			{Name: "m2", Memory: 16 * g, CPU: 8, MemReq: appsOnM2, CPUReq: 1, AppMem: map[string]float64{"wiki": appsOnM2}},
		}
	}
	v := judge(machines(4*g), f(12*g), f(3), &diskRoom{Size: 100 * g, Used: 40 * g, Growth: g / 10})
	if !v.Enough || v.Add != nil || v.Spare != nil || !strings.HasPrefix(v.Summary, "Room enough: memory at 38% at its peak, processor at 19%, disks 40% full") {
		t.Errorf("room: %+v", v)
	}
	// Peak memory 28 GiB of 32: grow by 28/0.8 - 32 = 3 GiB.
	v = judge(machines(4*g), f(28*g), f(3), nil)
	if v.Enough || v.Add == nil || v.Add.Memory != 3*g || v.Add.CPU != 0 || !strings.HasPrefix(v.Summary, "Add a machine with at least 3 GB of memory.") {
		t.Errorf("memory: %+v %+v", v, v.Add)
	}
	// Processor: 14 cores of 16 at the peak.
	if v = judge(machines(4*g), nil, f(14), nil); v.Add == nil || v.Add.CPU != 2 {
		t.Errorf("processor: %+v", v.Add)
	}
	// Disks: 60 of 100 used, 1 GiB a day: past 75 % in 15 days.
	if v = judge(machines(4*g), nil, nil, &diskRoom{Size: 100 * g, Used: 60 * g, Growth: g}); v.Add == nil || v.Add.Disk != 39*g ||
		!strings.Contains(v.Reasons[0], "past 75% in 15 days") {
		t.Errorf("disk: %+v %v", v.Add, v.Reasons)
	}
	// m2's 12 GiB of apps do not fit in the 10 GiB m1 has left.
	if v = judge(machines(12*g), nil, nil, nil); v.Spare == nil || v.Spare.Machine != "m2" || v.Spare.Short != 2*g || v.Add.Memory != 2*g {
		t.Errorf("spare: %+v %+v", v.Spare, v.Add)
	}
}

// Viewers and agents read the cell's room; reservations count the pods of
// the apps on ready machines.
func TestCapacity(t *testing.T) {
	n := node("server", true, true, "203.0.113.1")
	n.Status.Allocatable = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi"), corev1.ResourceCPU: resource.MustParse("4")}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app-wiki", Name: "wiki-0"}, Spec: corev1.PodSpec{NodeName: "server",
		Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("7Gi")}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	h := newHarness(t, n, node("away", false, false, "203.0.113.2"), installed("wiki", "oidc"), pod)
	status, body := h.do("GET", "/v0/capacity", "agent", nil)
	v, _ := body.(map[string]any)
	if status != 200 || v["enough"] != false || !strings.HasPrefix(fmt.Sprint(v["summary"]), "Add a machine with at least 1 GB of memory.") {
		t.Errorf("%d %v", status, body)
	}
	if status, _ := h.do("GET", "/v0/capacity", "none", nil); status != 403 {
		t.Errorf("no role: %d", status)
	}
}
