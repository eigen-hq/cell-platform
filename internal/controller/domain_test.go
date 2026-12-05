package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// An app's own domain (E-330): nothing is asked of Let's Encrypt before DNS
// points the name at the cell; then the name gets a certificate of its
// own, and once that is issued it is the app's address: its route, its
// base URL, its URL and its login's launch address. Sign-ins return to
// both names from the start; the cell address stays the first route.
func TestAppDomain(t *testing.T) {
	ctx := context.Background()
	spec := plainSpec("wiki")
	spec.Access.Auth = cellv1.Auth{Mode: "oidc", RedirectPaths: []string{"/cb"}}
	spec.Access.Domain = "wiki.example.com"
	spec.Source.Image.Env = []corev1.EnvVar{{Name: "BASE", Value: "{{ .access.url }}"}, {Name: "CELL", Value: "{{ .access.cellHost }}"}}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wiki"}, Spec: spec}
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	healthy.Store("wiki", true)
	kubelet(t, "app-wiki", "wiki")
	issued(t, "wiki", "wiki.cell.localhost")
	domain := func(want string) *cellv1.App {
		t.Helper()
		var a cellv1.App
		eventually(t, func() error {
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(app), &a); err != nil {
				return err
			}
			got := "nil"
			if d := a.Status.Domain; d != nil {
				got = fmt.Sprintf("%s %s %q %v", d.Name, d.State, d.Message, d.Record != nil && *d.Record == cellv1.DNSRecord{Type: "A", Name: "wiki.example.com", Value: "192.0.2.10"})
			}
			if got != want {
				return fmt.Errorf("domain %s, want %s", got, want)
			}
			return nil
		})
		return &a
	}
	env := func(want string) {
		t.Helper()
		eventually(t, func() error {
			var d appsv1.Deployment
			if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-wiki", Name: "wiki"}, &d); err != nil {
				return err
			}
			if got := fmt.Sprint(d.Spec.Template.Spec.Containers[0].Env[:2]); got != want {
				return fmt.Errorf("env %s, want %s", got, want)
			}
			return nil
		})
	}
	a := domain(`wiki.example.com Waiting "DNS does not point wiki.example.com at the cell yet" true`)
	env("[{BASE https://wiki.cell.localhost nil} {CELL wiki.cell.localhost nil}]")
	if _, err := get(ctx, gvkCertificate, "app-wiki", domainCert(app, "wiki.example.com")); !apierrors.IsNotFound(err) {
		t.Errorf("a certificate before DNS points: %v", err)
	}
	ident.mu.Lock()
	o := ident.oidc["wiki"]
	ident.mu.Unlock()
	// Nothing has proven the name leads here: no sign-in returns to it.
	if fmt.Sprintf("%v %v %v", o.RedirectURIs, o.Origins, o.LaunchURL) != "[https://wiki.cell.localhost/cb] [https://wiki.cell.localhost] https://wiki.cell.localhost" {
		t.Errorf("login %+v", o)
	}

	// DNS points the name at the cell's public address.
	dns.Store("wiki.example.com", []string{"192.0.2.10"})
	var cert *unstructured.Unstructured
	eventually(t, func() (err error) {
		cert, err = get(ctx, gvkCertificate, "app-wiki", domainCert(app, "wiki.example.com"))
		return err
	})
	if names, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames"); fmt.Sprint(names) != "[wiki.example.com]" {
		t.Errorf("certificate names %v", names)
	}
	domain(`wiki.example.com Issuing "Certificate not ready yet" true`)
	// A lookup that fails once the certificate is asked for moves nothing.
	dns.Delete("wiki.example.com")
	setReady(t, cert)
	a = domain(`wiki.example.com Live "" true`)
	// The app restarts once with the domain as its base URL.
	env("[{BASE https://wiki.example.com nil} {CELL wiki.cell.localhost nil}]")
	kubelet(t, "app-wiki", "wiki")
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(app), a); err != nil {
			return err
		}
		if a.Status.URL != "https://wiki.example.com" {
			return fmt.Errorf("url %s (%+v)", a.Status.URL, a.Status.Conditions)
		}
		return nil
	})
	var ing networkingv1.Ingress
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-wiki", Name: "wiki"}, &ing); err != nil {
			return err
		}
		if len(ing.Spec.Rules) != 2 {
			return fmt.Errorf("rules %+v", ing.Spec.Rules)
		}
		return nil
	})
	if ing.Spec.Rules[0].Host != "wiki.cell.localhost" || ing.Spec.Rules[1].Host != "wiki.example.com" {
		t.Errorf("rules %+v", ing.Spec.Rules)
	}
	if !slices.ContainsFunc(ing.Spec.TLS, func(t networkingv1.IngressTLS) bool {
		return fmt.Sprint(t.Hosts) == "[wiki.example.com]" && t.SecretName == domainCert(app, "wiki.example.com")
	}) {
		t.Errorf("TLS %+v", ing.Spec.TLS)
	}
	eventually(t, func() error {
		ident.mu.Lock()
		defer ident.mu.Unlock()
		o := ident.oidc["wiki"]
		if got := fmt.Sprintf("%v %v %v", o.RedirectURIs, o.Origins, o.LaunchURL); got != "[https://wiki.cell.localhost/cb https://wiki.example.com/cb] [https://wiki.cell.localhost https://wiki.example.com] https://wiki.example.com" {
			return fmt.Errorf("login %s", got)
		}
		return nil
	})
	// The name is the app's: another app cannot take it.
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "domain-wiki.example.com"}, &corev1.ConfigMap{}); err != nil {
		t.Errorf("reservation: %v", err)
	}

	// Without the domain the app is back on its cell address alone.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(app), app); err != nil {
			return err
		}
		app.Spec.Access.Domain = ""
		return k8s.Update(ctx, app)
	}); err != nil {
		t.Fatal(err)
	}
	gone(t, cert)
	env("[{BASE https://wiki.cell.localhost nil} {CELL wiki.cell.localhost nil}]")
	kubelet(t, "app-wiki", "wiki")
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-wiki", Name: "wiki"}, &ing); err != nil {
			return err
		}
		if len(ing.Spec.Rules) != 1 {
			return fmt.Errorf("rules %+v", ing.Spec.Rules)
		}
		return nil
	})
	gone(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "domain-wiki.example.com"}})
	if err := k8s.Delete(ctx, app); err != nil {
		t.Fatal(err)
	}
}

