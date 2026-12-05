package controller

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/mailcheck"
)

type mailDNS map[string][]string

func (f mailDNS) LookupTXT(_ context.Context, name string) ([]string, error) { return f[name], nil }
func (f mailDNS) LookupAddr(context.Context, string) ([]string, error)       { return nil, nil }
func (f mailDNS) LookupMX(context.Context, string) ([]*net.MX, error)        { return nil, nil }
func (f mailDNS) LookupHost(_ context.Context, host string) ([]string, error) {
	if v, ok := f["host:"+host]; ok {
		return v, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// The own mail server is checked once a day, and at once for a new mail
// domain (E-342); a cell without one keeps no report.
func TestMailHealth(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	crt := &unstructured.Unstructured{}
	crt.SetGroupVersionKind(gvkCertificate)
	crt.SetNamespace(cell.SystemNamespace)
	crt.SetName("mail-tls")
	_ = unstructured.SetNestedField(crt.Object, "2027-02-01T00:00:00Z", "status", "notAfter")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(crt).Build()
	now := time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC)
	dns := mailDNS{"host:1.2.0.192.zen.spamhaus.org": {"127.0.0.2"}}
	m := &MailHealth{Client: c, DNS: dns, Now: func() time.Time { return now }}
	report := func() mailcheck.Report {
		t.Helper()
		var cm corev1.ConfigMap
		if err := c.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: mailcheck.ReportConfigMap}, &cm); err != nil {
			t.Fatal(err)
		}
		var r mailcheck.Report
		if err := json.Unmarshal([]byte(cm.Data[mailcheck.ReportKey]), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	var none corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: mailcheck.ReportConfigMap}, &none); err == nil {
		t.Fatal("a report without an own mail server")
	}
	own := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.OwnMail},
		Data: map[string]string{"domain": "cell.example.org", "address": "192.0.2.1", "selector": "mail", "dkim": "KEY"}}
	if err := c.Create(ctx, own); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	r := report()
	if r.Domain != "cell.example.org" || !r.Checked.Equal(now) || r.Blocklists[0].State != mailcheck.Listed || r.Certificate.Format(time.DateOnly) != "2027-02-01" {
		t.Fatalf("report: %+v", r)
	}
	// Within the day nothing is asked again.
	delete(dns, "host:1.2.0.192.zen.spamhaus.org")
	now = now.Add(23 * time.Hour)
	if err := m.Run(ctx); err != nil || report().Blocklists[0].State != mailcheck.Listed {
		t.Fatalf("checked again within the day: %v %+v", err, report())
	}
	// A new mail domain is checked at once.
	own.Data[cell.OwnMailDomain] = "example.com"
	if err := c.Update(ctx, own); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if r := report(); r.Domain != "example.com" || r.Blocklists[0].State != mailcheck.Clear {
		t.Errorf("after the switch: %+v", r)
	}
}
