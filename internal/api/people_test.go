package api

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/eigen-hq/eigen-platform/internal/keycloak"
)

// fakePerson is the person guard of the adapter: admin is a superuser,
// cell-agent-ops a service account.
func (f *fakeIdentity) fakePerson(username string) (keycloak.User, error) {
	switch username {
	case "admin":
		return keycloak.User{}, fmt.Errorf("user %q: %w", username, keycloak.ErrSuperuser)
	case "cell-agent-ops":
		return keycloak.User{}, fmt.Errorf("user %q: %w", username, keycloak.ErrNotPerson)
	}
	u, ok := f.users[username]
	if !ok {
		return u, fmt.Errorf("user %q: %w", username, keycloak.ErrNotFound)
	}
	if u.Superuser {
		return keycloak.User{}, fmt.Errorf("user %q: %w", username, keycloak.ErrSuperuser)
	}
	return u, nil
}

func (f *fakeIdentity) CheckPerson(_ context.Context, username string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, err := f.fakePerson(username)
	return err
}

func (f *fakeIdentity) UpdateUser(_ context.Context, username string, name, email *string) (keycloak.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, err := f.fakePerson(username)
	if err != nil {
		return u, err
	}
	if name != nil {
		if strings.TrimSpace(*name) == "" {
			return u, keycloak.ErrInvalidName
		}
		u.Name = strings.TrimSpace(*name)
	}
	if email != nil {
		u.Email = strings.TrimSpace(*email)
	}
	f.users[username] = u
	return u, nil
}

func (f *fakeIdentity) setActive(username string, active bool) (keycloak.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, err := f.fakePerson(username)
	if err != nil {
		return u, err
	}
	u.Active = active
	f.users[username] = u
	return u, nil
}

func (f *fakeIdentity) LockUser(_ context.Context, username string) (keycloak.User, error) {
	return f.setActive(username, false)
}

func (f *fakeIdentity) UnlockUser(_ context.Context, username string) (keycloak.User, error) {
	u, err := f.setActive(username, true)
	if err == nil {
		f.mu.Lock()
		u.Removed, u.DropMailbox = nil, false
		f.users[username] = u
		f.mu.Unlock()
	}
	return u, err
}

