//go:build e2e

package e2e

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// An admin looks after people against the real identity: changes a name and
// address, sees who signs in without a second factor, signs a person out,
// locks and unlocks them, resets their second factor, sends a reset link,
// sets the login policy and builds a department with a team.
func TestPeople(t *testing.T) {
	tc := newTestCell(t)
	admin := tc.adminAPI(t)
	const password = "e2e-Passw0rd-not-secret"
	person := admin.account(t, "e2e-person", password)
	// Whether an app password still gets a token, asked fresh each time.
	gets := func(p *apiClient) bool {
		form := url.Values{"grant_type": {"client_credentials"}, "client_id": {"cell-api"},
			"username": {p.username}, "password": {p.password}, "scope": {"openid profile"}}
		resp, err := tc.akHTTP.PostForm("https://"+tc.cfg.Host("auth")+"/application/o/token/", form)
		if err != nil {
			t.Fatal(err)
		}
		readBody(t, resp)
		return resp.StatusCode == http.StatusOK
	}
	user := func() any {
		for _, u := range admin.do(t, http.MethodGet, "/v0/users", nil, http.StatusOK).([]any) {
			if field(u, "username") == "e2e-person" {
				return u
			}
		}
		t.Fatal("e2e-person is not in the list")
		return nil
	}
	security := func(list string) []any {
		return field(admin.do(t, http.MethodGet, "/v0/security", nil, http.StatusOK), list).([]any)
	}

	admin.do(t, http.MethodPatch, "/v0/users/e2e-person", map[string]any{"name": "E2E Person Renamed", "email": "e2e-renamed@example.org"}, http.StatusOK)
	if u := user(); field(u, "name") != "E2E Person Renamed" || field(u, "email") != "e2e-renamed@example.org" {
		t.Errorf("after the change: %v", u)
	}
	if !slices.Contains(security("noSecondFactor"), any("e2e-person")) {
		t.Error("the security overview does not name e2e-person as signing in without a second factor")
	}

	// A web login makes a session at the identity; signing out ends it.
	admin.installed(t, "whoami", 5*time.Minute)
	base := "https://" + tc.cfg.Host("whoami")
	readBody(t, tc.login(t, tc.browser(t), base+"/", "e2e-person", password))
	if n := field(admin.do(t, http.MethodDelete, "/v0/users/e2e-person/sessions", nil, http.StatusOK), "ended"); n.(float64) < 1 {
		t.Errorf("signing out ended %v sessions", n)
	}

	// Without a device the reset changes nothing: the app password works.
	if n := field(admin.do(t, http.MethodDelete, "/v0/users/e2e-person/authenticators", nil, http.StatusOK), "removed"); n.(float64) != 0 {
		t.Errorf("removed %v second factors of a person without one", n)
	}
	if !gets(person) {
		t.Error("the app password stopped working after a reset that removed nothing")
	}

	// Locked, the app password is gone and the overview leaves them out.
	admin.do(t, http.MethodPost, "/v0/users/e2e-person/lock", nil, http.StatusOK)
	t.Cleanup(func() { admin.call(t, http.MethodPost, "/v0/users/e2e-person/unlock", nil) })
	if field(user(), "active") != false {
		t.Error("the list shows e2e-person active after the lock")
	}
	if gets(person) {
		t.Error("a locked person's app password still gets a token")
	}
	if slices.Contains(security("noSecondFactor"), any("e2e-person")) {
		t.Error("the security overview names a locked person")
	}
	admin.do(t, http.MethodPost, "/v0/users/e2e-person/unlock", nil, http.StatusOK)
	again := field(admin.do(t, http.MethodPost, "/v0/users/e2e-person/tokens", nil, http.StatusCreated), "token").(string)
	if !gets(&apiClient{tc: tc, username: "e2e-person", password: again}) {
		t.Error("an unlocked person's new app password gets no token")
	}

	// The reset link is mailed or handed over; handed over, it opens the
	// identity's invite flow.
	inv := admin.do(t, http.MethodPost, "/v0/users/e2e-person/invite", nil, http.StatusCreated)
	if link, _ := field(inv, "link").(string); link != "" {
		resp, err := tc.browser(t).Get(link)
		if err != nil {
			t.Fatal(err)
		}
		readBody(t, resp)
		if resp.StatusCode != http.StatusOK || resp.Request.URL.Host != tc.cfg.Host("auth") || !strings.Contains(resp.Request.URL.Path, "/if/flow/") {
			t.Errorf("the reset link led to %s (HTTP %d)", resp.Request.URL, resp.StatusCode)
		}
	} else if field(inv, "mailed") != true {
		t.Errorf("the reset link was neither mailed nor handed over: %v", inv)
	}

	// The login policy round-trips through the identity; a first password
	// shorter than the rules is refused.
	was := admin.do(t, http.MethodGet, "/v0/login-policy", nil, http.StatusOK)
	t.Cleanup(func() { admin.do(t, http.MethodPut, "/v0/login-policy", was, http.StatusOK) })
	admin.do(t, http.MethodPut, "/v0/login-policy", map[string]any{"secondFactorRequired": true, "passwordMinLength": 16}, http.StatusOK)
	if p := admin.do(t, http.MethodGet, "/v0/login-policy", nil, http.StatusOK); field(p, "secondFactorRequired") != true || field(p, "passwordMinLength") != float64(16) {
		t.Errorf("login policy read back as %v", p)
	}
	// Required, it asks a person without one to set it up at sign-in.
	if _, denied := tc.tryLogin(t, tc.browser(t), base+"/", "e2e-person", password); !strings.Contains(denied, "second factor") {
		t.Errorf("a sign-in without a second factor went on: %q", denied)
	}
	admin.do(t, http.MethodPost, "/v0/users", map[string]any{"username": "e2e-short", "name": "E2E short", "password": "e2e-Short-pw-1"}, http.StatusBadRequest)
	admin.do(t, http.MethodPut, "/v0/login-policy", was, http.StatusOK)

	// A department with a team; a team under a team and one without a
	// department are refused.
	for _, g := range []map[string]any{{"name": "e2e-dept", "kind": "department"}, {"name": "e2e-team", "kind": "team", "parent": "e2e-dept"}} {
		if code, body := admin.call(t, http.MethodPost, "/v0/groups", g); code != http.StatusCreated && code != http.StatusConflict {
			t.Fatalf("create %v: %d %v", g["name"], code, body)
		}
	}
	admin.do(t, http.MethodPost, "/v0/groups", map[string]any{"name": "e2e-subteam", "kind": "team", "parent": "e2e-team"}, http.StatusConflict)
	admin.do(t, http.MethodPost, "/v0/groups", map[string]any{"name": "e2e-loose-team", "kind": "team"}, http.StatusBadRequest)
	found := false
	for _, g := range admin.do(t, http.MethodGet, "/v0/groups", nil, http.StatusOK).([]any) {
		if field(g, "name") == "e2e-team" {
			found = field(g, "kind") == "team" && field(g, "parent") == "e2e-dept"
		}
	}
	if !found {
		t.Error("e2e-team is not listed as a team of e2e-dept")
	}
}
