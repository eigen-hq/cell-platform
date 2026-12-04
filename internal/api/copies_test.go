package api

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// A second copy is refused where it cannot be kept, and the change asked
// for it names its cost.
func TestSecondCopy(t *testing.T) {
	node := func(name string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelArchStable: "amd64"}},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	}
	data := &cellv1.DataStatus{Size: resource.MustParse("10Gi"), Volumes: 1, SecondCopy: cellv1.CopyOff}
	notes, plain, own, empty := installed("notes", "oidc"), installed("plain", "oidc"), installed("diary", "oidc"), installed("web", "oidc")
	notes.Status.Data, own.Status.Data, own.Spec.Owner = data, data, "alice"
	empty.Status.Data = &cellv1.DataStatus{SecondCopy: cellv1.CopyOff}
	on := map[string]any{"patch": map[string]any{"secondCopy": true}}
	h := newHarness(t, notes, plain, own, empty, node("m1"))
	for _, c := range []struct{ app, want string }{
		{"plain", "Longhorn"}, {"diary", "personal app"}, {"web", "nothing to copy"}, {"notes", "the cell has 1"},
	} {
		if code, body := h.do("PATCH", "/v0/apps/"+c.app, "admin", on); code != 409 || !strings.Contains(field(body, "error").(string), c.want) {
			t.Errorf("%s: %d %v", c.app, code, body)
		}
	}
	if err := h.kube.Create(context.Background(), node("m2")); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("PATCH", "/v0/apps/notes", "admin", on); code != 202 {
		t.Fatalf("two machines: %d %v", code, body)
	}
	var changes cellv1.ChangeRequestList
	if err := h.kube.List(context.Background(), &changes); err != nil || len(changes.Items) != 1 ||
		!strings.Contains(changes.Items[0].Spec.Reason, "another 10Gi of disk") {
		t.Errorf("the change: %+v %v", changes.Items, err)
	}
}