// A personal app or a copy stays on the cell's address.
func TestDomainValidation(t *testing.T) {
	spec := plainSpec("dv")
	spec.Access.Domain = "dv.example.com"
	spec.Access.Auth.Mode = "proxy"
	spec.Owner = "anna"
	if err := k8s.Create(context.Background(), &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "dv"}, Spec: spec}, client.DryRunAll); !apierrors.IsInvalid(err) {
		t.Errorf("personal app with a domain: %v", err)
	}
	spec.Owner, spec.Access.Domain = "", "Not A Domain"
	if err := k8s.Create(context.Background(), &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "dv"}, Spec: spec}, client.DryRunAll); !apierrors.IsInvalid(err) {
		t.Errorf("bad name: %v", err)
	}
}

func TestDomainProblem(t *testing.T) {
	acme := cell.Config{Domain: "cell.example.com", TLS: "acme", PublicAddress: "192.0.2.10"}
	for name, c := range map[string]struct {
		cfg  cell.Config
		want string
	}{
		"wiki.example.com":      {acme, ""},
		"cell.example.com":      {acme, ""}, // the cell's apex is free
		"auth.cell.example.com": {acme, "auth.cell.example.com is a name of the cell's domain: give the app that subdomain instead"},
		"a.example.com":         {cell.Config{Domain: "cell.example.com", TLS: "names", PublicAddress: "192.0.2.10"}, "own domains need a cell with certificates from Let's Encrypt; this one has them through the naming service"},
		"b.example.com":         {cell.Config{Domain: "cell.example.com", TLS: "acme"}, "own domains need a cell with a public address"},
	} {
		if got := c.cfg.DomainProblem(name); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	if r := (cell.Config{PublicAddress: "2001:db8::1"}).DomainRecord("x.example.com"); r.Type != "AAAA" {
		t.Errorf("record %+v", r)
	}
}

// A sign-in at the login proxy returns to the name it started at.
func TestLoginProxyDomain(t *testing.T) {
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "x"}}
	for _, o := range loginProxyObjects(app, "x.cell", "x.example.com", "auth.cell") {
		switch o := o.(type) {
		case *appsv1.Deployment:
			args := o.Spec.Template.Spec.Containers[0].Args
			if !slices.Contains(args, "--whitelist-domain=x.cell") || !slices.Contains(args, "--whitelist-domain=x.example.com") ||
				slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--redirect-url") }) {
				t.Errorf("args %v", args)
			}
		case *networkingv1.Ingress:
			if len(o.Spec.Rules) != 2 || o.Spec.Rules[1].Host != "x.example.com" || o.Spec.TLS[1].SecretName != domainCert(app, "x.example.com") {
				t.Errorf("callbacks %+v", o.Spec)
			}
		}
	}
}

