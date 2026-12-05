package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/mail"
	"net/netip"
	"net/smtp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/mailcheck"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
)

// System mail and invites (E-79): the cell sends through an SMTP server the
// admin sets, checked before it is taken.

// inviteValid is how long an invite link works.
const inviteValid = 7 * 24 * time.Hour

type mailView struct {
	Configured bool   `json:"configured"`
	Host       string `json:"host,omitempty"`
	Port       int    `json:"port,omitempty"`
	Username   string `json:"username,omitempty"`
	From       string `json:"from,omitempty"`
	TLS        bool   `json:"tls"`
	// Own: the cell sends through its own mail server (E-84).
	Own       bool           `json:"own"`
	OwnServer *ownServerView `json:"ownServer,omitempty"`
}

// ownServerView is the cell's own mail server: its sender, its mail domain
// and its name, and the DNS records it needs, each looked up now.
type ownServerView struct {
	From string `json:"from"`
	// Domain is the mail domain: the cell domain or the company's own
	// (E-340). Host, the server's name, stays on the cell domain.
	Domain     string      `json:"domain"`
	CellDomain string      `json:"cellDomain"`
	Host       string      `json:"host"`
	Records    []dnsRecord `json:"records"`
	// Proven: DNS answers with the DKIM key under the mail domain, which
	// shows the domain is the company's and lets receivers trust its mail.
	Proven bool `json:"proven"`
	// Health is the operator's daily check of the server (E-342), once it
	// checked this mail domain and address.
	Health *mailHealthView `json:"health,omitempty"`
	// Taken and Missing, before a switch: people whose address is on the
	// domain but whose mail the cell would put into another person's
	// mailbox, or bounce for want of one (strayMail).
	Taken   []string `json:"taken,omitempty"`
	Missing []string `json:"missing,omitempty"`
}

type dnsRecord = mailcheck.Record

// Resolver looks up the own mail server's DNS records and its receivers'
// mail servers; *net.Resolver.
type Resolver = mailcheck.Resolver

func (s *Server) resolver() Resolver {
	if s.DNS == nil {
		return net.DefaultResolver
	}
	return s.DNS
}

// mailHealthView is what the daily check found beyond the records, which
// GET /v0/mail looks up live.
type mailHealthView struct {
	Checked    time.Time           `json:"checked"`
	Blocklists []mailcheck.Listing `json:"blocklists"`
	Policy     mailcheck.Policy    `json:"policy"`
	// Certificate is when the certificate mail apps see ends.
	Certificate *time.Time `json:"certificate,omitempty"`
}

// mailHealth is the operator's last daily check of o, nil before one.
func (s *Server) mailHealth(ctx context.Context, o *ownMail) (*mailHealthView, error) {
	var cm corev1.ConfigMap
	err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: mailcheck.ReportConfigMap}, &cm)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r mailcheck.Report
	if err := json.Unmarshal([]byte(cm.Data[mailcheck.ReportKey]), &r); err != nil {
		return nil, fmt.Errorf("configmap %s: %w", mailcheck.ReportConfigMap, err)
	}
	if r.Domain != o.domain || r.Address != o.address {
		return nil, nil
	}
	v := &mailHealthView{Checked: r.Checked, Blocklists: r.Blocklists, Policy: r.Policy}
	if v.Blocklists == nil {
		v.Blocklists = []mailcheck.Listing{}
	}
	if !r.Certificate.IsZero() {
		v.Certificate = &r.Certificate
	}
	return v, nil
}

// ownMail is the cell's own mail server from ConfigMap cell.OwnMail, nil
// on a cell without one. domain is the mail domain: the admin's own
// (key cell.OwnMailDomain, E-340), else the cell domain.
type ownMail struct{ domain, cellDomain, address, selector, dkim string }

