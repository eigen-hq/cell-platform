package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/mailcheck"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
)

// Mail is taken only after its check passes; an invite mails the link once
// mail is set and returns it before.
func TestMailAndInvites(t *testing.T) {
	h := newHarness(t)
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "alice", "name": "Alice", "email": "a@example.org"})
	code, body := h.do("POST", "/v0/users/alice/invite", "admin", nil)
	if code != 201 || field(body, "mailed") != false || field(body, "link") == nil {
		t.Fatalf("invite without mail: %d %v", code, body)
	}
	if code, _ = h.do("POST", "/v0/users/alice/invite", "viewer", nil); code != 403 {
		t.Errorf("viewer invites: %d", code)
	}
	if code, body = h.do("GET", "/v0/mail", "admin", nil); code != 200 || field(body, "configured") != false {
		t.Errorf("mail before: %d %v", code, body)
	}
	smtp := map[string]any{"host": "smtp.example.org", "username": "cell", "password": "pw", "from": "cell@example.org"}
	h.server.CheckMail = func(context.Context, keycloak.Mail) error { return errors.New("connection refused") }
	if code, _ = h.do("PUT", "/v0/mail", "admin", smtp); code != 400 {
		t.Errorf("failed check: %d", code)
	}
	h.server.CheckMail = func(context.Context, keycloak.Mail) error { return nil }
	if code, _ = h.do("PUT", "/v0/mail", "admin", map[string]any{"host": "smtp.example.org", "from": "Cell <cell@example.org>"}); code != 400 {
		t.Errorf("display name in from: %d", code)
	}
	if code, body = h.do("PUT", "/v0/mail", "admin", smtp); code != 200 || field(body, "port") != float64(587) {
		t.Fatalf("set mail: %d %v", code, body)
	}
	// The API writes only Secret cell-mail; the operator sets the identity
	// from it (TestMailSync).
	var s corev1.Secret
	if err := h.server.Kube.Get(context.Background(), client.ObjectKey{Namespace: "cell-system", Name: "cell-mail"}, &s); err != nil || string(s.Data["password"]) != "pw" || string(s.Data["port"]) != "587" {
		t.Fatalf("mail settings for the operator: %v %v", err, s.Data)
	}
	// An empty password keeps the one set before, but only for the same
	// server and login.
	if code, body = h.do("PUT", "/v0/mail", "admin", map[string]any{"host": "smtp.example.org", "username": "cell", "from": "it@example.org"}); code != 200 {
		t.Fatalf("change sender only: %d %v", code, body)
	}
	if err := h.server.Kube.Get(context.Background(), client.ObjectKey{Namespace: "cell-system", Name: "cell-mail"}, &s); err != nil || string(s.Data["password"]) != "pw" || string(s.Data["from"]) != "it@example.org" {
		t.Fatalf("password kept: %v %v", err, s.Data)
	}
	if code, _ = h.do("PUT", "/v0/mail", "admin", map[string]any{"host": "smtp.other.example", "username": "cell", "from": "it@example.org"}); code != 400 {
		t.Errorf("password to another server: %d", code)
	}
	m, err := cell.ReadMail(s.Data)
	if err != nil {
		t.Fatal(err)
	}
	h.server.Identity.(*fakeIdentity).setMail(m)
	if code, body = h.do("GET", "/v0/mail", "admin", nil); code != 200 || field(body, "configured") != true || field(body, "password") != nil {
		t.Errorf("mail after: %d %v", code, body)
	}
	if code, body = h.do("POST", "/v0/users/alice/invite", "admin", nil); code != 201 || field(body, "mailed") != true || field(body, "link") != nil {
		t.Errorf("invite with mail: %d %v", code, body)
	}
	if code, _ = h.do("POST", "/v0/users/bob/invite", "admin", nil); code != 404 {
		t.Errorf("invite unknown: %d", code)
	}
}

