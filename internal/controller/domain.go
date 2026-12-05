package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// ownDomain labels the certificates of the app's own names.
const ownDomain = "cell.internal/own-domain"

// domainCert names the certificate (and its Secret) of one of the app's
// own names, apart from the one of its cell names: a name whose renewal
// fails never takes the cell address down with it. It goes by the name,
// so a move keeps the old name's certificate.
func domainCert(app *cellv1.App, name string) string {
	h := sha256.Sum256([]byte(name))
	return app.Name + "-d" + hex.EncodeToString(h[:4]) + "-tls"
}

// ownNames are the app's own names the cell can serve: its domain and
// those it moved from (E-330).
func ownNames(app *cellv1.App, cfg cell.Config) []string {
	var names []string
	for _, n := range append([]string{app.Spec.Access.Domain}, app.Spec.Access.FormerDomains...) {
		if n != "" && cfg.DomainProblem(n) == "" {
			names = append(names, n)
		}
	}
	return names
}

// ensureDomains serves the app's own names (E-330): its domain, which is
// the app's address once live, and the names it moved from, which send
// people on once live (moved). The names never hold the app up: the cell
// address serves on whatever DNS does.
func (r *AppReconciler) ensureDomains(ctx context.Context, app *cellv1.App, cfg cell.Config) (live string, moved []string, err error) {
	app.Status.Domain, app.Status.FormerDomains = nil, nil
	var want []string
	if d := app.Spec.Access.Domain; d != "" {
		if app.Status.Domain, err = r.serveName(ctx, app, cfg, d); err != nil {
			return "", nil, err
		}
		if app.Status.Domain.State == cellv1.DomainLive {
			live = d
		}
		want = append(want, domainCert(app, d))
	}
	for _, d := range app.Spec.Access.FormerDomains {
		st, err := r.serveName(ctx, app, cfg, d)
		if err != nil {
			return "", nil, err
		}
		app.Status.FormerDomains = append(app.Status.FormerDomains, *st)
		if st.State == cellv1.DomainLive {
			moved = append(moved, d)
		}
		want = append(want, domainCert(app, d))
	}
	// The certificates of names the app no longer has go.
	var certs unstructured.UnstructuredList
	certs.SetGroupVersionKind(gvkCertificate.GroupVersion().WithKind(gvkCertificate.Kind + "List"))
	if err := r.List(ctx, &certs, client.InNamespace(Namespace(app.Name)), client.HasLabels{ownDomain}); err != nil {
		return "", nil, err
	}
	for i := range certs.Items {
		if !slices.Contains(want, certs.Items[i].GetName()) {
			if err := r.deleteOwn(ctx, &certs.Items[i]); err != nil {
				return "", nil, err
			}
		}
	}
	return live, moved, nil
}

// dropDomains deletes the certificates of the app's own names and their
// Secrets: the names are released, cert-manager must not renew them.
func (r *AppReconciler) dropDomains(ctx context.Context, app *cellv1.App) error {
	var certs unstructured.UnstructuredList
	certs.SetGroupVersionKind(gvkCertificate.GroupVersion().WithKind(gvkCertificate.Kind + "List"))
	if err := r.List(ctx, &certs, client.InNamespace(Namespace(app.Name)), client.HasLabels{ownDomain}); err != nil {
		return err
	}
	for i := range certs.Items {
		c := &certs.Items[i]
		if err := client.IgnoreNotFound(r.Delete(ctx, c)); err != nil {
			return err
		}
		if err := client.IgnoreNotFound(r.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: c.GetNamespace(), Name: c.GetName()}})); err != nil {
			return err
		}
	}
	return nil
}

