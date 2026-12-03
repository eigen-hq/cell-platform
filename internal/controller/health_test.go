package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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