// Admins remove people, but not themselves, superusers or service accounts.
// DELETE ?now=true deletes a person at once.
func TestRemoveUser(t *testing.T) {
	h := newHarness(t)
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "alice", "name": "Alice"})
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "admin-user", "name": "Me"})
	for _, c := range []struct {
		name, caller string
		want         int
	}{
		{"alice", "viewer", 403},
		{"admin-user", "admin", 400},
		{"admin", "admin", 403},
		{"cell-agent-ops", "admin", 400},
		{"bob", "admin", 404},
		{"alice", "admin", 204},
		{"alice", "admin", 404},
	} {
		if code, body := h.do("DELETE", "/v0/users/"+c.name+"?now=true", c.caller, nil); code != c.want {
			t.Errorf("%s removes %s: %d %v, want %d", c.caller, c.name, code, body, c.want)
		}
	}
}

type fakeDNS map[string][]string

func (f fakeDNS) LookupTXT(_ context.Context, name string) ([]string, error) { return f[name], nil }
func (f fakeDNS) LookupAddr(_ context.Context, addr string) ([]string, error) {
	return f["ptr:"+addr], nil
}
func (f fakeDNS) LookupHost(_ context.Context, host string) ([]string, error) {
	return f["host:"+host], nil
}
func (f fakeDNS) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	hosts, ok := f["mx:"+name]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	var mxs []*net.MX
	for _, h := range hosts {
		mxs = append(mxs, &net.MX{Host: h})
	}
	return mxs, nil
}

// The delivery check tries each mail server in turn, takes a domain without
// MX records as its own server, and none behind a null MX.
func TestCheckDelivery(t *testing.T) {
	var dialed []string
	dial := func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		if addr != "up.example:25" {
			return nil, errors.New("blocked")
		}
		conn, peer := net.Pipe()
		go func() { _, _ = peer.Write([]byte("220 up.example ESMTP\r\n")); _, _ = io.Copy(io.Discard, peer) }()
		return conn, nil
	}
	dns := fakeDNS{"mx:a.example": {"down.example.", "up.example."}, "mx:null.example": {"."}}
	for _, c := range []struct {
		domains []string
		ok      bool
		dialed  []string
	}{
		{[]string{"a.example"}, true, []string{"down.example:25", "up.example:25"}},
		{[]string{"up.example"}, true, []string{"up.example:25"}},
		{[]string{"null.example"}, false, nil},
		{[]string{"null.example", "b.example"}, false, []string{"b.example:25"}},
	} {
		dialed = nil
		err := checkDelivery(context.Background(), dns, dial, c.domains)
		if (err == nil) != c.ok || !slices.Equal(dialed, c.dialed) {
			t.Errorf("%v: %v, dialed %v", c.domains, err, dialed)
		}
	}
}

