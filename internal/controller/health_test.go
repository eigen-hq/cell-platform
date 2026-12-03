package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/health"
)

// The checker keeps its status where the API reads it, and a finding keeps
// its start from one check to the next.
func TestHealthChecker(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithObjects(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: "cell-config"}, Data: map[string]string{"domain": "example.com"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "slider-1"}, Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}}},
	).Build()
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
	c := fakeClient(k8s.Scheme(),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: "cell-config"}, Data: map[string]string{"domain": "example.com"}},
		node)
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
