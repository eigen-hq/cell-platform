package keycloak

import (
	"context"
	"crypto/rand"
	"encoding/json"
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

	// Single sign-on for an outside service: only its groups, the secret
	// stays across an edit, and no other client is touched.
	svc := "svc-" + s
	t.Cleanup(func() { _ = c.RemoveSSO(ctx, svc) })
	if _, err := c.CreateSSO(ctx, SSOClient{Name: svc, Title: "Svc", RedirectURIs: []string{"https://svc.example.test/cb"}}); err == nil {
		t.Fatal("a service without groups or everyone")
	}
	if id, err := c.clientID(ctx, SSOClientID(svc)); err != nil || id != "" {
		t.Fatalf("a failed registration left its client: %q, %v", id, err)
	}
	secret, err := c.CreateSSO(ctx, SSOClient{Name: svc, Title: "Svc", RedirectURIs: []string{"https://svc.example.test/cb"}, Groups: []string{team}})
	must(err)
	if _, err := c.CreateSSO(ctx, SSOClient{Name: svc, Groups: []string{team}}); !errors.Is(err, ErrExists) {
		t.Fatalf("a second registration: %v", err)
	}
	sso := func(want map[string]bool) {
		t.Helper()
		for u, w := range want {
			ok, err := c.CheckAccess(ctx, SSOClientID(svc), u)
			must(err)
			if ok != w {
				t.Fatalf("sign-in of %s to %s: %v, want %v", u, svc, ok, w)
			}
		}
	}
	sso(map[string]bool{p: true, q: false})
	if err := c.UpdateSSO(ctx, SSOClient{Name: svc, Title: "Typo", RedirectURIs: []string{"https://svc.example.test/cb"}, Groups: []string{"nope-" + s}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown group: %v", err)
	}
	list, err := c.ListSSO(ctx)
	must(err)
	if i := slices.IndexFunc(list, func(x SSOClient) bool { return x.Name == svc }); i < 0 || !slices.Equal(list[i].Groups, []string{team}) || list[i].Everyone || list[i].Title != "Svc" {
		t.Fatalf("listed %+v", list)
	}
	if slices.ContainsFunc(list, func(x SSOClient) bool { return x.Name == app || strings.HasPrefix(x.Name, "cell-") }) {
		t.Fatalf("an app or platform client listed: %+v", list)
	}
	// A refresh token from before an edit is refused after it. The script's
	// machine account (in team) signs in by password, which the test alone
	// turns on.
	id, err := c.clientID(ctx, SSOClientID(svc))
	must(err)
	byPassword := func() {
		t.Helper()
		var rep map[string]any
		must(c.do(ctx, http.MethodGet, "clients/"+id, nil, &rep))
		rep["directAccessGrantsEnabled"] = true
		must(c.do(ctx, http.MethodPut, "clients/"+id, rep, nil))
	}
	byPassword()
	tok := func(form url.Values) (int, string) {
		t.Helper()
		form.Set("client_id", SSOClientID(svc))
		form.Set("client_secret", secret)
		resp, err := http.PostForm(Issuer(base)+"/protocol/openid-connect/token", form)
		must(err)
		defer func() { _ = resp.Body.Close() }()
		var out struct {
			Refresh string `json:"refresh_token"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out.Refresh
	}
	code, refresh := tok(url.Values{"grant_type": {"password"}, "username": {script}, "password": {pw}, "scope": {"openid"}})
	if code != http.StatusOK || refresh == "" {
		t.Fatalf("the script's sign-in to %s: HTTP %d", svc, code)
	}
	if code, _ := tok(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}); code != http.StatusOK {
		t.Fatalf("refresh before the edit: HTTP %d", code)
	}
	// Leaving a group ends it too.
	time.Sleep(1100 * time.Millisecond) // notBefore counts whole seconds
	_, err = c.ChangeGroupMembers(ctx, team, nil, []string{script})
	must(err)
	if code, _ := tok(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}); code == http.StatusOK {
		t.Fatal("a refresh token from before leaving the group still works")
	}
	_, err = c.ChangeGroupMembers(ctx, team, []string{script}, nil)
	must(err)
	signIn := func() {
		t.Helper()
		time.Sleep(1100 * time.Millisecond)
		if code, refresh = tok(url.Values{"grant_type": {"password"}, "username": {script}, "password": {pw}, "scope": {"openid"}}); code != http.StatusOK {
			t.Fatalf("the script's sign-in again: HTTP %d", code)
		}
	}
	// So does moving its team out of a department the service lets in.
	must(c.UpdateSSO(ctx, SSOClient{Name: svc, Title: "Svc", RedirectURIs: []string{"https://svc.example.test/cb"}, Groups: []string{dept}}))
	byPassword()
	signIn()
	time.Sleep(1100 * time.Millisecond)
	_, err = c.SetGroupStructure(ctx, team, "", "")
	must(err)
	if code, _ := tok(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}); code == http.StatusOK {
		t.Fatal("a refresh token from before its team left the department still works")
	}
	_, err = c.SetGroupStructure(ctx, team, KindTeam, dept)
	must(err)
	signIn()
	// Leaving a group the service does not let in ends nothing there.
	loose := "loose-" + s
	_, err = c.CreateGroup(ctx, Group{Name: loose})
	must(err)
	t.Cleanup(func() {
		if all, err := c.groups(ctx); err == nil {
			if g, ok := byName(all, loose); ok {
				_ = c.deleteGone(ctx, "groups/"+g.ID)
			}
		}
	})
	_, err = c.ChangeGroupMembers(ctx, loose, []string{script}, nil)
	must(err)
	time.Sleep(1100 * time.Millisecond)
	_, err = c.ChangeGroupMembers(ctx, loose, nil, []string{script})
	must(err)
	if code, _ := tok(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}); code != http.StatusOK {
		t.Fatalf("leaving a group the service does not let in ended its token: HTTP %d", code)
	}
	// An edit that shuts the script out ends its token.
	other := "other-" + s
	_, err = c.CreateGroup(ctx, Group{Name: other, Kind: KindTeam, Parent: dept})
	must(err)
	_, err = c.ChangeGroupMembers(ctx, other, []string{q}, nil)
	must(err)
	time.Sleep(1100 * time.Millisecond)
	must(c.UpdateSSO(ctx, SSOClient{Name: svc, Title: "Svc 2", RedirectURIs: []string{"https://svc.example.test/cb2"}, Groups: []string{other}}))
	if code, _ := tok(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}); code == http.StatusOK {
		t.Fatal("a refresh token from before the edit still works")
	}
	sso(map[string]bool{p: false, q: true})
	must(c.UpdateSSO(ctx, SSOClient{Name: svc, Title: "Svc 2", RedirectURIs: []string{"https://svc.example.test/cb2"}, Everyone: true}))
	sso(map[string]bool{p: true, q: true})
	var kept struct {
		Value string `json:"value"`
	}
	must(c.do(ctx, http.MethodGet, "clients/"+id+"/client-secret", nil, &kept))
	if kept.Value != secret {
		t.Fatal("an edit changed the secret")
	}
	var on struct {
		Enabled bool `json:"enabled"`
	}
	if must(c.do(ctx, http.MethodGet, "clients/"+id, nil, &on)); !on.Enabled {
		t.Fatal("a registered service is disabled")
	}
	// An edit that fails halfway leaves the service shut, not open to
	// everyone (E-270): here the copy of the sign-in flow fails.
	bad := &Client{BaseURL: base, ClientSecret: c.ClientSecret, HTTP: &http.Client{Transport: failOn("/copy")}}
	if err := bad.UpdateSSO(ctx, SSOClient{Name: svc, Title: "Svc 2", RedirectURIs: []string{"https://svc.example.test/cb2"}, Groups: []string{team}}); err == nil {
		t.Fatal("the edit did not fail")
	}
	if must(c.do(ctx, http.MethodGet, "clients/"+id, nil, &on)); on.Enabled {
		t.Fatal("an edit that failed halfway left the service open")
	}
	must(c.UpdateSSO(ctx, SSOClient{Name: svc, Title: "Svc 2", RedirectURIs: []string{"https://svc.example.test/cb2"}, Groups: []string{team}}))
	if must(c.do(ctx, http.MethodGet, "clients/"+id, nil, &on)); !on.Enabled {
		t.Fatal("the edit again did not open the service")
	}
	sso(map[string]bool{p: true, q: false})
	must(c.RemoveSSO(ctx, svc))
	if err := c.RemoveSSO(ctx, svc); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removing twice: %v", err)
	}
	if id, err := c.clientID(ctx, app); err != nil || id == "" {
		t.Fatalf("the app's client went with the service: %q, %v", id, err)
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
	code = grant(t, base, p, "a long enough password")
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

	// Remove later, keep the first time, restore by unlocking (E-271).
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	removed := func(want *time.Time, active bool) {
		t.Helper()
		users, err := c.ListUsers(ctx)
		must(err)
		i := slices.IndexFunc(users, func(u User) bool { return u.Username == p })
		if i < 0 || users[i].Active != active || (want == nil) != (users[i].Removed == nil) || (want != nil && !users[i].Removed.Equal(*want)) {
			t.Fatalf("after removal: %+v, want removed %v, active %v", users, want, active)
		}
	}
	_, err = c.RemoveLater(ctx, p, t0, true)
	must(err)
	removed(&t0, false)
	_, err = c.RemoveLater(ctx, p, t0.Add(time.Hour), false)
	must(err)
	removed(&t0, false)
	// The mailbox mark of the first removal stays (E-272).
	if users, err := c.ListUsers(ctx); err != nil || !users[slices.IndexFunc(users, func(u User) bool { return u.Username == p })].DropMailbox {
		t.Fatalf("the mailbox mark went: %v", err)
	}
	_, err = c.UnlockUser(ctx, p)
	must(err)
	removed(nil, true)
	u, err := c.user(ctx, p)
	must(err)
	if _, ok := u.Attributes[removedAttr]; ok || len(u.Attributes[dropMailboxAttr]) > 0 {
		t.Fatalf("a restored person keeps the mark: %v", u.Attributes)
	}
	// Enabled in the identity itself, a later lock is no removal.
	_, err = c.RemoveLater(ctx, p, t0, false)
	must(err)
	must(c.update(ctx, u.ID, func(rep map[string]any) { rep["enabled"] = true }))
	_, err = c.LockUser(ctx, p)
	must(err)
	removed(nil, false)
	_, err = c.UnlockUser(ctx, p)
	must(err)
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

// failOn fails every request whose path holds the text.
type failOn string

func (f failOn) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Path, string(f)) {
		return nil, errors.New("keycloak went away")
	}
	return http.DefaultTransport.RoundTrip(r)
}
