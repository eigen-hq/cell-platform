package controller

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// domainCert names the certificate (and its Secret) of the app's own
// domain, apart from the one of its cell names: a domain whose renewal
// fails never takes the cell address down with it.
func domainCert(app *cellv1.App) string { return app.Name + "-domain-tls" }

// ensureDomain serves the app's own domain (E-330). Its certificate is
// asked for once DNS points the name at the cell, as every failed
// validation counts against Let's Encrypt's limits; once it is issued the
// name is the app's address (live). The domain never holds the app up: the
// cell address serves on whatever DNS does. problem says why the cell
// cannot serve the name at all.
func (r *AppReconciler) ensureDomain(ctx context.Context, app *cellv1.App, cfg cell.Config, problem string) (live string, err error) {
	name, ns := app.Spec.Access.Domain, Namespace(app.Name)
	if name == "" {
		app.Status.Domain = nil
		return "", r.deleteOwn(ctx, obj(gvkCertificate, ns, domainCert(app)))
	}
	st := &cellv1.DomainStatus{Name: name, State: cellv1.DomainWaiting, Message: problem}
	app.Status.Domain = st
	if problem != "" {
		return "", nil
	}
	st.Record = cfg.DomainRecord(name)
	// A certificate of the name was asked for already: DNS was right then,
	// and a lookup that fails now must not move the app off its address.
	cur := obj(gvkCertificate, ns, domainCert(app)).(*unstructured.Unstructured)
	err = r.Get(ctx, client.ObjectKeyFromObject(cur), cur)
	if client.IgnoreNotFound(err) != nil {
		return "", err
	}
	if names, _, _ := unstructured.NestedStringSlice(cur.Object, "spec", "dnsNames"); err != nil || !slices.Equal(names, []string{name}) {
		if !r.pointsHere(ctx, name, cfg.PublicAddress) {
			st.Message = "DNS does not point " + name + " at the cell yet"
			return "", nil
		}
	}
	published, err := r.apply(ctx, certificate(app, domainCert(app), []string{name}))
	if err != nil {
		return "", err
	}
	ok, msg, err := readyCondition(findKind(published, "Certificate"))
	if err != nil || !ok {
		st.State, st.Message = cellv1.DomainIssuing, msg
		return "", err
	}
	st.State = cellv1.DomainLive
	return name, nil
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
