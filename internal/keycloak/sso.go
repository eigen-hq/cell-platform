package keycloak

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Single sign-on for the company's outside services (E-270): an admin
// registers a SaaS as a confidential OIDC client of the realm, so people
// sign in there with their cell account. Its clientId is cell-sso-<name>,
// which no app can take (app names never start with cell-). Who may sign
// in is the access role EnsureAccess gives groups, as for an app.

const ssoPrefix = "cell-sso-"

// ErrExists is returned for a name that is taken.
var ErrExists = errors.New("the name is taken")

// SSOClient is an outside service that signs people in with the cell.
type SSOClient struct {
	Name, Title  string
	RedirectURIs []string
	// Groups may sign in, with the groups below them; Everyone opens it to
	// every account. One of the two is set: no groups never means everyone.
	Groups   []string
	Everyone bool
}

// SSOClientID is the clientId of the service name.
func SSOClientID(name string) string { return ssoPrefix + name }

func ssoRep(s SSOClient) map[string]any {
	return map[string]any{
		"clientId": SSOClientID(s.Name), "name": s.Title,
		"publicClient": false, "standardFlowEnabled": true, "directAccessGrantsEnabled": false,
		"implicitFlowEnabled": false, "serviceAccountsEnabled": false,
		// Its tokens leave the cell: no admin's rights in the identity ride along.
		"fullScopeAllowed": false,
		"redirectUris":     nonNil(s.RedirectURIs), "webOrigins": []string{}, "attributes": map[string]string{},
	}
}

// checkSSO refuses a service without groups or everyone, and groups that
// do not exist, before anything changes.
func (c *Client) checkSSO(ctx context.Context, s SSOClient) error {
	if s.Everyone {
		return nil
	}
	if len(s.Groups) == 0 {
		return fmt.Errorf("%s: name the groups who may sign in, or everyone", s.Name)
	}
	all, err := c.groups(ctx)
	if err != nil {
		return err
	}
	for _, g := range s.Groups {
		if _, ok := byName(all, g); !ok {
			return fmt.Errorf("group %q: %w", g, ErrNotFound)
		}
	}
	return nil
}

func (c *Client) ssoAccess(ctx context.Context, s SSOClient) error {
	if s.Everyone {
		return c.EnsureAccess(ctx, SSOClientID(s.Name), nil, "")
	}
	return c.EnsureAccess(ctx, SSOClientID(s.Name), s.Groups, "")
}

// CreateSSO registers a service and returns its client secret, which only
// this answer carries. Keycloak refuses a second client of the name. The
// client starts disabled and is enabled once its access and secret are
// set; a failure or a cancelled ctx removes it again, so none is left open
// or without the secret its admin saw.
func (c *Client) CreateSSO(ctx context.Context, s SSOClient) (string, error) {
	if err := c.checkSSO(ctx, s); err != nil {
		return "", err
	}
	rep := ssoRep(s)
	rep["enabled"], rep["protocol"] = false, "openid-connect"
	id, err := c.create(ctx, "clients", rep)
	var ke *Error
	if errors.As(err, &ke) && ke.Status == http.StatusConflict {
		return "", fmt.Errorf("single sign-on %q: %w", s.Name, ErrExists)
	}
	if err != nil {
		return "", err
	}
	secret, err := c.finishSSO(ctx, s, id)
	if err != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return "", errors.Join(err, c.Delete(rctx, SSOClientID(s.Name)))
	}
	return secret, nil
}

// finishSSO lets the service's groups in, gives it a new secret and
// enables it.
func (c *Client) finishSSO(ctx context.Context, s SSOClient, id string) (string, error) {
	if err := c.ssoAccess(ctx, s); err != nil {
		return "", err
	}
	var cred struct {
		Value string `json:"value"`
	}
	if err := c.do(ctx, http.MethodPost, "clients/"+id+"/client-secret", nil, &cred); err != nil {
		return "", err
	}
	if cred.Value == "" {
		return "", fmt.Errorf("keycloak: no secret for %s", SSOClientID(s.Name))
	}
	if err := c.setEnabled(ctx, id, true); err != nil {
		return "", err
	}
	return cred.Value, ctx.Err()
}

func (c *Client) setEnabled(ctx context.Context, id string, on bool) error {
	var rep map[string]any
	if err := c.do(ctx, http.MethodGet, "clients/"+id, nil, &rep); err != nil {
		return err
	}
	rep["enabled"] = on
	return c.do(ctx, http.MethodPut, "clients/"+id, rep, nil)
}

