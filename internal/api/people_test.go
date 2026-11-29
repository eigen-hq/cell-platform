package api

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/eigen-hq/cell-platform/internal/authentik"
)

// fakePerson is the person guard of the adapter: akadmin is a superuser,
// cell-agent-ops a service account.
func (f *fakeIdentity) fakePerson(username string) (authentik.User, error) {
	switch username {
	case "akadmin":
		return authentik.User{}, fmt.Errorf("user %q: %w", username, authentik.ErrSuperuser)
	case "cell-agent-ops":
		return authentik.User{}, fmt.Errorf("user %q: %w", username, authentik.ErrNotPerson)
	}
	u, ok := f.users[username]
	if !ok {
		return u, fmt.Errorf("user %q: %w", username, authentik.ErrNotFound)
	}
	return u, nil
}

func (f *fakeIdentity) UpdateUser(_ context.Context, username string, name, email *string) (authentik.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, err := f.fakePerson(username)
	if err != nil {
		return u, err
	}
	if name != nil {
		if strings.TrimSpace(*name) == "" {
			return u, authentik.ErrInvalidName
		}
		u.Name = strings.TrimSpace(*name)
	}
	if email != nil {
		u.Email = strings.TrimSpace(*email)
	}
	f.users[username] = u
	return u, nil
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
		{"akadmin", "admin", map[string]any{"email": "x@example.org"}, 403},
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