// The cell's own mail server: its DNS records show before it is used, and
// it is taken only once the cell reaches its people's mail servers.
func TestOwnMail(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if code, _ := h.do("PUT", "/v0/mail", "admin", map[string]any{"own": true}); code != 400 {
		t.Errorf("own without a server: %d", code)
	}
	cm := &corev1.ConfigMap{}
	cm.Namespace, cm.Name = "cell-system", cell.OwnMail
	cm.Data = map[string]string{"domain": "example.org", "address": "192.0.2.1", "selector": "mail", "dkim": "KEY"}
	if err := h.server.Kube.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	h.server.DNS = fakeDNS{"example.org": {"v=spf1 ip4:192.0.2.1 -all"}, "mail._domainkey.example.org": {"v=DKIM1; k=rsa; p=OTHER"},
		"ptr:192.0.2.1": {"mail.example.org."}, "host:mail.example.org": {"192.0.2.9"}, "mx:example.org": {"Mail.example.org."}}
	code, body := h.do("GET", "/v0/mail", "admin", nil)
	own, _ := field(body, "ownServer").(map[string]any)
	if code != 200 || field(body, "own") != false || own == nil || own["from"] != "cell@example.org" {
		t.Fatalf("mail with own server: %d %v", code, body)
	}
	set := map[string]bool{}
	for _, r := range own["records"].([]any) {
		r := r.(map[string]any)
		set[r["type"].(string)+" "+r["name"].(string)] = r["set"].(bool)
	}
	if !set["TXT example.org"] || set["TXT mail._domainkey.example.org"] || set["TXT _dmarc.example.org"] || set["A mail.example.org"] || !set["PTR 192.0.2.1"] || !set["MX example.org"] {
		t.Errorf("records: %v", set)
	}

	if code, _ = h.do("PUT", "/v0/mail", "admin", map[string]any{"own": true, "host": "smtp.example.org"}); code != 400 {
		t.Errorf("own with a host: %d", code)
	}
	if code, _ = h.do("PUT", "/v0/mail", "admin", map[string]any{"host": cell.OwnMailHost, "from": "x@example.org"}); code != 400 {
		t.Errorf("own server as relay: %d", code)
	}
	var checked keycloak.Mail
	h.server.CheckMail = func(_ context.Context, m keycloak.Mail) error { checked = m; return nil }
	if code, _ = h.do("PUT", "/v0/mail", "admin", map[string]any{"own": true}); code != 400 {
		t.Errorf("own with nobody to reach: %d", code)
	}
	// An address on the cell's own domain is the server being switched on:
	// nothing to reach (E-274).
	var reached []string
	h.server.CheckDelivery = func(_ context.Context, d []string) error { reached = d; return errors.New("port 25 blocked") }
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "bob", "name": "Bob", "email": "bob@Example.org"})
	if code, body := h.do("PUT", "/v0/mail", "admin", map[string]any{"own": true}); code != 400 || reached != nil || !strings.Contains(fmt.Sprint(body), "real mail address outside example.org") {
		t.Errorf("only the own domain: %d %v %v", code, body, reached)
	}
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "alice", "name": "Alice", "email": "a@Mail.Example.NET"})
	if code, body := h.do("PUT", "/v0/mail", "admin", map[string]any{"own": true}); code != 400 || !slices.Equal(reached, []string{"mail.example.net"}) || !strings.Contains(fmt.Sprint(body), "port 25 blocked") {
		t.Errorf("blocked port 25: %d %v %v", code, body, reached)
	}
	// Only null MX left: the addresses are the problem, not port 25.
	h.server.CheckDelivery = func(_ context.Context, d []string) error { return fmt.Errorf("%w for %s", errNoMailServer, d[0]) }
	if code, body := h.do("PUT", "/v0/mail", "admin", map[string]any{"own": true}); code != 400 || !strings.Contains(fmt.Sprint(body), "real mail address") {
		t.Errorf("null MX only: %d %v", code, body)
	}
	var s corev1.Secret
	if err := h.server.Kube.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-mail"}, &s); err == nil {
		t.Errorf("settings changed after a failed check: %v", s.Data)
	}
	h.server.CheckDelivery = func(context.Context, []string) error { return nil }
	if code, body = h.do("PUT", "/v0/mail", "admin", map[string]any{"own": true}); code != 200 || field(body, "own") != true || !checked.Own() {
		t.Fatalf("own: %d %v %+v", code, body, checked)
	}
	if err := h.server.Kube.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-mail"}, &s); err != nil || string(s.Data["host"]) != cell.OwnMailHost || string(s.Data["from"]) != "cell@example.org" || string(s.Data["username"]) != "" {
		t.Fatalf("own settings: %v %v", err, s.Data)
	}
}

