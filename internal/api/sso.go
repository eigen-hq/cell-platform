package api

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/eigen-hq/eigen-platform/internal/keycloak"
)

// Single sign-on for outside services (E-270): an admin registers a SaaS,
// people sign in there with their cell account, and a lock or removal ends
// that too. The secret is in the answer that registers it, never after.

type ssoView struct {
	Name         string   `json:"name"`
	Title        string   `json:"title"`
	ClientID     string   `json:"clientId"`
	Issuer       string   `json:"issuer,omitempty"`
	RedirectURIs []string `json:"redirectUris"`
	Groups       []string `json:"groups"`
	Everyone     bool     `json:"everyone"`
	// Secret is set only in the answer that registers the service.
	Secret string `json:"secret,omitempty"`
}

func (s *Server) viewSSO(c keycloak.SSOClient) ssoView {
	v := ssoView{Name: c.Name, Title: c.Title, ClientID: keycloak.SSOClientID(c.Name), RedirectURIs: c.RedirectURIs, Groups: c.Groups, Everyone: c.Everyone}
	if s.Login != nil {
		v.Issuer = s.Login.Issuer
	}
	if v.Groups == nil {
		v.Groups = []string{}
	}
	slices.Sort(v.Groups)
	return v
}

// ssoName is an app's name pattern: short, lowercase, a DNS label.
var ssoName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`)

type ssoRequest struct {
	Name         string   `json:"name"`
	Title        string   `json:"title"`
	RedirectURIs []string `json:"redirectUris"`
	Groups       []string `json:"groups"`
	Everyone     bool     `json:"everyone"`
}

// check reads a request into a client: absolute https addresses without
// wildcards, and groups or everyone, never neither.
func (q ssoRequest) check() (keycloak.SSOClient, error) {
	if !ssoName.MatchString(q.Name) {
		return keycloak.SSOClient{}, errorf(http.StatusBadRequest, "name %q: 1 to 40 lowercase letters, digits and dashes, starting with a letter", q.Name)
	}
	title := strings.TrimSpace(q.Title)
	if title == "" {
		title = q.Name
	}
	if len(q.RedirectURIs) == 0 || len(q.RedirectURIs) > 20 {
		return keycloak.SSOClient{}, errorf(http.StatusBadRequest, "redirectUris: 1 to 20 addresses the service gives for its sign-in")
	}
	uris := []string{}
	for _, raw := range q.RedirectURIs {
		raw = strings.TrimSpace(raw)
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || strings.Contains(raw, "*") || u.User != nil || u.Fragment != "" {
			return keycloak.SSOClient{}, errorf(http.StatusBadRequest, "redirect address %q: an https address without wildcards", raw)
		}
		if !slices.Contains(uris, raw) {
			uris = append(uris, raw)
		}
	}
	if q.Everyone == (len(q.Groups) > 0) {
		return keycloak.SSOClient{}, errorf(http.StatusBadRequest, "name the groups who may sign in, or everyone")
	}
	return keycloak.SSOClient{Name: q.Name, Title: title, RedirectURIs: uris, Groups: q.Groups, Everyone: q.Everyone}, nil
}

func (s *Server) listSSO(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	cs, err := s.Identity.ListSSO(r.Context())
	if err != nil {
		return identityError(err)
	}
	out := []ssoView{}
	for _, c := range cs {
		out = append(out, s.viewSSO(c))
	}
	slices.SortFunc(out, func(a, b ssoView) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) createSSO(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var q ssoRequest
	if err := readJSON(r, &q); err != nil {
		return err
	}
	c, err := q.check()
	if err != nil {
		return err
	}
	affects(r.Context(), "sso-client/"+c.Name)
	// A client that hangs up halfway leaves no client behind (E-270).
	secret, err := s.Identity.CreateSSO(r.Context(), c)
	if err != nil {
		return identityError(err)
	}
	v := s.viewSSO(c)
	v.Secret = secret
	writeJSON(w, http.StatusCreated, v)
	return nil
}

// updateSSO takes the whole service but its secret, which stays.
func (s *Server) updateSSO(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var q ssoRequest
	if err := readJSON(r, &q); err != nil {
		return err
	}
	q.Name = r.PathValue("name")
	c, err := q.check()
	if err != nil {
		return err
	}
	ctx, cancel := detached(r.Context())
	defer cancel()
	if err := s.Identity.UpdateSSO(ctx, c); err != nil {
		return identityError(err)
	}
	writeJSON(w, http.StatusOK, s.viewSSO(c))
	return nil
}

func (s *Server) removeSSO(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	if err := s.Identity.RemoveSSO(r.Context(), r.PathValue("name")); err != nil {
		return identityError(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
