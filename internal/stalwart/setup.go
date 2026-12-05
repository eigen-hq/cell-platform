package stalwart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Files in the mail server's pod (deploy/base/mail.yaml).
const (
	dkimKey  = "/etc/stalwart-dkim/key"
	tlsCert  = "/etc/stalwart-tls/tls.crt"
	tlsKey   = "/etc/stalwart-tls/tls.key"
	selector = "mail"
)

// Internal is the listener the cell's own services send through: port 587,
// plain, no login, reachable only from cell-system (E-84, E-120).
const Internal = "internal"

// ErrNoCertificate: Secret mail-tls is not there yet, so mail clients see
// the server's own certificate. Setup tries again on its next pass.
var ErrNoCertificate = errors.New("no certificate yet")

// rules are the server's expressions for mail through Internal: it may
// relay without a login, is signed with DKIM and skips the spam filter.
// Mail clients may log in on every port once TLS is on, port 25 too, as
// most hosts allow: Apple Mail picks 25 first and sends without a login
// where 25 offers none (E-150). A ban for failed logins ends after an hour
// instead of never: one phone with an old password would otherwise lock a
// whole office behind one address out for good (E-250). Whoever logs in
// sends only from that address, in the From header too (E-341). Each night at
// 02:30 the server writes a consistent copy of its store to backup/ of its
// volume, which the operator puts into the backup target (E-276). The rest
// keeps Stalwart's defaults.
var rules = []struct {
	typ, prop string
	value     string
}{
	{"MtaStageAuth", "saslMechanisms", `{"match":{"0":{"if":"listener == 'apps'","then":"[login]"},"1":{"if":"is_tls","then":"[plain, login, oauthbearer, xoauth2]"}},"else":"false"}`},
	{"MtaStageAuth", "require", `{"match":{"0":{"if":"listener == 'internal'","then":"false"}},"else":"local_port != 25"}`},
	{"MtaStageRcpt", "allowRelaying", `{"match":{"0":{"if":"listener == 'internal'","then":"true"}},"else":"!is_empty(authenticated_as)"}`},
	{"MtaStageData", "dkimSignDomain", `{"match":{"0":{"if":"is_local_domain(sender_domain) && (!is_empty(authenticated_as) || listener == 'internal')","then":"sender_domain"}},"else":"false"}`},
	{"MtaStageData", "script", `{"match":{"0":{"if":"!is_empty(authenticated_as)","then":"'` + fromScript + `'"}},"else":"false"}`},
	{"MtaStageData", "enableSpamFilter", `{"match":{"0":{"if":"listener == 'internal'","then":"false"}},"else":"is_empty(authenticated_as)"}`},
	{"Security", "authBanPeriod", `3600000`},
	{"DataRetention", "backupTarget", `{"@type":"FileSystem","path":"/var/lib/stalwart/backup"}`},
	{"DataRetention", "backupSchedule", `{"@type":"Daily","hour":2,"minute":30}`},
}