// A move keeps the old name: it sends people on to the new one, path and
// query kept, with the certificate it had; no sign-in returns to it. Once
// the app drops it, its route and certificate go.
func TestDomainMove(t *testing.T) {
	ctx := context.Background()
	spec := plainSpec("docs")
	spec.Access.Auth = cellv1.Auth{Mode: "oidc", RedirectPaths: []string{"/cb"}}
	spec.Access.Domain = "old.example.com"
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "docs"}, Spec: spec}
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	healthy.Store("docs", true)
	dns.Store("old.example.com", []string{"192.0.2.10"})
	dns.Store("new.example.com", []string{"192.0.2.10"})
	kubelet(t, "app-docs", "docs")
	issued(t, "docs", "docs.cell.localhost")
	cert := func(name string) *unstructured.Unstructured {
		t.Helper()
		var c *unstructured.Unstructured
		eventually(t, func() (err error) {
			c, err = get(ctx, gvkCertificate, "app-docs", domainCert(app, name))
			return err
		})
		return c
	}
	old := cert("old.example.com")
	setReady(t, old)
	kubelet(t, "app-docs", "docs")
	update := func(f func(*cellv1.Access)) {
		t.Helper()
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(app), app); err != nil {
				return err
			}
			f(&app.Spec.Access)
			return k8s.Update(ctx, app)
		}); err != nil {
			t.Fatal(err)
		}
	}
	update(func(a *cellv1.Access) { a.Domain, a.FormerDomains = "new.example.com", []string{"old.example.com"} })
	setReady(t, cert("new.example.com"))
	kubelet(t, "app-docs", "docs")
	var route networkingv1.Ingress
	eventually(t, func() error {
		return k8s.Get(ctx, client.ObjectKey{Namespace: "app-docs", Name: movedRoutes}, &route)
	})
	if len(route.Spec.Rules) != 1 || route.Spec.Rules[0].Host != "old.example.com" || route.Spec.TLS[0].SecretName != domainCert(app, "old.example.com") ||
		route.Annotations["traefik.ingress.kubernetes.io/router.middlewares"] != "app-docs-cell-moved@kubernetescrd" {
		t.Errorf("moved route %+v", route)
	}
	// Once the new name is live, the old one sends people there for good.
	eventually(t, func() error {
		mw, err := get(ctx, gvkMiddleware, "app-docs", movedRoutes)
		if err != nil {
			return err
		}
		to, _, _ := unstructured.NestedString(mw.Object, "spec", "redirectRegex", "replacement")
		permanent, _, _ := unstructured.NestedBool(mw.Object, "spec", "redirectRegex", "permanent")
		if to != "https://new.example.com${1}" || !permanent {
			return fmt.Errorf("redirect to %s, permanent %v", to, permanent)
		}
		return nil
	})
	// The old name kept its certificate.
	if c := cert("old.example.com"); c.GetUID() != old.GetUID() {
		t.Error("the old name's certificate was made anew")
	}
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(app), app); err != nil {
			return err
		}
		if len(app.Status.FormerDomains) != 1 || app.Status.FormerDomains[0].State != cellv1.DomainLive || app.Status.URL != "https://new.example.com" {
			return fmt.Errorf("status %+v, url %s", app.Status.FormerDomains, app.Status.URL)
		}
		return nil
	})
	ident.mu.Lock()
	o := ident.oidc["docs"]
	ident.mu.Unlock()
	if fmt.Sprint(o.RedirectURIs) != "[https://docs.cell.localhost/cb https://new.example.com/cb]" {
		t.Errorf("sign-ins return to %v", o.RedirectURIs)
	}

	// Dropped, the old name goes.
	update(func(a *cellv1.Access) { a.FormerDomains = nil })
	gone(t, &route, old, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "domain-old.example.com"}})
	if err := k8s.Delete(ctx, app); err != nil {
		t.Fatal(err)
	}
}
