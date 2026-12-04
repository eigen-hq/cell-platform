package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// The API server refuses hosts that clash with the app's subdomain, each
// other or the cell's, and hosts of an app behind the login proxy.
func TestHostValidation(t *testing.T) {
	ctx := context.Background()
	withHosts := func(mode string, hosts ...cellv1.Host) cellv1.AppSpec {
		s := plainSpec("hv")
		s.Access.Auth.Mode = mode
		s.Access.Hosts = hosts
		return s
	}
	for name, spec := range map[string]cellv1.AppSpec{
		"own-subdomain": withHosts("none", cellv1.Host{Name: "call", Subdomain: "hv"}),
		"twice":         withHosts("none", cellv1.Host{Name: "a", Subdomain: "call"}, cellv1.Host{Name: "b", Subdomain: "call", Kind: "tcp"}),
		"cell":          withHosts("none", cellv1.Host{Name: "a", Subdomain: "auth"}),
		"dash-name":     withHosts("none", cellv1.Host{Name: "call-media", Subdomain: "call"}),
		"bad-kind":      withHosts("none", cellv1.Host{Name: "a", Subdomain: "call", Kind: "udp"}),
		"proxy":         withHosts("proxy", cellv1.Host{Name: "call", Subdomain: "call"}),
	} {
		err := k8s.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "hv"}, Spec: spec}, client.DryRunAll)
		if !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	ok := withHosts("oidc", cellv1.Host{Name: "call", Subdomain: "call"}, cellv1.Host{Name: "turn", Subdomain: "relay", Kind: "tcp", Port: 5349})
	if err := k8s.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "hv"}, Spec: ok}, client.DryRunAll); err != nil {
		t.Error(err)
	}
}

