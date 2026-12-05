package api

import (
	"context"
	"fmt"
	"testing"

	"github.com/eigen-hq/eigen-platform/internal/keycloak"
)

// The fake keeps services by name; the adapter's live test covers Keycloak.
func (f *fakeIdentity) sso() map[string]keycloak.SSOClient {
	if f.ssoClients == nil {
		f.ssoClients = map[string]keycloak.SSOClient{}
	}
	return f.ssoClients
}

func (f *fakeIdentity) ListSSO(context.Context) ([]keycloak.SSOClient, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []keycloak.SSOClient{}
	for _, c := range f.sso() {
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeIdentity) ssoGroups(c keycloak.SSOClient) error {
	for _, g := range c.Groups {
		if _, ok := f.groups[g]; !ok {
			return fmt.Errorf("group %q: %w", g, keycloak.ErrNotFound)
		}
	}
	return nil
}

func (f *fakeIdentity) CreateSSO(_ context.Context, c keycloak.SSOClient) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sso()[c.Name]; ok {
		return "", fmt.Errorf("%q: %w", c.Name, keycloak.ErrExists)
	}
	if err := f.ssoGroups(c); err != nil {
		return "", err
	}
	f.sso()[c.Name] = c
	return "secret-" + c.Name, nil
}

func (f *fakeIdentity) UpdateSSO(_ context.Context, c keycloak.SSOClient) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sso()[c.Name]; !ok {
		return fmt.Errorf("%q: %w", c.Name, keycloak.ErrNotFound)
	}
	if err := f.ssoGroups(c); err != nil {
		return err
	}
	f.sso()[c.Name] = c
	return nil
}

func (f *fakeIdentity) RemoveSSO(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sso()[name]; !ok {
		return fmt.Errorf("%q: %w", name, keycloak.ErrNotFound)
	}
	delete(f.sso(), name)
	return nil
}

func TestSSOClients(t *testing.T) {
	h := newHarness(t)
	h.do("POST", "/v0/groups", "admin", map[string]any{"name": "sales"})
	ok := map[string]any{"name": "crm", "title": "CRM", "redirectUris": []string{"https://crm.example.com/oidc/callback"}, "groups": []string{"sales"}}

	// Least privilege: groups or everyone, never neither, nor both.
	for _, bad := range []map[string]any{
		{"name": "crm", "redirectUris": []string{"https://crm.example.com/cb"}},
		{"name": "crm", "redirectUris": []string{"https://crm.example.com/cb"}, "groups": []string{"sales"}, "everyone": true},
		{"name": "crm", "redirectUris": []string{"http://crm.example.com/cb"}, "everyone": true},
		{"name": "crm", "redirectUris": []string{"https://*.example.com/cb"}, "everyone": true},
		{"name": "crm", "redirectUris": []string{}, "everyone": true},
		{"name": "Crm", "redirectUris": []string{"https://crm.example.com/cb"}, "everyone": true},
	} {
		if code, body := h.do("POST", "/v0/sso-clients", "admin", bad); code != 400 {
			t.Errorf("%v: %d %v", bad, code, body)
		}
	}
	if code, _ := h.do("POST", "/v0/sso-clients", "viewer", ok); code != 403 {
		t.Errorf("a viewer registers: %d", code)
	}
	code, body := h.do("POST", "/v0/sso-clients", "admin", ok)
	if code != 201 || field(body, "secret") != "secret-crm" || field(body, "clientId") != "cell-sso-crm" {
		t.Fatalf("register: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/v0/sso-clients", "admin", ok); code != 409 {
		t.Errorf("a second crm: %d", code)
	}

	// The secret never comes back; an auditor reads who may sign in.
	code, body = h.do("GET", "/v0/sso-clients", "auditor", nil)
	list, _ := body.([]any)
	if code != 200 || len(list) != 1 || field(list[0], "secret") != nil || field(list[0], "title") != "CRM" {
		t.Fatalf("list: %d %v", code, body)
	}

	// An edit takes the name from the path and keeps nothing it leaves out.
	edit := map[string]any{"redirectUris": []string{"https://crm.example.com/cb2"}, "everyone": true}
	if code, body = h.do("PUT", "/v0/sso-clients/crm", "admin", edit); code != 200 || body.(map[string]any)["everyone"] != true || field(body, "secret") != nil {
		t.Errorf("edit: %d %v", code, body)
	}
	if code, _ = h.do("PUT", "/v0/sso-clients/crm", "admin", map[string]any{"redirectUris": []string{"https://crm.example.com/cb"}, "groups": []string{"nope"}}); code != 404 {
		t.Errorf("an unknown group: %d", code)
	}
	if code, _ = h.do("DELETE", "/v0/sso-clients/crm", "admin", nil); code != 204 {
		t.Errorf("remove: %d", code)
	}
	if code, _ = h.do("DELETE", "/v0/sso-clients/crm", "admin", nil); code != 404 {
		t.Errorf("remove twice: %d", code)
	}
}
