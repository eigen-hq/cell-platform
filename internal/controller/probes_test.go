package controller

import (
	"context"
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// Every routed app gets a public and an inside probe, and every ingress pod
// its figures, each read only by the collector on its machine (E-310).
func TestProbeTargets(t *testing.T) {
	ctx := context.Background()
	pod := func(ns, name, node string, ports ...corev1.ContainerPort) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name + "-1", Labels: map[string]string{"app.kubernetes.io/name": name}},
			Spec:   corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c", Ports: ports}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.42.0.7"}}
	}
	app := func(name, url string) *cellv1.App {
		a := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: cellv1.AppStatus{URL: url}}
		a.Spec.Health.Path = "/healthz"
		return a
	}
	ing := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: "app-notes", Name: "notes"}, Spec: networkingv1.IngressSpec{
		Rules: []networkingv1.IngressRule{{Host: "notes.example.com", IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
			Paths: []networkingv1.HTTPIngressPath{{Path: "/", Backend: networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{Name: "notes-web", Port: networkingv1.ServiceBackendPort{Number: 8080}}}}}}}}}}}
	login := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: "app-notes", Name: "login-proxy"}, Spec: networkingv1.IngressSpec{
		Rules: []networkingv1.IngressRule{{Host: "notes.example.com", IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
			Paths: []networkingv1.HTTPIngressPath{{Path: "/oauth2", Backend: networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{Name: "login-proxy", Port: networkingv1.ServiceBackendPort{Number: 4180}}}}}}}}}}}
	c := fakeClient(k8s.Scheme(), app("notes", "https://notes.example.com"), app("installing", ""), ing, login,
		pod("cell-system", "cell-probes", "server"), pod("cell-system", "cell-probes-inside", "server"),
		pod("kube-system", "traefik", "server", corev1.ContainerPort{Name: "web", ContainerPort: 8000}, corev1.ContainerPort{Name: "metrics", ContainerPort: 9100}))
	p := &ProbeTargets{Client: c}
	var services string
	read := func() []fileTarget {
		t.Helper()
		if err := p.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		var cm corev1.ConfigMap
		if err := c.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: cell.ProbeTargetsConfigMap}, &cm); err != nil {
			t.Fatal(err)
		}
		var out []fileTarget
		if err := json.Unmarshal([]byte(cm.Data["targets.json"]), &out); err != nil {
			t.Fatal(err)
		}
		services = cm.Data[cell.IngressRoutersKey]
		return out
	}
	got := read()
	if len(got) != 3 {
		t.Fatalf("targets: %+v", got)
	}
	public, inside, ingress := got[0], got[1], got[2]
	if public.Targets[0] != "cell-probes.cell-system.svc.cluster.local:9115" || inside.Targets[0] != "cell-probes-inside.cell-system.svc.cluster.local:9115" || public.Labels["__param_target"] != "https://notes.example.com/" || public.Labels["__param_module"] != "public" ||
		public.Labels["app"] != "notes" || public.Labels["probe"] != "public" || public.Labels["__node"] != "server" {
		t.Errorf("public probe: %+v", public)
	}
	if inside.Labels["__param_target"] != "http://notes-web.app-notes.svc.cluster.local:8080/healthz" || inside.Labels["__param_hostname"] != "notes.example.com" ||
		inside.Labels["probe"] != "inside" || inside.Labels["__metrics_path__"] != "/probe" {
		t.Errorf("inside probe: %+v", inside)
	}
	// The login proxy's route counts for the app too, named as Traefik does.
	if services != `{"notes":["app-notes-login-proxy-notes-example-com-oauth2@kubernetes","app-notes-notes-notes-example-com@kubernetes","websecure-app-notes-login-proxy-notes-example-com-oauth2@kubernetes","websecure-app-notes-notes-notes-example-com@kubernetes"]}` {
		t.Errorf("services: %s", services)
	}
	if ingress.Targets[0] != "10.42.0.7:9100" || ingress.Labels["__node"] != "server" || ingress.Labels["__metrics_path__"] != "/metrics" {
		t.Errorf("ingress: %+v", ingress)
	}
	// A changed route keeps the one before it, for the history.
	ing.Spec.Rules[0].Host = "wiki.example.com"
	if err := c.Update(ctx, ing); err != nil {
		t.Fatal(err)
	}
	read()
	if services != `{"notes":["app-notes-login-proxy-notes-example-com-oauth2@kubernetes","app-notes-notes-notes-example-com@kubernetes","app-notes-notes-wiki-example-com@kubernetes","websecure-app-notes-login-proxy-notes-example-com-oauth2@kubernetes","websecure-app-notes-notes-notes-example-com@kubernetes","websecure-app-notes-notes-wiki-example-com@kubernetes"]}` {
		t.Errorf("services after a changed route: %s", services)
	}
	// A removed app loses its probes and services; without a running
	// prober none are asked.
	if err := c.Delete(ctx, app("notes", "")); err != nil {
		t.Fatal(err)
	}
	if got := read(); len(got) != 1 || services != "{}" {
		t.Errorf("after removal: %+v %s", got, services)
	}
}