// Setup brings the server to the cell's settings, creating or changing only
// what differs: the domain, its host name, DKIM with the installer's key,
// the internal and the apps' listener, the rules, the relay for apps'
// mail and the certificate, and reloads the
// settings until a reload after the last change worked. A new listener
// binds when the server starts next (the pod's liveness probe). It returns
// ErrNoCertificate, after all else is done, while the certificate is
// missing.
func (c *Client) Setup(ctx context.Context) error {
	c.setup.Lock()
	defer c.setup.Unlock()
	name := c.domain()
	ds, err := c.domains(ctx)
	if err != nil {
		return err
	}
	domain := ds.id(name)
	switch {
	case domain != "":
	case len(ds) == 1:
		// The cell moved to another domain (E-151), or the admin chose a
		// mail domain of the company's own (E-340): the one mail domain
		// takes the new name, and the mailboxes on it follow.
		domain = ds[0].ID
		if _, err := c.set(ctx, "Domain", map[string]any{"update": map[string]any{domain: map[string]any{"name": name}}}); err != nil {
			return err
		}
		c.settled = false
	default:
		manual := map[string]any{"@type": "Manual"}
		if domain, err = c.create(ctx, "Domain", map[string]any{"name": name,
			"certificateManagement": manual, "dkimManagement": manual, "dnsManagement": manual}); err != nil {
			return err
		}
		c.settled = false
	}

	var dkims []struct {
		DomainID, Selector string
	}
	if err := c.list(ctx, "DkimSignature", map[string]any{"properties": []string{"domainId", "selector"}}, &dkims); err != nil {
		return err
	}
	if !slices.ContainsFunc(dkims, func(d struct{ DomainID, Selector string }) bool {
		return d.DomainID == domain && d.Selector == selector
	}) {
		if _, err := c.create(ctx, "DkimSignature", map[string]any{"@type": "Dkim1RsaSha256", "domainId": domain, "selector": selector,
			"privateKey": map[string]any{"@type": "File", "filePath": dkimKey}}); err != nil {
			return err
		}
		c.settled = false
	}

	var listeners []struct{ Name string }
	if err := c.list(ctx, "NetworkListener", map[string]any{"properties": []string{"name"}}, &listeners); err != nil {
		return err
	}
	for _, l := range []struct{ name, bind string }{{Internal, "[::]:587"}, {Apps, fmt.Sprintf("[::]:%d", AppsPort)}} {
		if slices.ContainsFunc(listeners, func(x struct{ Name string }) bool { return x.Name == l.name }) {
			continue
		}
		if _, err := c.create(ctx, "NetworkListener", map[string]any{"name": l.name, "protocol": "smtp",
			"bind": map[string]bool{l.bind: true}, "useTls": false}); err != nil {
			return err
		}
		c.settled = false
	}

	for _, r := range rules {
		var cur map[string]any
		if err := c.singleton(ctx, r.typ, []string{r.prop}, &cur); err != nil {
			return err
		}
		var want any
		if err := json.Unmarshal([]byte(r.value), &want); err != nil {
			return err
		}
		if !reflect.DeepEqual(cur[r.prop], want) {
			if err := c.update(ctx, r.typ, map[string]any{r.prop: want}); err != nil {
				return err
			}
			c.settled = false
		}
	}

	if err := c.ensureRelay(ctx); err != nil {
		return err
	}
	if err := c.ensureFrom(ctx); err != nil {
		return err
	}

	cert, certErr := c.certificate(ctx)
	if certErr != nil && !errors.Is(certErr, ErrNoCertificate) {
		return certErr
	}
	var sys struct {
		DefaultHostname      string  `json:"defaultHostname"`
		DefaultDomainID      string  `json:"defaultDomainId"`
		DefaultCertificateID *string `json:"defaultCertificateId"`
	}
	if err := c.singleton(ctx, "SystemSettings", []string{"defaultHostname", "defaultDomainId", "defaultCertificateId"}, &sys); err != nil {
		return err
	}
	patch := map[string]any{}
	if host := c.host(); sys.DefaultHostname != host {
		patch["defaultHostname"] = host
	}
	if sys.DefaultDomainID != domain {
		patch["defaultDomainId"] = domain
	}
	if cert != "" && (sys.DefaultCertificateID == nil || *sys.DefaultCertificateID != cert) {
		patch["defaultCertificateId"] = cert
	}
	if len(patch) > 0 {
		if err := c.update(ctx, "SystemSettings", patch); err != nil {
			return err
		}
		c.settled = false
	}
	if !c.settled {
		if err := c.action(ctx, "ReloadSettings"); err != nil {
			return err
		}
		c.settled = true
	}
	// cert-manager renews the files in place.
	if cert != "" {
		if err := c.action(ctx, "ReloadTlsCertificates"); err != nil {
			return err
		}
	}
	return certErr
}

// certificate is the id of the server's certificate from Secret mail-tls,
// made once the Secret's files are there.
func (c *Client) certificate(ctx context.Context) (string, error) {
	var certs []struct {
		ID          string `json:"id"`
		Certificate struct {
			FilePath string `json:"filePath"`
		} `json:"certificate"`
	}
	if err := c.list(ctx, "Certificate", map[string]any{"properties": []string{"certificate"}}, &certs); err != nil {
		return "", err
	}
	for _, x := range certs {
		if x.Certificate.FilePath == tlsCert {
			return x.ID, nil
		}
	}
	id, err := c.create(ctx, "Certificate", map[string]any{
		"certificate": map[string]any{"@type": "File", "filePath": tlsCert},
		"privateKey":  map[string]any{"@type": "File", "filePath": tlsKey},
	})
	// The server checks the files when it takes the certificate.
	if err != nil && strings.Contains(err.Error(), "No such file") {
		return "", fmt.Errorf("%w: %v", ErrNoCertificate, err)
	}
	return id, err
}
