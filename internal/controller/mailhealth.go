package controller

import (
	"context"
	"encoding/json"
	"net"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/mailcheck"
)

// MailHealth checks once a day what decides whether the own mail server's
// mail arrives (E-342): its DNS records, the blocklists, the MTA-STS policy
// of its mail domain and its certificate. It keeps the report in ConfigMap
// mailcheck.ReportConfigMap; the health check turns it into warnings and
// the API shows it.
type MailHealth struct {
	Client client.Client
	// DNS and Fetch reach the outside; nil means the system's.
	DNS   mailcheck.Resolver
	Fetch mailcheck.Fetch
	Now   func() time.Time
}

// mailCheckEvery is how often the report is renewed; a new mail domain or
// address is checked within the hour.
const mailCheckEvery = 24 * time.Hour

func (m *MailHealth) Start(ctx context.Context) error {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if err := m.Run(ctx); err != nil {
			ctrl.Log.Error(err, "mail check")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// Run checks the own mail server once its last report is a day old or
// about another domain or address. A cell without one keeps no report.
func (m *MailHealth) Run(ctx context.Context) error {
	now := time.Now()
	if m.Now != nil {
		now = m.Now()
	}
	var dns corev1.ConfigMap
	err := m.Client.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.OwnMail}, &dns)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	d := dns.Data
	srv := mailcheck.Server{Domain: d[cell.OwnMailDomain], Host: "mail." + d["domain"], Address: d["address"], Selector: d["selector"], DKIM: d["dkim"]}
	if srv.Domain == "" {
		srv.Domain = d["domain"]
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: mailcheck.ReportConfigMap}}
	err = m.Client.Get(ctx, client.ObjectKeyFromObject(cm), cm)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	var prev mailcheck.Report
	if raw := cm.Data[mailcheck.ReportKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &prev); err != nil {
			ctrl.Log.Info("mail check: the last report is unreadable, checking anew", "error", err.Error())
			prev = mailcheck.Report{}
		}
	}
	if prev.Domain == srv.Domain && prev.Address == srv.Address && now.Sub(prev.Checked) < mailCheckEvery {
		return nil
	}
	resolver := m.DNS
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	check, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	r := mailcheck.Check(check, resolver, m.Fetch, srv, prev, now)
	// cert-manager renews it; the health check warns when it does not
	// (E-260), here it is only shown.
	crt := &unstructured.Unstructured{}
	crt.SetGroupVersionKind(gvkCertificate)
	if err := m.Client.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: "mail-tls"}, crt); err == nil {
		after, _, _ := unstructured.NestedString(crt.Object, "status", "notAfter")
		r.Certificate, _ = time.Parse(time.RFC3339, after)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	cm.Data = map[string]string{mailcheck.ReportKey: string(raw)}
	if cm.ResourceVersion == "" {
		return m.Client.Create(ctx, cm)
	}
	return m.Client.Update(ctx, cm)
}
