package cell

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// MailSettings is the Secret in SystemNamespace with the SMTP server the
// cell sends through (E-79), the one truth (E-82): the API writes it, the
// operator sets the identity's mail stage from it and sends warnings with it.
const MailSettings = "cell-mail"

// OwnMail is the ConfigMap in SystemNamespace that describes the cell's own
// mail server (E-84): domain, address, DKIM selector and public key, for
// the DNS records the admin sets.
const OwnMail = "cell-mail-dns"

// OwnMailDomain is the key of ConfigMap OwnMail with the mail domain of
// the company's own (E-340); without it mail is on the cell domain. The
// API writes it, the installer only its own keys.
const OwnMailDomain = "mailDomain"

// MailboxOwners records whom each mailbox of the own mail server was made
// for (E-208); only the API writes it.
const MailboxOwners = "cell-mailboxes"

// AppMailSecret is the Secret in an app's namespace with its own login on
// the cell's mail server (E-341): username (its address), password and
// passwordId, the operator's.
const AppMailSecret = "cell-smtp"

// OwnMailHost is the cell's own mail server, reachable only inside the cell.
// It takes plain SMTP: traffic between the machines is WireGuard (E-42).
const OwnMailHost = "mail.cell-system.svc.cluster.local"

// OwnMailPort is the submission port of the cell's own mail server.
const OwnMailPort = 587

// OwnMailApp is the app.kubernetes.io/name label of the own mail server's
// pods.
const OwnMailApp = "mail"

// MailRevoke is the Secret in SystemNamespace with the people whose mail
// passwords the API is revoking or could not revoke yet (E-215); the API
// writes a name there before it changes the person. Key MailRevokeNames
// holds their usernames as a JSON array. The own mail server reads it at
// every start (cmd/mailgate) and starts in recovery mode, closed to mail
// apps, unless MailClosed says otherwise. Key MailRevokeCheck is set by a
// restore of the mail server's store (E-276): the copy brings back mail
// passwords revoked since, so the API revokes them again before it lets go
// of the key, by the identity and by key MailRevokeRecord, which keeps
// which passwords were revoked.
const (
	MailRevoke       = "cell-mail-revoke"
	MailRevokeNames  = "names"
	MailRevokeCheck  = "check"
	MailRevokeRecord = "revoked"
)

// MailRevokeHeld is the usernames Secret MailRevoke holds. A key
// MailRevokeNames that is not a JSON array of names is an error: null, an
// empty value, and a null or empty name in the array included.
func MailRevokeHeld(sec *corev1.Secret) ([]string, error) {
	b, ok := sec.Data[MailRevokeNames]
	if !ok {
		return nil, nil
	}
	var names []string
	err := json.Unmarshal(b, &names)
	switch {
	case err != nil:
	case names == nil:
		err = errors.New("null, not an array")
	case slices.Contains(names, ""):
		// A null in the array decodes as "", which no mailbox has.
		err = errors.New("a null or empty name")
	}
	if err != nil {
		return nil, fmt.Errorf("secret %s/%s, key %s, needs a JSON array of names: %w", SystemNamespace, MailRevoke, MailRevokeNames, err)
	}
	return names, nil
}

// MailClosed decides from a read of Secret MailRevoke (its result and
// error) whether the own mail server starts closed to mail apps. Only a
// Secret that is gone or holds nobody and no restore's check opens it; an
// error closes it.
func MailClosed(sec *corev1.Secret, err error) (bool, error) {
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	names, err := MailRevokeHeld(sec)
	_, check := sec.Data[MailRevokeCheck]
	return err != nil || len(names) > 0 || check, err
}

// MailBackupStatus is the ConfigMap in SystemNamespace where the operator
// keeps how the upload of the mail server's copies goes (E-276).
const MailBackupStatus = "cell-mail-backup"

// MailBackupKey is the mail server's name at the backup gateway and in the
// change log, where a restore of it is a change of this "app" (E-276): no
// app can take a cell- name.
const MailBackupKey = "cell-mail"

// MailCopyName is how the mail server names a copy of its store, as a time
// layout: backup-20261205T023000Z.
const MailCopyName = "backup-20060102T150405Z"

// MailCopyTime is when the copy of that name was written; false for a name
// that is no copy's.
func MailCopyTime(name string) (time.Time, bool) {
	t, err := time.Parse(MailCopyName, name)
	return t, err == nil && t.Format(MailCopyName) == name
}

// MailBackup is how the upload of the mail server's copies goes: when
// the last one that worked started (At) and which copy it took, when the
// last one started and ended, and its error. Copies are the copies the
// backup target held after the last upload that worked, newest first.
type MailBackup struct {
	At, Tried, Done time.Time
	Copy, Error     string
	Copies          []string
}