func (s *Server) ownMail(ctx context.Context) (*ownMail, error) {
	var cm corev1.ConfigMap
	err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.OwnMail}, &cm)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o := &ownMail{cm.Data[cell.OwnMailDomain], cm.Data["domain"], cm.Data["address"], cm.Data["selector"], cm.Data["dkim"]}
	if o.domain == "" {
		o.domain = o.cellDomain
	}
	ip, err := netip.ParseAddr(o.address)
	if o.cellDomain == "" || err != nil || o.selector == "" || o.dkim == "" {
		return nil, fmt.Errorf("configmap %s: domain, address, selector and dkim are needed", cell.OwnMail)
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return nil, fmt.Errorf("configmap %s: %s is no public address; receivers would never match it", cell.OwnMail, o.address)
	}
	return o, nil
}

func (o *ownMail) from() string { return "cell@" + o.domain }

// host is the server's name, on the cell domain whatever the mail domain:
// its certificate, A and PTR name it.
func (o *ownMail) host() string { return "mail." + o.cellDomain }

// on is the server with d as its mail domain.
func (o *ownMail) on(d string) *ownMail {
	p := *o
	p.domain = d
	return &p
}

func (o *ownMail) view(ctx context.Context, dns Resolver) *ownServerView {
	rs := o.records(ctx, dns)
	return &ownServerView{From: o.from(), Domain: o.domain, CellDomain: o.cellDomain, Host: o.host(), Records: rs,
		Proven: slices.ContainsFunc(rs, func(r dnsRecord) bool { return r.Name == o.selector+"._domainkey."+o.domain && r.Set })}
}

// server is the own server as DNS should name it.
func (o *ownMail) server() mailcheck.Server {
	return mailcheck.Server{Domain: o.domain, Host: o.host(), Address: o.address, Selector: o.selector, DKIM: o.dkim}
}

// records are the DNS records the own server needs, each looked up now.
func (o *ownMail) records(ctx context.Context, dns Resolver) []dnsRecord {
	return mailcheck.Records(ctx, dns, o.server())
}

