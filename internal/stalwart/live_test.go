package stalwart

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"slices"
	"testing"
)

// TestLiveAdminMail runs against a Stalwart started by hand, e.g.
// docker run -p 18081:8080 -e STALWART_RECOVERY_ADMIN=admin:testpw
// stalwartlabs/stalwart:v1.2.2, with STALWART_TEST_URL=http://localhost:18081
// and STALWART_TEST_PASSWORD=testpw.
func TestLiveAdminMail(t *testing.T) {
	url := os.Getenv("STALWART_TEST_URL")
	if url == "" {
		t.Skip("STALWART_TEST_URL is not set")
	}
	ctx := context.Background()
	c := &Client{URL: url, Password: os.Getenv("STALWART_TEST_PASSWORD"), Domain: "live.test", HTTP: http.DefaultClient}
	if id, err := c.domainID(ctx); err != nil {
		t.Fatal(err)
	} else if id == "" {
		manual := map[string]any{"@type": "Manual"}
		if _, err := c.create(ctx, "Domain", map[string]any{"name": c.Domain, "certificateManagement": manual, "dkimManagement": manual, "dnsManagement": manual}); err != nil {
			t.Fatal(err)
		}
	}
	d, err := c.domainID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// postmaster@ once carried abuse@ as an alias: the abuse list takes
	// the address once postmaster lets go of it.
	if _, err := c.create(ctx, "MailingList", map[string]any{"name": Postmaster, "domainId": d, "recipients": map[string]bool{"a@live.test": true},
		"aliases": map[string]any{"0": map[string]any{"name": Abuse, "domainId": d, "enable": true}}}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name string
		to   []string
	}{
		{Postmaster, []string{"a@live.test"}},
		{Abuse, []string{"b@outside.test", "a@live.test"}},
		{Abuse, []string{"a@live.test"}},
		{Postmaster, []string{}},
		{Abuse, []string{}},
		{Abuse, []string{}},
	} {
		if err := c.SetAdminMail(ctx, step.name, step.to); err != nil {
			t.Fatal(step, err)
		}
		got, err := c.AdminMail(ctx, step.name)
		slices.Sort(step.to)
		if err != nil || !slices.Equal(got, step.to) {
			t.Fatalf("set %v, got %v %v", step, got, err)
		}
	}
	for _, name := range []string{Postmaster, Abuse} {
		if l, err := c.mailingList(ctx, d, name); l != nil || err != nil {
			t.Fatalf("%s stays without recipients: %v %v", name, l, err)
		}
	}
}

// TestLiveMailDomain moves the server to a mail domain of the company's own
// (E-340): the mailbox and its login follow, and the server keeps its
// name. Needs the server of TestLiveAdminMail with the DKIM key and a
// certificate mounted at the paths of deploy/base/mail.yaml, and
// STALWART_TEST_SMTP, its port 465 (e.g. localhost:18165).
func TestLiveMailDomain(t *testing.T) {
	url, smtpAddr := os.Getenv("STALWART_TEST_URL"), os.Getenv("STALWART_TEST_SMTP")
	if url == "" || smtpAddr == "" {
		t.Skip("STALWART_TEST_URL or STALWART_TEST_SMTP is not set")
	}
	ctx := context.Background()
	c := &Client{URL: url, Password: os.Getenv("STALWART_TEST_PASSWORD"), Domain: "cell.test", Host: "mail.cell.test", HTTP: http.DefaultClient}
	if err := c.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Create(ctx, "jane", "Jane"); err != nil && !errors.Is(err, ErrExists) {
		t.Fatal(err)
	}
	c.SetDomain("corp.test")
	if err := c.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	boxes, err := c.List(ctx)
	if err != nil || len(boxes) != 1 || boxes[0].Address != "jane@corp.test" {
		t.Fatalf("mailboxes after the move: %v %v", boxes, err)
	}
	_, secret, err := c.AddPassword(ctx, "jane", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := login(smtpAddr, "jane@corp.test", secret, "jane@corp.test"); err != nil {
		t.Errorf("login on the new domain: %v", err)
	}
	var sys struct{ DefaultHostname string }
	if err := c.singleton(ctx, "SystemSettings", []string{"defaultHostname"}, &sys); err != nil || sys.DefaultHostname != "mail.cell.test" {
		t.Errorf("host name %q %v", sys.DefaultHostname, err)
	}
}

// login signs in over implicit TLS and has from accepted as the sender.
func login(addr, user, password, from string) error {
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true}) // the test server's own certificate
	if err != nil {
		return err
	}
	host, _, _ := net.SplitHostPort(addr)
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := c.Auth(smtp.PlainAuth("", user, password, host)); err != nil {
		return err
	}
	return c.Mail(from)
}
