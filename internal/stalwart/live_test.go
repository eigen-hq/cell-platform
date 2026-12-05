package stalwart

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/smtp"
	neturl "net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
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

// TestLiveAppMail gives an app a login of its own (E-341) on the server of
// TestLiveMailDomain, and relays its mail to STALWART_TEST_RELAY (host:port as the server
// reaches it, e.g. a Mailpit with MP_SMTP_AUTH_ACCEPT_ANY=1), whose API is
// at STALWART_TEST_PIT. STALWART_TEST_APPS is the apps' port, which the
// server binds after a restart that follows the first run.
func TestLiveAppMail(t *testing.T) {
	url, apps, relay, pit := os.Getenv("STALWART_TEST_URL"), os.Getenv("STALWART_TEST_APPS"), os.Getenv("STALWART_TEST_RELAY"), os.Getenv("STALWART_TEST_PIT")
	if url == "" || apps == "" || relay == "" || pit == "" {
		t.Skip("STALWART_TEST_URL, STALWART_TEST_APPS, STALWART_TEST_RELAY or STALWART_TEST_PIT is not set")
	}
	ctx := context.Background()
	c := &Client{URL: url, Password: os.Getenv("STALWART_TEST_PASSWORD"), Domain: "corp.test", Host: "mail.cell.test", HTTP: http.DefaultClient}
	host, port, _ := net.SplitHostPort(relay)
	p, _ := strconv.Atoi(port)
	c.SetRelay(&Relay{Host: host, Port: p, Username: "cell", Password: "relaypw"})
	if err := c.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", apps)
	if err != nil {
		t.Skipf("the apps' port does not answer yet: restart the server and run again (%v)", err)
	}
	_ = conn.Close()
	_ = c.RemoveApp(ctx, "wiki")
	login, err := c.AppLogin(ctx, "wiki", "")
	if err != nil || login.Address != "wiki@corp.test" || login.Secret == "" {
		t.Fatalf("login: %+v %v", login, err)
	}
	if again, err := c.AppLogin(ctx, "wiki", login.PasswordID); err != nil || again.PasswordID != login.PasswordID || again.Secret != "" {
		t.Errorf("held password changed: %+v %v", again, err)
	}
	if _, err := c.AppLogin(ctx, "jane", ""); !errors.Is(err, ErrTaken) {
		t.Errorf("a person's mailbox as an app's: %v", err)
	}
	if boxes, _ := c.List(ctx); slices.ContainsFunc(boxes, func(m Mailbox) bool { return m.Name == "wiki" }) {
		t.Error("the app's account is listed as a mailbox")
	}
	s, err := smtp.Dial(apps)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Hello("app.test"); err != nil {
		t.Fatal(err)
	}
	if _, mechs := s.Extension("AUTH"); strings.Contains(mechs, "PLAIN") || !strings.Contains(mechs, "LOGIN") {
		t.Errorf("mechanisms %q, want LOGIN only", mechs)
	}
	if err := s.Mail("wiki@corp.test"); err == nil {
		t.Fatal("mail without a login taken")
	}
	if err := s.Auth(loginAuth{"wiki@corp.test", login.Secret}); err != nil {
		t.Fatal(err)
	}
	if err := s.Mail("jane@corp.test"); err == nil {
		t.Fatal("another sender taken")
	}
	_ = s.Reset()
	subject := "app mail " + strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := s.Mail("wiki@corp.test"); err != nil {
		t.Fatal(err)
	}
	if err := s.Rcpt("someone@outside.test"); err != nil {
		t.Fatal(err)
	}
	wc, err := s.Data()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = wc.Write([]byte("From: wiki@corp.test\r\nTo: someone@outside.test\r\nSubject: " + subject + "\r\n\r\nhello\r\n"))
	if err := wc.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		resp, err := http.Get(pit + "/api/v1/search?query=" + neturl.QueryEscape(subject))
		if err == nil {
			var r struct {
				MessagesCount int `json:"messages_count"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&r)
			_ = resp.Body.Close()
			if r.MessagesCount == 1 {
				break
			}
		}
		if i == 30 {
			t.Fatal("the app's mail did not reach the relay")
		}
		time.Sleep(time.Second)
	}
	// The From: header people see is bound to the address too.
	if err := s.Mail("wiki@corp.test"); err != nil {
		t.Fatal(err)
	}
	if err := s.Rcpt("someone@outside.test"); err != nil {
		t.Fatal(err)
	}
	if wc, err = s.Data(); err != nil {
		t.Fatal(err)
	}
	_, _ = wc.Write([]byte("From: jane@corp.test\r\nTo: someone@outside.test\r\nSubject: as jane\r\n\r\nhello\r\n"))
	if err := wc.Close(); err == nil {
		t.Error("an app's mail from another address in From: taken")
	}
	// One address only: a list in From: would pass with the app's among them.
	if err := sendAs(s, "wiki@corp.test", "wiki@corp.test, jane@corp.test"); err == nil {
		t.Error("an app's mail from two addresses in From: taken")
	}
	// The public submission port binds the From: header too, for any login.
	if smtpAddr := os.Getenv("STALWART_TEST_SMTP"); smtpAddr != "" {
		conn, err := tls.Dial("tcp", smtpAddr, &tls.Config{InsecureSkipVerify: true}) // the test server's own certificate
		if err != nil {
			t.Fatal(err)
		}
		host, _, _ := net.SplitHostPort(smtpAddr)
		p, err := smtp.NewClient(conn, host)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()
		if err := p.Auth(smtp.PlainAuth("", "wiki@corp.test", login.Secret, host)); err != nil {
			t.Fatal(err)
		}
		if err := sendAs(p, "wiki@corp.test", "jane@corp.test"); err == nil {
			t.Error("mail from another address in From: taken on the public port")
		}
		if err := sendAs(p, "wiki@corp.test", "Wiki <wiki@corp.test>"); err != nil {
			t.Errorf("mail from the login's own address refused on the public port: %v", err)
		}
	}
	if err := c.RemoveApp(ctx, "wiki"); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveApp(ctx, "jane"); err != nil {
		t.Errorf("removing an app named like a person: %v", err)
	}
	if boxes, _ := c.List(ctx); !slices.ContainsFunc(boxes, func(m Mailbox) bool { return m.Name == "jane" }) {
		t.Error("removing an app named like a person took the person's mailbox")
	}
	if err := login2(apps, "wiki@corp.test", login.Secret); err == nil {
		t.Error("the removed app still logs in")
	}
}

// sendAs sends a message with the envelope sender from and the From:
// header header, and says whether the server took it.
func sendAs(s *smtp.Client, from, header string) error {
	_ = s.Reset()
	if err := s.Mail(from); err != nil {
		return err
	}
	if err := s.Rcpt("someone@outside.test"); err != nil {
		return err
	}
	wc, err := s.Data()
	if err != nil {
		return err
	}
	_, _ = wc.Write([]byte("From: " + header + "\r\nTo: someone@outside.test\r\nSubject: from test\r\n\r\nhello\r\n"))
	return wc.Close()
}

// loginAuth is AUTH LOGIN, which net/smtp lacks.
type loginAuth struct{ user, password string }

func (a loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) { return "LOGIN", nil, nil }
func (a loginAuth) Next(from []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	if strings.Contains(strings.ToLower(string(from)), "user") {
		return []byte(a.user), nil
	}
	return []byte(a.password), nil
}

func login2(addr, user, password string) error {
	s, err := smtp.Dial(addr)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	return s.Auth(loginAuth{user, password})
}