func (s *Server) mailView(ctx context.Context, m *keycloak.Mail) (mailView, error) {
	v := mailView{}
	if m != nil {
		v = mailView{Configured: true, Host: m.Host, Port: m.Port, Username: m.Username, From: m.From, TLS: m.TLS, Own: m.Own()}
	}
	o, err := s.ownMail(ctx)
	if err != nil || o == nil {
		return v, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	v.OwnServer = o.view(ctx, s.resolver())
	v.OwnServer.Health, err = s.mailHealth(ctx, o)
	return v, err
}

// mailDomainName is a domain mail can be on: a host name with a dot, no
// address, lowercase.
func mailDomainName(raw string) (string, error) {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	if !strings.Contains(d, ".") || !validHost(d) || net.ParseIP(d) != nil || strings.HasPrefix(d, ".") || strings.Contains(d, "..") {
		return "", errorf(http.StatusBadRequest, "domain: a domain such as example.com")
	}
	return d, nil
}

// getMailDomain shows the DNS records the own server would need with the
// mail domain ?name=, each looked up now, before an admin switches to it.
func (s *Server) getMailDomain(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	o, err := s.ownMail(r.Context())
	if err != nil {
		return err
	}
	if o == nil {
		return errorf(http.StatusConflict, "the cell has no own mail server")
	}
	d, err := mailDomainName(r.URL.Query().Get("name"))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	v := o.on(d).view(ctx, s.resolver())
	if s.Mailboxes != nil && d != o.domain {
		if v.Taken, v.Missing, err = s.strayMail(r.Context(), d); err != nil {
			return err
		}
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

// strayMail is who of the people with an address on domain d would lose
// the mail the cell sends them once it takes d's mail itself (E-340):
// taken, an address whose mailbox is another person's, where the cell
// would put their mail, invites aside (inviteUser); missing, an address
// without a mailbox here, whose mail would bounce.
func (s *Server) strayMail(ctx context.Context, d string) (taken, missing []string, err error) {
	users, err := s.Identity.ListUsers(ctx)
	if err != nil {
		return nil, nil, identityError(err)
	}
	boxes, err := s.Mailboxes.List(ctx)
	if err != nil {
		return nil, nil, mailboxError(err)
	}
	owners, err := s.mailboxOwners(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, u := range users {
		l, dom, ok := strings.Cut(u.Email, "@")
		if !ok || u.Machine || !strings.EqualFold(dom, d) {
			continue
		}
		i := slices.IndexFunc(boxes, func(m stalwart.Mailbox) bool { return m.Name == strings.ToLower(l) })
		if i < 0 {
			missing = append(missing, u.Email)
			continue
		}
		if o, ok := owner(users, owners, boxes[i]); !ok || o.Username != u.Username {
			taken = append(taken, u.Email+" of "+u.Username)
		}
	}
	return taken, missing, nil
}

// setMailDomain moves the own server's mailboxes, the logins of their mail
// apps and the cell's sender to a domain of the company's own, or back to
// the cell domain (E-340). A domain of its own needs its DKIM record first:
// it shows the domain is the company's, and without it receivers would
// file the cell's mail as spam.
func (s *Server) setMailDomain(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req struct {
		Domain string `json:"domain"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	ctx := r.Context()
	o, err := s.ownMail(ctx)
	if err != nil {
		return err
	}
	if o == nil || s.Mailboxes == nil {
		return errorf(http.StatusConflict, "the cell has no own mail server")
	}
	d := o.cellDomain
	if req.Domain != "" {
		if d, err = mailDomainName(req.Domain); err != nil {
			return err
		}
	}
	if d != o.cellDomain {
		lookup, cancel := context.WithTimeout(ctx, 10*time.Second)
		v := o.on(d).view(lookup, s.resolver())
		cancel()
		if !v.Proven {
			return errorf(http.StatusConflict, "add the TXT record %s._domainkey.%s first: it shows %s is yours and lets receivers trust its mail", o.selector, d, d)
		}
	}
	// Invites check addresses against the mail domain under this lock.
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	if d != o.domain {
		taken, _, err := s.strayMail(ctx, d)
		if err != nil {
			return err
		}
		if len(taken) > 0 {
			return errorf(http.StatusConflict, "the cell would put the mail to %s into another person's mailbox: give them another address or their own mailbox first", strings.Join(taken, ", "))
		}
	}
	var val any = d
	if d == o.cellDomain {
		val = nil
	}
	patch, err := json.Marshal(map[string]any{"data": map[string]any{cell.OwnMailDomain: val}})
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.OwnMail}}
	if err := s.Kube.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return err
	}
	// The cell's own mail goes out from the new domain too.
	var sec corev1.Secret
	err = s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailSettings}, &sec)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	if err == nil && string(sec.Data["host"]) == cell.OwnMailHost {
		from, err := json.Marshal(map[string]any{"data": map[string][]byte{"from": []byte(o.on(d).from())}})
		if err != nil {
			return err
		}
		if err := s.Kube.Patch(ctx, &sec, client.RawPatch(types.MergePatchType, from)); err != nil {
			return err
		}
	}
	s.Mailboxes.SetDomain(d)
	if err := s.Mailboxes.Setup(ctx); err != nil {
		return errorf(http.StatusBadGateway, "the mail domain is %s now; the mail server takes it on its next pass within 10 minutes: %v", d, err)
	}
	return s.getMail(w, r, nil)
}

// SyncMailDomain gives the mail server the mail domain ConfigMap
// cell.OwnMail names, and the relay for apps' mail: the admin's outside
// server while the cell sends its own mail through it (E-341). It runs
// before each setup pass of the server.
func (s *Server) SyncMailDomain(ctx context.Context) error {
	o, err := s.ownMail(ctx)
	if err != nil || o == nil || s.Mailboxes == nil {
		return err
	}
	s.Mailboxes.SetDomain(o.domain)
	var sec corev1.Secret
	err = s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailSettings}, &sec)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	var relay *stalwart.Relay
	if err == nil {
		m, err := cell.ReadMail(sec.Data)
		if err != nil {
			return err
		}
		if m.Host != cell.OwnMailHost {
			relay = &stalwart.Relay{Host: m.Host, Port: m.Port, Username: m.Username, Password: m.Password, TLS: m.TLS}
		}
	}
	s.Mailboxes.SetRelay(relay)
	return nil
}

func (s *Server) getMail(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	m, err := s.Identity.GetMail(r.Context())
	if err != nil {
		return identityError(err)
	}
	v, err := s.mailView(r.Context(), m)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

// getRevoking names the people whose mail passwords wait to be revoked
// (E-215), apart from the mail settings: a relay the identity provider
// cannot answer for hides no one, and a list it cannot read hides no
// settings. The own mail server starts closed to mail apps while they wait;
// one that already runs may still take the passwords.
func (s *Server) getRevoking(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	ctx, cancel := context.WithTimeout(r.Context(), heldFor)
	defer cancel()
	_, names, err := s.heldMail(ctx)
	if err != nil {
		return errorf(http.StatusBadGateway, "whose mail passwords wait to be revoked is unknown: %v", err)
	}
	writeJSON(w, http.StatusOK, map[string][]string{"revoking": append([]string{}, names...)})
	return nil
}

type mailRequest struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	From     string `json:"from"`
	TLS      bool   `json:"tls"`
	Own      bool   `json:"own"`
}

// check checks what it can without the cell, and fills in the port.
func (req *mailRequest) check() error {
	if req.Own {
		if req.Host != "" || req.Port != 0 || req.Username != "" || req.Password != "" || req.From != "" || req.TLS {
			return errorf(http.StatusBadRequest, "own: the cell's own mail server takes no host, port, login, sender or tls")
		}
		return nil
	}
	if req.Host == cell.OwnMailHost {
		return errorf(http.StatusBadRequest, "host: the cell's own mail server is set with own")
	}
	if req.Port == 0 {
		req.Port = 587
		if req.TLS {
			req.Port = 465
		}
	}
	if req.Host == "" || net.ParseIP(req.Host) == nil && !validHost(req.Host) {
		return errorf(http.StatusBadRequest, "host: a host name or IP address")
	}
	if req.Port < 1 || req.Port > 65535 {
		return errorf(http.StatusBadRequest, "port: 1 to 65535")
	}
	if a, err := mail.ParseAddress(req.From); err != nil || a.Address != req.From {
		return errorf(http.StatusBadRequest, "from: a plain address such as cell@example.com")
	}
	return nil
}

func (s *Server) setMail(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req mailRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if err := req.check(); err != nil {
		return err
	}
	if req.Own {
		return s.setOwnMail(w, r)
	}
	// Secret cell-mail is the one truth (E-82): the operator sets the
	// identity's mail stage from it, which sends invites, and mails warnings
	// with it. The last admin to save wins in both.
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailSettings}}
	// An empty password keeps the one set before for the same server and
	// login; it never goes to another server.
	if req.Username != "" && req.Password == "" {
		if err := s.Kube.Get(r.Context(), client.ObjectKeyFromObject(secret), secret); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if string(secret.Data["host"]) == req.Host && string(secret.Data["username"]) == req.Username {
			req.Password = string(secret.Data["password"])
		}
	}
	if (req.Username == "") != (req.Password == "") {
		return errorf(http.StatusBadRequest, "password: the login's password, needed again for a new server or login")
	}
	m := keycloak.Mail{Host: req.Host, Port: req.Port, Username: req.Username, Password: req.Password, From: req.From, TLS: req.TLS}
	check := s.CheckMail
	if check == nil {
		check = checkSMTP
	}
	if err := check(r.Context(), m); err != nil {
		return errorf(http.StatusBadRequest, "mail server check failed: %v", err)
	}
	return s.saveMail(w, r, m)
}

// relayNow gives the own mail server the new way out for apps' mail at
// once; the setup pass does it within 10 minutes otherwise.
func (s *Server) relayNow(ctx context.Context) {
	if s.Mailboxes == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := s.SyncMailDomain(ctx); err != nil {
		s.log().Info("apps' mail relay not set", "error", err)
		return
	}
	if err := s.Mailboxes.Setup(ctx); err != nil {
		s.log().Info("apps' mail relay not set", "error", err)
	}
}

// setOwnMail sends through the cell's own mail server (E-84), once it
// takes the sender and the cell reaches the mail servers of its people on
// port 25: without that its mail would only wait in its queue.
func (s *Server) setOwnMail(w http.ResponseWriter, r *http.Request) error {
	o, err := s.ownMail(r.Context())
	if err != nil {
		return err
	}
	if o == nil {
		return errorf(http.StatusBadRequest, "this cell has no mail server of its own")
	}
	m := keycloak.Mail{Host: cell.OwnMailHost, Port: cell.OwnMailPort, From: o.from()}
	check := s.CheckMail
	if check == nil {
		check = checkSMTP
	}
	if err := check(r.Context(), m); err != nil {
		return errorf(http.StatusBadRequest, "the cell's mail server check failed: %v", err)
	}
	users, err := s.Identity.ListUsers(r.Context())
	if err != nil {
		return identityError(err)
	}
	// The cell's own domain is the server being switched on, which says
	// nothing about reaching others (E-274).
	// With a mail domain of its own, the cell domain's MX still names
	// this server (E-340).
	own := []string{strings.ToLower(o.domain), strings.ToLower(o.cellDomain)}
	var domains []string
	for _, u := range users {
		if _, d, ok := strings.Cut(u.Email, "@"); ok && !slices.Contains(own, strings.ToLower(d)) && !slices.Contains(domains, strings.ToLower(d)) {
			domains = append(domains, strings.ToLower(d))
		}
	}
	needAddress := "give a person a real mail address outside " + o.domain + " first: the check tries to reach the mail server of a person's address on port 25"
	if len(domains) == 0 {
		return errorf(http.StatusBadRequest, "%s", needAddress)
	}
	reach := s.CheckDelivery
	if reach == nil {
		reach = func(ctx context.Context, domains []string) error {
			return checkDelivery(ctx, s.resolver(), (&net.Dialer{}).DialContext, domains)
		}
	}
	if err := reach(r.Context(), domains); errors.Is(err, errNoMailServer) {
		return errorf(http.StatusBadRequest, "%v; %s", err, needAddress)
	} else if err != nil {
		return errorf(http.StatusBadRequest, "the cell cannot deliver mail: %v", err)
	}
	return s.saveMail(w, r, m)
}

// errNoMailServer: none of the domains has a mail server to try.
var errNoMailServer = errors.New("no mail server takes mail")

// checkDelivery connects to port 25 of the domains' mail servers, in their
// order, and reads a greeting; it sends nothing. A domain without MX
// records takes mail at its own address (RFC 5321 5.1); a null MX none.
func checkDelivery(ctx context.Context, dns Resolver, dial func(ctx context.Context, network, addr string) (net.Conn, error), domains []string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var tried []string
	for _, d := range domains {
		var hosts []string
		mxs, err := dns.LookupMX(ctx, d)
		var dnsErr *net.DNSError
		switch {
		case err == nil:
			for _, mx := range mxs {
				if h := strings.TrimSuffix(mx.Host, "."); h != "" {
					hosts = append(hosts, h)
				}
			}
		case errors.As(err, &dnsErr) && dnsErr.IsNotFound:
			hosts = []string{d}
		}
		for _, host := range hosts {
			tried = append(tried, host)
			if greets(ctx, dial, host) {
				return nil
			}
		}
	}
	if len(tried) == 0 {
		return fmt.Errorf("%w for %s", errNoMailServer, strings.Join(domains, ", "))
	}
	return fmt.Errorf("port 25 of %s is not reachable from the cell; many hosting providers block it until asked", strings.Join(tried, ", "))
}

// greets reports whether host answers on port 25 with an SMTP greeting.
func greets(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), host string) bool {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	conn, err := dial(ctx, "tcp", net.JoinHostPort(host, "25"))
	if err != nil {
		return false
	}
	deadline, _ := ctx.Deadline()
	if conn.SetDeadline(deadline) != nil {
		_ = conn.Close()
		return false
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return false
	}
	_ = c.Close()
	return true
}

// saveMail writes Secret cell-mail and answers with the settings.
func (s *Server) saveMail(w http.ResponseWriter, r *http.Request, m keycloak.Mail) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailSettings}}
	patch, err := json.Marshal(map[string]any{"data": m.Data()})
	if err != nil {
		return err
	}
	err = s.Kube.Patch(r.Context(), secret, client.RawPatch(types.MergePatchType, patch))
	if apierrors.IsNotFound(err) {
		secret.Type, secret.Data = corev1.SecretTypeOpaque, m.Data()
		err = s.Kube.Create(r.Context(), secret)
		if apierrors.IsAlreadyExists(err) {
			err = s.Kube.Patch(r.Context(), secret, client.RawPatch(types.MergePatchType, patch))
		}
	}
	if err != nil {
		return err
	}
	s.relayNow(r.Context())
	v, err := s.mailView(r.Context(), &m)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func validHost(h string) bool {
	if len(h) > 253 {
		return false
	}
	for _, c := range h {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// checkSMTP connects with TLS, logs in and has the sender accepted; it
// sends nothing.
func checkSMTP(ctx context.Context, m keycloak.Mail) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c, err := m.Dial(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := c.Mail(m.From); err != nil {
		return fmt.Errorf("sender %s: %w", m.From, err)
	}
	return c.Quit()
}

type inviteView struct {
	Mailed   bool       `json:"mailed"`
	Link     string     `json:"link,omitempty"`
	Password string     `json:"password,omitempty"`
	Expires  *time.Time `json:"expires,omitempty"`
}

// inviteUser mails an invite link or returns a one-time password. Both are
// credentials, so they are never logged.
func (s *Server) inviteUser(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	name := r.PathValue("name")
	// The own mail server puts an invite to an address on its domain into
	// that mailbox: another person's would let them set this one's password.
	// The lock keeps the address as checked until the invite is out.
	o, err := s.ownMail(r.Context())
	if err != nil {
		return err
	}
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	if o != nil {
		users, err := s.Identity.ListUsers(r.Context())
		if err != nil {
			return identityError(err)
		}
		i := slices.IndexFunc(users, func(u keycloak.User) bool { return u.Username == name })
		if i < 0 {
			return errorf(http.StatusNotFound, "no person %q", name)
		}
		// Mail servers take local parts in any case; usernames are exact.
		e := users[i].Email
		if l, d, _ := strings.Cut(e, "@"); strings.EqualFold(d, o.domain) {
			if !mailboxName.MatchString(name) || strings.ToLower(l) != name {
				return errorf(http.StatusConflict, "%s is another mailbox on this cell; give %s their own address or one elsewhere", e, name)
			}
			if s.Mailboxes == nil {
				return errorf(http.StatusConflict, "the API cannot check whose mailbox %s is; give %s an address elsewhere", e, name)
			}
			list, err := s.Mailboxes.List(r.Context())
			if err != nil {
				return mailboxError(err)
			}
			if j := slices.IndexFunc(list, func(m stalwart.Mailbox) bool { return m.Name == name }); j >= 0 {
				owners, err := s.mailboxOwners(r.Context())
				if err != nil {
					return err
				}
				if _, ok := owner(users[i:i+1], owners, list[j]); !ok {
					return errorf(http.StatusConflict, "%s holds the mail of an earlier person of that name; remove the mailbox first", e)
				}
			}
		}
	}
	inv, err := s.Identity.InviteUser(r.Context(), name, inviteValid)
	if err != nil {
		return identityError(err)
	}
	v := inviteView{Mailed: inv.Mailed, Link: inv.Link, Password: inv.Password}
	if !inv.Expires.IsZero() {
		e := inv.Expires.UTC()
		v.Expires = &e
	}
	writeJSON(w, http.StatusCreated, v)
	return nil
}