// An app serves its extra hosts with its certificate: an http host through
// its Ingress, a tcp host through a TCP route whose TLS ends at the ingress.
// Each host is reserved for one app, and a host the app drops goes.
func TestAppHosts(t *testing.T) {
	ctx := context.Background()
	spec := plainSpec("office")
	spec.Access.Hosts = []cellv1.Host{
		{Name: "call", Subdomain: "call", Service: "{{ .app.name }}-rtc", Port: 7880},
		{Name: "turn", Subdomain: "relay", Kind: "tcp", Port: 5349},
	}
	spec.Source.Image.Env = []corev1.EnvVar{{Name: "TURN", Value: "{{ .access.hosts.turn }}"}}
	office := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "office"}, Spec: spec}
	if err := k8s.Create(ctx, office); err != nil {
		t.Fatal(err)
	}
	says := func(app *cellv1.App, msg string) {
		t.Helper()
		eventually(t, func() error {
			var a cellv1.App
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(app), &a); err != nil {
				return err
			}
			for _, c := range a.Status.Conditions {
				if c.Status == metav1.ConditionFalse && strings.Contains(c.Message, msg) {
					return nil
				}
			}
			return fmt.Errorf("conditions %+v", a.Status.Conditions)
		})
	}
	d := kubelet(t, "app-office", "office")
	// The app's own service carries the port of a host it reaches.
	var web corev1.Service
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-office", Name: "office"}, &web); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(web.Spec.Ports, func(p corev1.ServicePort) bool { return p.Port == 5349 }) {
		t.Errorf("service ports %+v", web.Spec.Ports)
	}
	// A host whose service is missing fails the app instead of routing nowhere.
	says(office, "host call: the app has no service office-rtc")
	rtc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "app-office", Name: "office-rtc"}, Spec: corev1.ServiceSpec{
		Selector: map[string]string{"app": "office"},
		// UDP on the same number comes first, as TURN's DTLS does.
		Ports: []corev1.ServicePort{{Name: "media", Port: 7880, Protocol: corev1.ProtocolUDP}, {Name: "signal", Port: 7880}},
	}}
	if err := k8s.Create(ctx, rtc); err != nil {
		t.Fatal(err)
	}
	if env := d.Spec.Template.Spec.Containers[0].Env; !slices.Contains(env, corev1.EnvVar{Name: "TURN", Value: "relay.cell.localhost"}) {
		t.Errorf("env %+v", env)
	}
	var ing networkingv1.Ingress
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-office", Name: "office"}, &ing); err != nil {
			return err
		}
		if len(ing.Spec.Rules) != 2 {
			return fmt.Errorf("rules %+v", ing.Spec.Rules)
		}
		return nil
	})
	call := ing.Spec.Rules[1]
	if b := call.HTTP.Paths[0].Backend.Service; call.Host != "call.cell.localhost" || b.Name != "office-rtc" || b.Port.Name != "signal" {
		t.Errorf("call rule %+v", call)
	}
	if h := ing.Spec.TLS[0].Hosts; fmt.Sprint(h) != "[office.cell.localhost call.cell.localhost]" {
		t.Errorf("TLS hosts %v", h)
	}
	cert, err := get(ctx, gvkCertificate, "app-office", "office-tls")
	if err != nil {
		t.Fatal(err)
	}
	if names, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames"); fmt.Sprint(names) != "[office.cell.localhost call.cell.localhost relay.cell.localhost]" {
		t.Errorf("certificate names %v", names)
	}
	// The addresses show once the certificate is issued.
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(office), office); err != nil || len(office.Status.Hosts) != 0 {
		t.Errorf("hosts before the certificate %+v, %v", office.Status.Hosts, err)
	}
	setReady(t, cert)
	var route *unstructured.Unstructured
	eventually(t, func() (err error) {
		route, err = get(ctx, gvkRouteTCP, "app-office", "cell-hosts")
		return err
	})
	routes, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
	if fmt.Sprint(routes) != "[map[match:HostSNI(`relay.cell.localhost`) services:[map[name:office port:5349]]]]" {
		t.Errorf("routes %v", routes)
	}
	if s, _, _ := unstructured.NestedString(route.Object, "spec", "tls", "secretName"); s != "office-tls" {
		t.Errorf("TLS secret %q", s)
	}
	eventually(t, func() error {
		var a cellv1.App
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(office), &a); err != nil {
			return err
		}
		if fmt.Sprint(a.Status.Hosts) != "[{call https://call.cell.localhost} {turn relay.cell.localhost:443}]" {
			return fmt.Errorf("status hosts %+v", a.Status.Hosts)
		}
		return nil
	})

	// A chart's Ingress of a host would take it, or a path of it, from
	// either kind of route.
	chart := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: "app-office", Name: "chart"}, Spec: networkingv1.IngressSpec{
		Rules: []networkingv1.IngressRule{{Host: "relay.cell.localhost"}},
	}}
	if err := k8s.Create(ctx, chart); err != nil {
		t.Fatal(err)
	}
	touch := func() {
		t.Helper()
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(office), office); err != nil {
				return err
			}
			office.Annotations = map[string]string{"touch": fmt.Sprint(time.Now().UnixNano())}
			return k8s.Update(ctx, office)
		}); err != nil {
			t.Fatal(err)
		}
	}
	touch()
	says(office, "host turn: ingress chart of the app serves relay.cell.localhost over HTTPS")
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(chart), chart); err != nil {
			return err
		}
		chart.Spec.Rules[0].Host = "call.cell.localhost"
		return k8s.Update(ctx, chart)
	}); err != nil {
		t.Fatal(err)
	}
	touch()
	says(office, "host call: ingress chart of the app serves call.cell.localhost over HTTPS")
	if err := k8s.Delete(ctx, chart); err != nil {
		t.Fatal(err)
	}
	// A chart's TCP route of a host would take it from either kind of route.
	chartTCP := obj(gvkRouteTCP, "app-office", "chart-tcp").(*unstructured.Unstructured)
	chartTCP.Object["spec"] = map[string]any{"routes": []any{map[string]any{
		"match": "HostSNI(`call.cell.localhost`)", "services": []any{map[string]any{"name": "office-rtc", "port": int64(7880)}},
	}}}
	if err := k8s.Create(ctx, chartTCP); err != nil {
		t.Fatal(err)
	}
	touch()
	says(office, "host call: TCP route chart-tcp of the app serves call.cell.localhost")
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(chartTCP), chartTCP); err != nil {
			return err
		}
		chartTCP.Object["spec"] = map[string]any{"routes": []any{map[string]any{
			"match": "HostSNI(`relay.cell.localhost`)", "services": []any{map[string]any{"name": "office-rtc", "port": int64(7880)}},
		}}}
		return k8s.Update(ctx, chartTCP)
	}); err != nil {
		t.Fatal(err)
	}
	touch()
	says(office, "host turn: TCP route chart-tcp of the app serves relay.cell.localhost")
	if err := k8s.Delete(ctx, chartTCP); err != nil {
		t.Fatal(err)
	}

	// A second app wants the tcp host as its own subdomain.
	other := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "turner"}, Spec: plainSpec("relay")}
	if err := k8s.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	says(other, "relay.cell.localhost is served by app-office/cell-hosts")

	// Dropping the tcp host takes its route and reservation away and hands
	// the name to the waiting app.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(office), office); err != nil {
			return err
		}
		office.Spec.Access.Hosts = office.Spec.Access.Hosts[:1]
		office.Spec.Source.Image.Env = nil
		return k8s.Update(ctx, office)
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(d), d); err != nil {
			return err
		}
		if env := d.Spec.Template.Spec.Containers[0].Env; slices.ContainsFunc(env, func(e corev1.EnvVar) bool { return e.Name == "TURN" }) {
			return fmt.Errorf("env %+v", env)
		}
		return nil
	})
	// The rollout keeps the port the published route reaches; it goes with
	// the route.
	hasPort := func() bool {
		var s corev1.Service
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-office", Name: "office"}, &s); err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(s.Spec.Ports, func(p corev1.ServicePort) bool { return p.Port == 5349 })
	}
	if !hasPort() {
		t.Error("the rollout dropped the routed port")
	}
	kubelet(t, "app-office", "office")
	gone(t, route)
	eventually(t, func() error {
		if hasPort() {
			return fmt.Errorf("port 5349 stays after its route went")
		}
		return nil
	})
	kubelet(t, "app-turner", "turner")
	eventually(t, func() error {
		var ing networkingv1.Ingress
		return k8s.Get(ctx, client.ObjectKey{Namespace: "app-turner", Name: "turner"}, &ing)
	})

	if err := k8s.Delete(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(ctx, office); err != nil {
		t.Fatal(err)
	}
	gone(t, office, other, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "host-call"}})
}