// RemoveLater keeps the first time, as the adapter does.
func (f *fakeIdentity) RemoveLater(_ context.Context, username string, at time.Time, dropMailbox bool) (keycloak.User, error) {
	u, err := f.setActive(username, false)
	if err != nil {
		return u, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if u.Removed == nil {
		u.Removed = &at
	}
	u.DropMailbox = u.DropMailbox || dropMailbox
	f.users[username] = u
	return u, nil
}

func (f *fakeIdentity) EndSessions(_ context.Context, username string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, err := f.fakePerson(username)
	return 3, err
}

func (f *fakeIdentity) ResetSecondFactor(_ context.Context, username string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, err := f.fakePerson(username)
	return 2, err
}

func (f *fakeIdentity) SecondFactors(context.Context) (map[string]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for name := range f.users {
		out[name] = f.factors[name]
	}
	return out, nil
}

func (f *fakeIdentity) LoginPolicy(context.Context) (keycloak.LoginPolicy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.policy, nil
}

func (f *fakeIdentity) SetLoginPolicy(_ context.Context, p keycloak.LoginPolicy) (keycloak.LoginPolicy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policy = p
	return p, nil
}

// The login policy is for admins; both settings are required and the
// length has a floor and a ceiling.
func TestLoginPolicy(t *testing.T) {
	h := newHarness(t)
	for _, caller := range []string{"viewer", "agent"} {
		if code, _ := h.do("GET", "/v0/login-policy", caller, nil); code != 403 {
			t.Errorf("%s reads: %d", caller, code)
		}
		if code, _ := h.do("PUT", "/v0/login-policy", caller, map[string]any{"secondFactorRequired": true, "passwordMinLength": 12}); code != 403 {
			t.Errorf("%s changes: %d", caller, code)
		}
	}
	for _, bad := range []map[string]any{
		{"secondFactorRequired": true},
		{"passwordMinLength": 12},
		{"secondFactorRequired": true, "passwordMinLength": 7},
		{"secondFactorRequired": true, "passwordMinLength": 129},
	} {
		if code, _ := h.do("PUT", "/v0/login-policy", "admin", bad); code != 400 {
			t.Errorf("%v: %d, want 400", bad, code)
		}
	}
	if code, body := h.do("PUT", "/v0/login-policy", "admin", map[string]any{"secondFactorRequired": true, "passwordMinLength": 16}); code != 200 {
		t.Fatalf("change: %d %v", code, body)
	}
	code, body := h.do("GET", "/v0/login-policy", "admin", nil)
	if want := map[string]any{"secondFactorRequired": true, "passwordMinLength": 16.0}; code != 200 || fmt.Sprint(body) != fmt.Sprint(want) {
		t.Fatalf("read back: %d %v", code, body)
	}
}

// The security overview names active admins, people without a second
// factor and accounts unused for 90 days; locked accounts and machine
// accounts are left out of the people findings.
func TestSecurity(t *testing.T) {
	h := newHarness(t)
	for _, u := range []string{"alice", "bob", "carol", "dave"} {
		h.do("POST", "/v0/users", "admin", map[string]any{"username": u, "name": u})
	}
	f := h.server.Identity.(*fakeIdentity)
	delete(f.users, "admin-user") // the harness's requester
	now := h.server.now()
	recent, old := now.Add(-24*time.Hour), now.Add(-100*24*time.Hour)
	f.mu.Lock()
	f.factors = map[string]int{"alice": 1, "dave": 2, "root": 1}
	for name, set := range map[string]func(*keycloak.User){
		"alice": func(u *keycloak.User) { u.Groups, u.Joined, u.LastLogin = []string{GroupAdmins}, old, &recent },
		"bob":   func(u *keycloak.User) { u.Joined, u.LastLogin = old, &old },
		"carol": func(u *keycloak.User) { u.Joined, u.Active = old, false },
		"dave":  func(u *keycloak.User) { u.Joined = recent },
	} {
		u := f.users[name]
		set(&u)
		f.users[name] = u
	}
	f.users["root"] = keycloak.User{Username: "root", Active: true, Superuser: true, Joined: recent}
	f.mu.Unlock()

	if code, _ := h.do("GET", "/v0/security", "viewer", nil); code != 403 {
		t.Errorf("viewer: %d, want 403", code)
	}
	code, body := h.do("GET", "/v0/security", "admin", nil)
	want := map[string]any{"dormantAfterDays": 90.0, "admins": []any{"alice", "root"}, "noSecondFactor": []any{"bob"}, "dormant": []any{"bob"}}
	if code != 200 || fmt.Sprint(body) != fmt.Sprint(want) {
		t.Fatalf("security: %d %v, want %v", code, body, want)
	}
}

// Account help is for admins, never on oneself, and a locked person gets
// no reset link.
func TestAccountHelp(t *testing.T) {
	h := newHarness(t)
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "alice", "name": "Alice"})
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "admin-user", "name": "Admin"})
	for _, a := range []struct{ method, path string }{
		{"POST", "lock"}, {"POST", "unlock"}, {"DELETE", "sessions"}, {"DELETE", "authenticators"},
	} {
		for _, c := range []struct {
			user, caller string
			want         int
		}{
			{"alice", "viewer", 403},
			{"alice", "agent", 403},
			{"admin", "admin", 403},
			{"cell-agent-ops", "admin", 400},
			{"bob", "admin", 404},
		} {
			if code, body := h.do(a.method, "/v0/users/"+c.user+"/"+a.path, c.caller, nil); code != c.want {
				t.Errorf("%s %s of %s: %d %v, want %d", c.caller, a.path, c.user, code, body, c.want)
			}
		}
		if a.path != "unlock" {
			if code, _ := h.do(a.method, "/v0/users/admin-user/"+a.path, "admin", nil); code != 400 {
				t.Errorf("%s on oneself: %d, want 400", a.path, code)
			}
		}
	}
	if code, body := h.do("DELETE", "/v0/users/alice/sessions", "admin", nil); code != 200 || field(body, "ended") != 3.0 {
		t.Errorf("end sessions: %d %v", code, body)
	}
	if code, body := h.do("DELETE", "/v0/users/alice/authenticators", "admin", nil); code != 200 || field(body, "removed") != 2.0 {
		t.Errorf("second factor reset: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/users/alice/lock", "admin", nil); code != 200 || field(body, "active") != false {
		t.Fatalf("lock: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/users/alice/invite", "admin", nil); code != 409 {
		t.Errorf("reset link for a locked person: %d %v, want 409", code, body)
	}
	if code, body := h.do("POST", "/v0/users/alice/unlock", "admin", nil); code != 200 || field(body, "active") != true {
		t.Fatalf("unlock: %d %v", code, body)
	}
}

func TestUpdateUser(t *testing.T) {
	h := newHarness(t)
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "alice", "name": "Alice", "email": "a@example.org"})
	for _, c := range []struct {
		user, caller string
		body         map[string]any
		want         int
	}{
		{"alice", "viewer", map[string]any{"name": "Eve"}, 403},
		{"alice", "agent", map[string]any{"name": "Eve"}, 403},
		{"alice", "admin", map[string]any{}, 400},
		{"alice", "admin", map[string]any{"name": " "}, 400},
		{"alice", "admin", map[string]any{"role": "admin"}, 400},
		{"admin", "admin", map[string]any{"email": "x@example.org"}, 403},
		{"cell-agent-ops", "admin", map[string]any{"name": "Ops"}, 400},
		{"bob", "admin", map[string]any{"name": "Bob"}, 404},
	} {
		if code, body := h.do("PATCH", "/v0/users/"+c.user, c.caller, c.body); code != c.want {
			t.Errorf("%s changes %s with %v: %d %v, want %d", c.caller, c.user, c.body, code, body, c.want)
		}
	}
	code, body := h.do("PATCH", "/v0/users/alice", "admin", map[string]any{"name": "Alice Brown"})
	if code != 200 || field(body, "name") != "Alice Brown" || field(body, "email") != "a@example.org" {
		t.Fatalf("name change: %d %v", code, body)
	}
	code, body = h.do("PATCH", "/v0/users/alice", "admin", map[string]any{"email": ""})
	if code != 200 || field(body, "name") != "Alice Brown" || field(body, "email") != nil {
		t.Fatalf("address taken away: %d %v", code, body)
	}
}
