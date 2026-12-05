package stalwart

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// Apps is the listener apps send through (E-341): port AppsPort inside the
// cell, plain like Internal (traffic between machines is WireGuard), but
// only after the login of the app's own, which may send only as the app's
// address. It offers AUTH LOGIN only: Go's PLAIN client, which Forgejo
// uses, refuses to send a password without TLS.
const (
	Apps     = "apps"
	AppsPort = 2525
)

// appMarker is the externalId of an app's account; people's accounts have
// none.
const appMarker = "cell-app:"

// Login is an app's own login on the mail server. Secret is set only when
// the password is new.
type Login struct {
	Address    string
	PasswordID string
	Secret     string
}

// Reserved are the names the server or the cell needs for itself: cell@
// sends the cell's mail, postmaster@ and abuse@ are for other mail servers
// (RFC 5321, RFC 2142) and reach the admins (E-273). admin@,
// administrator@, hostmaster@, postmaster@ and webmaster@ are kept so no
// person or app but the admins receives CA domain-validation mail
// (CA/Browser Forum BR 3.2.2.4.4).
var Reserved = []string{"abuse", "admin", "administrator", "cell", "hostmaster", "mailer-daemon", "noreply", "postmaster", "root", "webmaster"}

// ErrTaken: the name is a person's mailbox, a list or kept for the server.
var ErrTaken = errors.New("the address is a person's mailbox or kept for the mail server")

// AppLogin makes sure app has an account of its own on the mail domain and
// a password; have is the password the app holds. While the account has
// it, nothing changes; else the account's passwords are revoked and a new
// one is made, which only this answer holds.
func (c *Client) AppLogin(ctx context.Context, app, have string) (Login, error) {
	if slices.Contains(Reserved, app) {
		return Login{}, ErrTaken
	}
	a, err := c.appAccount(ctx, app)
	if err != nil {
		return Login{}, err
	}
	if a == nil {
		domain, err := c.domainID(ctx)
		if err != nil {
			return Login{}, err
		}
		if _, err := c.create(ctx, "Account", map[string]any{"@type": "User", "name": app, "domainId": domain,
			"description": "App " + app, "externalId": appMarker + app}); err != nil {
			if errors.Is(err, ErrExists) {
				return Login{}, ErrTaken
			}
			return Login{}, err
		}
		if a, err = c.appAccount(ctx, app); err != nil {
			return Login{}, err
		}
		if a == nil {
			return Login{}, errors.New("mail server: the app's account is not there after it was made")
		}
	}
	login := Login{Address: a.Address}
	var ids []string
	for _, p := range a.mailbox().Passwords {
		ids = append(ids, p.ID)
	}
	if have != "" && slices.Contains(ids, have) {
		login.PasswordID = have
		return login, nil
	}
	// The old ones go first: a password that fails to arrive is made again.
	if len(ids) > 0 {
		if _, err := c.set(ctx, "AppPassword", map[string]any{"accountId": a.ID, "destroy": ids}); err != nil {
			return Login{}, err
		}
	}
	r, err := c.set(ctx, "AppPassword", map[string]any{"accountId": a.ID, "create": map[string]any{"p": map[string]any{"description": "cell"}}})
	if err != nil {
		return Login{}, err
	}
	var made struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(r.Created["p"], &made); err != nil || made.ID == "" || made.Secret == "" {
		return Login{}, errors.New("mail server: AppPassword: created without an id or secret")
	}
	login.PasswordID, login.Secret = made.ID, made.Secret
	return login, nil
}

// RemoveApp deletes the app's account, its password and the mail it got;
// an app without one has nothing to remove.
func (c *Client) RemoveApp(ctx context.Context, app string) error {
	a, err := c.appAccount(ctx, app)
	if errors.Is(err, ErrTaken) || errors.Is(err, ErrNotReady) {
		// A person's name or no domain yet: the app never had an account.
		return nil
	}
	if err != nil || a == nil {
		return err
	}
	_, err = c.set(ctx, "Account", map[string]any{"destroy": []string{a.ID}})
	return err
}

// appAccount is the app's account on the mail domain, nil without one;
// ErrTaken when the name is a person's.
func (c *Client) appAccount(ctx context.Context, app string) (*account, error) {
	domain, err := c.domainID(ctx)
	if err != nil {
		return nil, err
	}
	if domain == "" {
		return nil, ErrNotReady
	}
	var all []account
	if err := c.list(ctx, "Account", nil, &all); err != nil {
		return nil, err
	}
	for _, a := range all {
		if a.Name != app || a.DomainID != domain {
			continue
		}
		if a.ExternalID == nil || *a.ExternalID != appMarker+app {
			return nil, ErrTaken
		}
		return &a, nil
	}
	return nil, nil
}

// isApp: an app's account, not a person's mailbox.
func (a account) isApp() bool {
	return a.ExternalID != nil && strings.HasPrefix(*a.ExternalID, appMarker)
}

// fromScript is the system Sieve script every session with a login runs
// at DATA, apps' and people's alike: the login binds the envelope sender
// (mustMatchSender), this binds the From header people see to it, one
// address only, so nobody with a login writes as another address of the
// domain under the domain's DKIM signature (E-341).
const fromScript = "own-from"

const fromSieve = `require ["variables", "envelope", "reject", "relational", "comparator-i;ascii-numeric"];
if anyof (address :all :count "ne" :comparator "i;ascii-numeric" "from" "1",
          not address :all :comparator "i;unicode-casemap" :is "from" "${envelope.from}") {
    reject "550 5.7.1 Mail goes out only from the address you log in with, in the From header too.";
}
`

// ensureFrom keeps the script fromScript as it should be.
func (c *Client) ensureFrom(ctx context.Context) error {
	var scripts []struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Contents string `json:"contents"`
		IsActive bool   `json:"isActive"`
	}
	if err := c.list(ctx, "SieveSystemScript", nil, &scripts); err != nil {
		return err
	}
	want := map[string]any{"name": fromScript, "description": "Mail only from the address of the login (E-341)", "contents": fromSieve, "isActive": true}
	for _, x := range scripts {
		if x.Name != fromScript {
			continue
		}
		if x.Contents == fromSieve && x.IsActive {
			return nil
		}
		_, err := c.set(ctx, "SieveSystemScript", map[string]any{"update": map[string]any{x.ID: want}})
		c.settled = false
		return err
	}
	_, err := c.create(ctx, "SieveSystemScript", want)
	c.settled = false
	return err
}