// UpdateSSO changes a service's title, addresses and who may sign in; its
// secret stays, the tokens it gave out before end. The service is shut
// while it changes: an edit that fails halfway leaves it shut, not open to
// more people than either version lets in, and the edit again opens it.
func (c *Client) UpdateSSO(ctx context.Context, s SSOClient) error {
	id, err := c.clientID(ctx, SSOClientID(s.Name))
	if err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("single sign-on %q: %w", s.Name, ErrNotFound)
	}
	if err := c.checkSSO(ctx, s); err != nil {
		return err
	}
	if err := c.setEnabled(ctx, id, false); err != nil {
		return err
	}
	if err := c.ssoAccess(ctx, s); err != nil {
		return err
	}
	// Once the new access holds, tokens from before stop refreshing: someone
	// the edit shuts out keeps none, someone it keeps signs in again without
	// being asked.
	if err := c.cutTokens(ctx, id); err != nil {
		return err
	}
	// The new title and addresses, and open again.
	return c.ensureClient(ctx, ssoRep(s))
}

// RemoveSSO removes a service's client: nobody signs in there with the
// cell any more.
func (c *Client) RemoveSSO(ctx context.Context, name string) error {
	id, err := c.clientID(ctx, SSOClientID(name))
	if err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("single sign-on %q: %w", name, ErrNotFound)
	}
	return c.Delete(ctx, SSOClientID(name))
}

// endSSOTokens sets the notBefore of every service that lets in the group
// or a group above it, whose members just lost it: tokens it gave out
// before stop refreshing, and whoever still may signs in again without
// being asked. A service open to everyone loses nobody.
func (c *Client) endSSOTokens(ctx context.Context, groupID string) error {
	all, err := c.groups(ctx)
	if err != nil {
		return err
	}
	up := map[string]bool{}
	for id := groupID; id != "" && !up[id]; {
		up[id] = true
		i := slices.IndexFunc(all, func(g kgroup) bool { return g.ID == id })
		if i < 0 {
			break
		}
		id = all[i].ParentID
	}
	cs, err := c.ssoClients(ctx)
	if err != nil {
		return err
	}
	for _, k := range cs {
		var gs []kgroup
		err := c.do(ctx, http.MethodGet, "clients/"+k.ID+"/roles/"+accessRole+"/groups?max=100000", nil, &gs)
		switch {
		case notFound(err):
			continue
		case err != nil:
			return err
		}
		if slices.ContainsFunc(gs, func(g kgroup) bool { return up[g.ID] }) {
			if err := c.cutTokens(ctx, k.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// cutTokens sets the clients' notBefore to now.
func (c *Client) cutTokens(ctx context.Context, ids ...string) error {
	for _, id := range ids {
		var rep map[string]any
		if err := c.do(ctx, http.MethodGet, "clients/"+id, nil, &rep); err != nil {
			return err
		}
		rep["notBefore"] = time.Now().Unix()
		if err := c.do(ctx, http.MethodPut, "clients/"+id, rep, nil); err != nil {
			return err
		}
	}
	return nil
}

type kclient struct {
	ID           string   `json:"id"`
	ClientID     string   `json:"clientId"`
	Name         string   `json:"name"`
	RedirectURIs []string `json:"redirectUris"`
}

// ssoClients reads the clients of the registered services.
func (c *Client) ssoClients(ctx context.Context) ([]kclient, error) {
	var cs []kclient
	if err := c.do(ctx, http.MethodGet, "clients?search=true&clientId="+esc(ssoPrefix)+"&max=100000", nil, &cs); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(cs, func(k kclient) bool { return !strings.HasPrefix(k.ClientID, ssoPrefix) }), nil
}

// ListSSO reads the registered services and who may sign in to each.
func (c *Client) ListSSO(ctx context.Context) ([]SSOClient, error) {
	cs, err := c.ssoClients(ctx)
	if err != nil {
		return nil, err
	}
	out := []SSOClient{}
	for _, k := range cs {
		s := SSOClient{Name: strings.TrimPrefix(k.ClientID, ssoPrefix), Title: k.Name, RedirectURIs: nonNil(k.RedirectURIs), Groups: []string{}}
		var gs []kgroup
		err := c.do(ctx, http.MethodGet, "clients/"+k.ID+"/roles/"+accessRole+"/groups?max=100000", nil, &gs)
		switch {
		case notFound(err):
			s.Everyone = true
		case err != nil:
			return nil, err
		}
		for _, g := range gs {
			s.Groups = append(s.Groups, g.Name)
		}
		out = append(out, s)
	}
	return out, nil
}