// A mail domain of the company's own: its records show before the switch,
// which waits for the DKIM record and moves the mailboxes and the cell's
// sender; the server keeps its name on the cell domain (E-340).
func TestOwnMailDomain(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	mail := &fakeMailboxes{boxes: map[string]*stalwart.Mailbox{}}
	h.server.Mailboxes = mail
	if err := h.server.Kube.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.OwnMail},
		Data: map[string]string{"domain": "example.org", "address": "192.0.2.1", "selector": "mail", "dkim": "KEY"}}); err != nil {
		t.Fatal(err)
	}
	own := keycloak.Mail{Host: cell.OwnMailHost, Port: cell.OwnMailPort, From: "cell@example.org"}
	if err := h.server.Kube.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.MailSettings}, Data: own.Data()}); err != nil {
		t.Fatal(err)
	}
	dns := fakeDNS{}
	h.server.DNS = dns
	code, body := h.do("GET", "/v0/mail/domain?name=Example.COM.", "admin", nil)
	names := map[string]bool{}
	for _, r := range field(body, "records").([]any) {
		r := r.(map[string]any)
		names[r["type"].(string)+" "+r["name"].(string)] = true
	}
	if code != 200 || field(body, "domain") != "example.com" || field(body, "host") != "mail.example.org" || field(body, "proven") != false ||
		!names["TXT example.com"] || !names["TXT mail._domainkey.example.com"] || !names["MX example.com"] || !names["A mail.example.org"] {
		t.Fatalf("preview: %d %v", code, body)
	}
	for _, c := range []struct {
		caller, domain string
		want           int
	}{
		{"viewer", "example.com", 403},
		{"admin", "192.0.2.1", 400},
		{"admin", "localhost", 400},
		{"admin", "example.com", 409}, // no DKIM record yet
	} {
		if code, body := h.do("PUT", "/v0/mail/domain", c.caller, map[string]any{"domain": c.domain}); code != c.want {
			t.Errorf("%s sets %s: %d %v, want %d", c.caller, c.domain, code, body, c.want)
		}
	}
	dns["mail._domainkey.example.com"] = []string{"v=DKIM1; k=rsa; p=KEY"}
	// Mail to a person's address on the domain goes to the mailbox of its
	// name once the cell takes the domain: another person's is refused.
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "anna", "name": "Anna", "email": "anna@example.org"})
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "anna.smith", "name": "Anna Smith", "email": "Anna@example.com"})
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "bob", "name": "Bob", "email": "bob@example.com"})
	if code, body := h.do("POST", "/v0/users/anna/mailbox", "admin", nil); code != 201 {
		t.Fatalf("mailbox: %d %v", code, body)
	}
	code, body = h.do("GET", "/v0/mail/domain?name=example.com", "admin", nil)
	if code != 200 || fmt.Sprint(field(body, "taken")) != "[Anna@example.com of anna.smith]" || fmt.Sprint(field(body, "missing")) != "[bob@example.com]" {
		t.Errorf("stray mail: %d %v", code, body)
	}
	if code, body := h.do("PUT", "/v0/mail/domain", "admin", map[string]any{"domain": "example.com"}); code != 409 || !strings.Contains(fmt.Sprint(body), "anna.smith") {
		t.Errorf("switch with another person's mailbox: %d %v", code, body)
	}
	h.do("PATCH", "/v0/users/anna.smith", "admin", map[string]any{"email": "smith@example.org"})
	if code, body = h.do("PUT", "/v0/mail/domain", "admin", map[string]any{"domain": "example.com"}); code != 200 {
		t.Fatalf("switch: %d %v", code, body)
	}
	srv, _ := field(body, "ownServer").(map[string]any)
	if srv["domain"] != "example.com" || srv["from"] != "cell@example.com" || srv["host"] != "mail.example.org" || srv["proven"] != true {
		t.Errorf("after the switch: %v", srv)
	}
	if mail.domain != "example.com" || mail.setups != 1 {
		t.Errorf("mail server on %q after %d setups", mail.domain, mail.setups)
	}
	var s corev1.Secret
	if err := h.server.Kube.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: cell.MailSettings}, &s); err != nil || string(s.Data["from"]) != "cell@example.com" {
		t.Errorf("the cell's sender: %v %s", err, s.Data["from"])
	}
	if code, body = h.do("GET", "/v0/mailboxes", "admin", nil); code != 200 || field(body, "domain") != "example.com" || field(body, "host") != "mail.example.org" {
		t.Errorf("mailboxes: %d %v", code, body)
	}
	// On the domain, a mailbox for a name another person's address has
	// would take that person's mail.
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "carol", "name": "Carol", "email": "dave@Example.com"})
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "dave", "name": "Dave", "email": "d@example.org"})
	if code, body := h.do("POST", "/v0/users/dave/mailbox", "admin", nil); code != 409 || !strings.Contains(fmt.Sprint(body), "carol") {
		t.Errorf("mailbox for another person's address: %d %v", code, body)
	}
	mail.domain = ""
	if err := h.server.SyncMailDomain(ctx); err != nil || mail.domain != "example.com" {
		t.Errorf("sync: %v %q", err, mail.domain)
	}
	// Back to the cell domain needs no record.
	if code, body = h.do("PUT", "/v0/mail/domain", "admin", map[string]any{"domain": ""}); code != 200 || mail.domain != "example.org" {
		t.Fatalf("back: %d %v %q", code, body, mail.domain)
	}
	var cm corev1.ConfigMap
	if err := h.server.Kube.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: cell.OwnMail}, &cm); err != nil || cm.Data[cell.OwnMailDomain] != "" || cm.Data["domain"] != "example.org" {
		t.Errorf("configmap: %v %v", err, cm.Data)
	}
}

