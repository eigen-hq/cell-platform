package keycloak

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestLive runs the adapter against a Keycloak with the cell's realm
// (deploy/base/identity.yaml), e.g. a local container:
//
//	KEYCLOAK_TEST_URL=http://localhost:8080 KEYCLOAK_TEST_SECRET=<cell-platform secret> go test ./internal/keycloak -run Live
func TestLive(t *testing.T) {
	base := os.Getenv("KEYCLOAK_TEST_URL")
	if base == "" {
		t.Skip("KEYCLOAK_TEST_URL is not set")
	}
	ctx := context.Background()
	c := &Client{BaseURL: base, ClientSecret: os.Getenv("KEYCLOAK_TEST_SECRET"), HTTP: http.DefaultClient, ConsoleURL: "https://console.example.test/"}
	s := strings.ToLower(rand.Text()[:6])
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dept, team, app := "dept-"+s, "team-"+s, "app-"+s
	p, q, m := "p-"+s, "q-"+s, "m-"+s
	t.Cleanup(func() {
		_ = c.Delete(ctx, app)
		_ = c.RemoveUser(ctx, p)
		_ = c.RemoveUser(ctx, q)
		_ = c.RemoveServiceAccount(ctx, m)
		if all, err := c.groups(ctx); err == nil {
			if g, ok := byName(all, dept); ok {
				_ = c.deleteGone(ctx, "groups/"+g.ID)
			}
		}
	})

	// Departments and teams.
	_, err := c.CreateGroup(ctx, Group{Name: dept, Kind: KindDepartment})
	must(err)
	_, err = c.CreateGroup(ctx, Group{Name: team, Kind: KindTeam, Parent: dept})
	must(err)
	if _, err := c.CreateGroup(ctx, Group{Name: "x" + s, Kind: KindTeam, Parent: team}); !errors.Is(err, ErrStructure) {
		t.Fatalf("a team under a team: %v", err)
	}
	if _, err := c.CreateGroup(ctx, Group{Name: dept}); err == nil {
		t.Fatal("a second group of one name")
	}

	// People.
	if _, err := c.CreateUser(ctx, User{Username: p}, "short"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("short password: %v", err)
	}
	_, err = c.CreateUser(ctx, User{Username: p, Name: "Pat", Groups: []string{team}}, "a long enough password")
	must(err)
	_, err = c.CreateUser(ctx, User{Username: q}, "")
	must(err)
	if err := c.RemoveUser(ctx, "admin"); !errors.Is(err, ErrSuperuser) {
		t.Fatalf("removing the admin: %v", err)
	}
	users, err := c.ListUsers(ctx)
	must(err)
	i := slices.IndexFunc(users, func(u User) bool { return u.Username == p })
	if i < 0 || !slices.Equal(users[i].Groups, []string{team}) || users[i].Name != "Pat" || users[i].Machine {
		t.Fatalf("listed %+v", users)
	}
	if slices.ContainsFunc(users, func(u User) bool { return hiddenUser(u.Username) }) {
		t.Fatal("hidden accounts listed")
	}

	// Machine accounts sign in with their app password.
	must(c.EnsureServiceAccount(ctx, m, "cell-agents"))
	pw, err := c.CreateAppPassword(ctx, m)
	must(err)
	if _, err := c.CreateAppPassword(ctx, p); err == nil {
		t.Fatal("app password for a person")
	}
	users, err = c.ListUsers(ctx)
	must(err)
	if i := slices.IndexFunc(users, func(u User) bool { return u.Username == m }); i < 0 || !users[i].Machine {
		t.Fatalf("machine account %q not marked: %+v", m, users)
	}
	must(c.EnsureAPIClient(ctx, "cell-api", "Platform API", 0, false))
	if code := grant(t, base, m, pw); code != http.StatusOK {
		t.Fatalf("agent sign-in: HTTP %d", code)
	}
	// A script's machine account, made like a person.
	script := "s-" + s
	t.Cleanup(func() { _ = c.RemoveServiceAccount(ctx, script) })
	_, err = c.CreateUser(ctx, User{Username: script, Groups: []string{team}, Machine: true}, "")
	must(err)
	if pw, err = c.CreateAppPassword(ctx, script); err != nil {
		t.Fatal(err)
	}
	if code := grant(t, base, script, pw); code != http.StatusOK {
		t.Fatalf("script sign-in: HTTP %d", code)
	}

	// Who may use an app.
	must(c.EnsureOIDC(ctx, OIDC{Slug: app, Title: "App", LaunchURL: "https://" + app + ".example.test",
		ClientSecret: "secret", RedirectURIs: []string{"https://" + app + ".example.test/oauth2/callback"}}))
	must(c.EnsureOIDC(ctx, OIDC{Slug: app, Title: "App 2", LaunchURL: "https://" + app + ".example.test", ClientSecret: "secret"}))
	access := func(want map[string]bool) {
		t.Helper()
		for u, w := range want {
			ok, err := c.CheckAccess(ctx, app, u)
			must(err)
			if ok != w {
				t.Fatalf("access of %s: %v, want %v", u, ok, w)
			}
		}
	}
	access(map[string]bool{p: true, q: true})
	must(c.EnsureAccess(ctx, app, []string{dept}, ""))
	must(c.EnsureAccess(ctx, app, []string{dept}, ""))
	access(map[string]bool{p: true, q: false}) // p through the team in the department
	must(c.EnsureAccess(ctx, app, nil, q))
	access(map[string]bool{p: false, q: true})
	must(c.EnsureAccess(ctx, app, nil, ""))
	access(map[string]bool{p: true, q: true})
	if id, err := c.flowID(ctx, appFlow+" "+app); err != nil || id != "" {
		t.Fatalf("flow copy of an open app: %q, %v", id, err)
	}

	// Login policy.
	before, err := c.LoginPolicy(ctx)
	must(err)
	flip := LoginPolicy{SecondFactorRequired: !before.SecondFactorRequired, PasswordMinLength: 14}
	_, err = c.SetLoginPolicy(ctx, flip)
	must(err)
	got, err := c.LoginPolicy(ctx)
	must(err)
	if got != flip {
		t.Fatalf("policy %+v, want %+v", got, flip)
	}
	_, err = c.SetLoginPolicy(ctx, before)
	must(err)

	// The last sign-in to a client counts. A person's password grant
	// passes only while no second factor is required.
	_, err = c.SetLoginPolicy(ctx, LoginPolicy{SecondFactorRequired: true, PasswordMinLength: before.PasswordMinLength})
	must(err)
	if code := grant(t, base, p, "a long enough password"); code == http.StatusOK {
		t.Fatal("a person signed in by password alone while a second factor is required")
	}
	_, err = c.SetLoginPolicy(ctx, LoginPolicy{PasswordMinLength: before.PasswordMinLength})
	must(err)
	code := grant(t, base, p, "a long enough password")
	_, err = c.SetLoginPolicy(ctx, before)
	must(err)
	if code != http.StatusOK {
		t.Fatalf("person sign-in: HTTP %d", code)
	}
	last, err := c.LastUse(ctx, "cell-api", p)
	must(err)
	if time.Since(last) > time.Minute {
		t.Fatalf("last use %v", last)
	}

	// Lock, invite, unlock.
	_, err = c.LockUser(ctx, p)
	must(err)
	if _, err := c.InviteUser(ctx, p, time.Hour); !errors.Is(err, ErrLocked) {
		t.Fatalf("invite of a locked person: %v", err)
	}
	_, err = c.UnlockUser(ctx, p)
	must(err)
	inv, err := c.InviteUser(ctx, p, time.Hour)
	must(err)
	if inv.Mailed || inv.Password == "" || inv.Link != c.ConsoleURL {
		t.Fatalf("invite %+v", inv)
	}
}

func grant(t *testing.T, base, username, password string) int {
	t.Helper()
	resp, err := http.PostForm(Issuer(base)+"/protocol/openid-connect/token", url.Values{
		"grant_type": {"password"}, "client_id": {"cell-api"}, "username": {username}, "password": {password}, "scope": {"openid"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}