// serveName asks for the certificate of one of the app's own names once
// DNS points it at the cell, as every failed validation counts against
// Let's Encrypt's limits; once asked for, a lookup that fails moves
// nothing.
func (r *AppReconciler) serveName(ctx context.Context, app *cellv1.App, cfg cell.Config, name string) (*cellv1.DomainStatus, error) {
	st := &cellv1.DomainStatus{Name: name, State: cellv1.DomainWaiting, Message: cfg.DomainProblem(name)}
	if st.Message != "" {
		return st, nil
	}
	st.Record = cfg.DomainRecord(name)
	cert := certificate(app, domainCert(app, name), []string{name})
	l := labels(app)
	l[ownDomain] = "true"
	cert.SetLabels(l)
	cur := obj(gvkCertificate, cert.GetNamespace(), cert.GetName())
	err := r.Get(ctx, client.ObjectKeyFromObject(cur), cur)
	if client.IgnoreNotFound(err) != nil {
		return nil, err
	}
	if err != nil && !r.pointsHere(ctx, name, cfg.PublicAddress) {
		st.Message = "DNS does not point " + name + " at the cell yet"
		return st, nil
	}
	published, err := r.apply(ctx, cert)
	if err != nil {
		return nil, err
	}
	ok, msg, err := readyCondition(findKind(published, "Certificate"))
	if err != nil || !ok {
		st.State, st.Message = cellv1.DomainIssuing, msg
		return st, err
	}
	st.State = cellv1.DomainLive
	return st, nil
}

// movedRoute sends people from the names the app moved away from on to
// its address, path and query kept: a Middleware and an Ingress of the
// app's, which never reach its pods. Browsers keep a permanent redirect
// for good: only one to the app's own live domain is (308); until that is
// live, they go to its cell address for the time being (307).
func movedRoute(app *cellv1.App, svc string, moved []string, addr string, permanent bool) []client.Object {
	ns := Namespace(app.Name)
	mw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
		"metadata": map[string]any{"name": movedRoutes, "namespace": ns, "labels": toAny(labels(app))},
		"spec": map[string]any{"redirectRegex": map[string]any{
			"regex": "^https?://[^/]+(.*)", "replacement": "https://" + addr + "${1}", "permanent": permanent,
		}},
	}}
	prefix := networkingv1.PathTypePrefix
	ing := &networkingv1.Ingress{ObjectMeta: meta(app, movedRoutes), Spec: networkingv1.IngressSpec{IngressClassName: ptr("traefik")}}
	ing.Annotations = map[string]string{"traefik.ingress.kubernetes.io/router.middlewares": ns + "-" + movedRoutes + "@kubernetescrd"}
	for _, name := range moved {
		ing.Spec.TLS = append(ing.Spec.TLS, networkingv1.IngressTLS{Hosts: []string{name}, SecretName: domainCert(app, name)})
		ing.Spec.Rules = append(ing.Spec.Rules, networkingv1.IngressRule{Host: name, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
			Paths: []networkingv1.HTTPIngressPath{{Path: "/", PathType: &prefix, Backend: networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{Name: svc, Port: networkingv1.ServiceBackendPort{Number: app.Spec.Access.Port}},
			}}},
		}}})
	}
	return []client.Object{mw, ing}
}

// pointsHere tells whether DNS answers name with the cell's public
// address, directly or through a CNAME.
func (r *AppReconciler) pointsHere(ctx context.Context, name, address string) bool {
	lookup := net.DefaultResolver.LookupHost
	if r.LookupHost != nil {
		lookup = r.LookupHost
	}
	want, err := netip.ParseAddr(address)
	if err != nil {
		return false
	}
	addrs, _ := lookup(ctx, name)
	return slices.ContainsFunc(addrs, func(a string) bool {
		p, err := netip.ParseAddr(a)
		return err == nil && p.Unmap() == want.Unmap()
	})
}

// nativeClient is the client ID of one of the app's own clients (E-331):
// "_" is in no app's name, so no app's client ID is another's.
func nativeClient(app *cellv1.App, name string) string { return app.Name + "_" + name }

// clientRedirects are where a client of the app receives the sign-in: a
// path on each of the app's names, anything else as declared.
func clientRedirects(c cellv1.Client, hosts []string) []string {
	var out []string
	for _, u := range c.RedirectURIs {
		if !strings.HasPrefix(u, "/") {
			out = append(out, u)
			continue
		}
		for _, h := range hosts {
			out = append(out, "https://"+h+u)
		}
	}
	return out
}