// GET /v0/mail shows the operator's daily check of the server, and none
// of a check that was about another mail domain (E-342).
func TestMailHealthView(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.server.Kube.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.OwnMail},
		Data: map[string]string{"domain": "example.org", "address": "192.0.2.1", "selector": "mail", "dkim": "KEY"}}); err != nil {
		t.Fatal(err)
	}
	h.server.DNS = fakeDNS{}
	report := mailcheck.Report{Checked: time.Now().UTC(), Domain: "example.org", Address: "192.0.2.1",
		Blocklists: []mailcheck.Listing{{List: "Spamhaus ZEN", Zone: "zen.spamhaus.org", Of: "192.0.2.1", State: mailcheck.Listed, Code: "127.0.0.2"}},
		Policy:     mailcheck.Policy{State: mailcheck.None}, Certificate: time.Now().Add(60 * 24 * time.Hour).UTC()}
	raw, _ := json.Marshal(report)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: mailcheck.ReportConfigMap}, Data: map[string]string{mailcheck.ReportKey: string(raw)}}
	if err := h.server.Kube.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	code, body := h.do("GET", "/v0/mail", "admin", nil)
	health, _ := field(body, "ownServer").(map[string]any)["health"].(map[string]any)
	if code != 200 || health == nil || health["blocklists"].([]any)[0].(map[string]any)["state"] != "listed" || health["certificate"] == nil {
		t.Fatalf("health: %d %v", code, body)
	}
	report.Domain = "example.com"
	raw, _ = json.Marshal(report)
	cm.Data[mailcheck.ReportKey] = string(raw)
	if err := h.server.Kube.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if _, body = h.do("GET", "/v0/mail", "admin", nil); field(body, "ownServer").(map[string]any)["health"] != nil {
		t.Errorf("a check of another domain: %v", body)
	}
}

// The app's page shows how it sends mail (E-341).
func TestAppMailView(t *testing.T) {
	wiki := installed("wiki", "oidc")
	wiki.Status.Mail = &cellv1.MailStatus{Address: "wiki@example.com", Sends: true, Relay: "smtp.provider.example"}
	h := newHarness(t, wiki)
	code, body := h.do("GET", "/v0/apps/wiki", "admin", nil)
	if code != 200 {
		t.Fatalf("%d %v", code, body)
	}
	m, _ := field(body, "mail").(map[string]any)
	if m["address"] != "wiki@example.com" || m["sends"] != true || m["relay"] != "smtp.provider.example" {
		t.Fatalf("mail: %v", body)
	}
}