// ReadMailBackup reads MailBackupStatus's data; a missing or garbled
// time reads as none.
func ReadMailBackup(data map[string]string) MailBackup {
	at := func(k string) time.Time {
		t, _ := time.Parse(time.RFC3339, data[k])
		return t
	}
	return MailBackup{At: at("at"), Tried: at("tried"), Done: at("done"), Copy: data["copy"], Error: data["error"],
		Copies: strings.Fields(data["copies"])}
}

// Data is the MailBackup as MailBackupStatus's data.
func (b MailBackup) Data() map[string]string {
	out := map[string]string{"copy": b.Copy, "error": b.Error, "copies": strings.Join(b.Copies, "\n")}
	for k, t := range map[string]time.Time{"at": b.At, "tried": b.Tried, "done": b.Done} {
		if !t.IsZero() {
			out[k] = t.UTC().Format(time.RFC3339)
		}
	}
	return out
}

// Mail is the SMTP server the cell sends through. TLS means implicit TLS
// (usually port 465); otherwise the connection must offer STARTTLS.
type Mail struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
	TLS      bool
}

// Own reports whether m is the cell's own mail server.
func (m Mail) Own() bool { return m.Host == OwnMailHost && m.Port == OwnMailPort && !m.TLS }

// Data is the Mail as Secret data.
func (m Mail) Data() map[string][]byte {
	return map[string][]byte{"host": []byte(m.Host), "port": []byte(strconv.Itoa(m.Port)), "username": []byte(m.Username),
		"password": []byte(m.Password), "from": []byte(m.From), "tls": []byte(strconv.FormatBool(m.TLS))}
}

// ReadMail reads MailSettings' data.
func ReadMail(data map[string][]byte) (Mail, error) {
	port, err := strconv.Atoi(string(data["port"]))
	if err != nil || string(data["host"]) == "" || string(data["from"]) == "" {
		return Mail{}, fmt.Errorf("secret %s: host, port and from are needed", MailSettings)
	}
	return Mail{Host: string(data["host"]), Port: port, Username: string(data["username"]), Password: string(data["password"]),
		From: string(data["from"]), TLS: string(data["tls"]) == "true"}, nil
}

// Dial connects with TLS (plain to the cell's own server) and logs in. The caller quits the client; the
// connection ends with ctx's deadline at the latest.
func (m Mail) Dial(ctx context.Context) (*smtp.Client, error) {
	addr := net.JoinHostPort(m.Host, strconv.Itoa(m.Port))
	tlsConfig := &tls.Config{ServerName: m.Host, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var conn net.Conn
	var err error
	if m.TLS {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsConfig}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	c, err := smtp.NewClient(conn, m.Host)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	fail := func(err error) (*smtp.Client, error) {
		_ = c.Close()
		return nil, err
	}
	// The greeting names the sender's domain: servers distrust "localhost",
	// the default.
	if _, domain, _ := strings.Cut(m.From, "@"); domain != "" {
		if err := c.Hello(domain); err != nil {
			return fail(err)
		}
	}
	if !m.TLS && !m.Own() {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return fail(errors.New("the server offers no STARTTLS; turn on TLS if it speaks TLS from the start (port 465)"))
		}
		if err := c.StartTLS(tlsConfig); err != nil {
			return fail(fmt.Errorf("STARTTLS: %w", err))
		}
	}
	if m.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", m.Username, m.Password, m.Host)); err != nil {
			return fail(fmt.Errorf("login: %w", err))
		}
	}
	return c, nil
}

// Send mails a plain text to the given addresses, all in To.
func (m Mail) Send(ctx context.Context, to []string, subject, body string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	id := make([]byte, 12)
	if _, err := rand.Read(id); err != nil {
		return err
	}
	_, domain, _ := strings.Cut(m.From, "@")
	var msg strings.Builder
	for _, h := range [][2]string{
		{"From", m.From}, {"To", strings.Join(to, ", ")}, {"Subject", mime.QEncoding.Encode("utf-8", subject)},
		{"Date", time.Now().UTC().Format(time.RFC1123Z)}, {"Message-ID", "<" + hex.EncodeToString(id) + "@" + domain + ">"},
		{"MIME-Version", "1.0"}, {"Content-Type", "text/plain; charset=utf-8"}, {"Content-Transfer-Encoding", "8bit"},
		{"Auto-Submitted", "auto-generated"},
	} {
		if strings.ContainsAny(h[1], "\r\n") {
			return fmt.Errorf("mail header %s has a line break", h[0])
		}
		fmt.Fprintf(&msg, "%s: %s\r\n", h[0], h[1])
	}
	msg.WriteString("\r\n")
	msg.WriteString(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n"))
	c, err := m.Dial(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := c.Mail(m.From); err != nil {
		return fmt.Errorf("sender %s: %w", m.From, err)
	}
	for _, a := range to {
		if err := c.Rcpt(a); err != nil {
			return fmt.Errorf("recipient %s: %w", a, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg.String())); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}
