package controller

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The cell's search engine runs only while web access is on (E-359).
func TestSearchEngine(t *testing.T) {
	ctx := context.Background()
	web := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.WebAccess}}
	cfg := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: "cell-config"}, Data: map[string]string{"domain": "example.org"}}
	c := fakeClient(k8s.Scheme(), web, cfg)
	r := &SearchReconciler{Client: c, Image: "searxng/searxng:1"}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{}); err != nil {
			t.Fatal(err)
		}
	}
	key := client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.Search}
	var d appsv1.Deployment
	reconcile()
	if err := c.Get(ctx, key, &d); err == nil {
		t.Fatalf("a search engine runs while web access is off: %+v", d.Spec)
	}

	web.Data = map[string]string{"enabled": "true"}
	if err := c.Update(ctx, web); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := c.Get(ctx, key, &d); err != nil {
		t.Fatal(err)
	}
	pod := d.Spec.Template.Spec
	if *d.Spec.Replicas != 1 || pod.Containers[0].Image != "searxng/searxng:1" || !*pod.SecurityContext.RunAsNonRoot || !*pod.Containers[0].SecurityContext.ReadOnlyRootFilesystem ||
		d.Spec.Template.Labels["app.kubernetes.io/name"] != cell.Search {
		t.Errorf("on: %+v", d.Spec)
	}
	var settings corev1.ConfigMap
	if err := c.Get(ctx, key, &settings); err != nil {
		t.Fatal(err)
	}
	if s := settings.Data["settings.yml"]; !strings.Contains(s, "contact_url: https://example.org") || !strings.Contains(s, "formats: [json]") || !strings.Contains(s, "limiter: false") {
		t.Errorf("settings:\n%s", s)
	}

	web.Data["enabled"] = "false"
	if err := c.Update(ctx, web); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := c.Get(ctx, key, &d); err != nil || *d.Spec.Replicas != 0 {
		t.Errorf("off: %v %+v", err, d.Spec.Replicas)
	}
	web.Data["enabled"] = "true"
	if err := c.Update(ctx, web); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := c.Get(ctx, key, &d); err != nil || *d.Spec.Replicas != 1 {
		t.Errorf("on again: %v %+v", err, d.Spec.Replicas)
	}
}
