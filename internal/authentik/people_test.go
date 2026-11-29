package authentik

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

func peopleAPI() *fakeAPI {
	api := newFakeAPI()
	api.objects["core/users/"] = []map[string]any{
		{"pk": 1, "username": "root", "is_superuser": true},
		{"pk": 2, "username": "cell-agent-ops", "type": "service_account"},
		{"pk": 7, "username": PlatformAccount, "is_superuser": true},
		{"pk": 9, "username": "alice", "name": "Alice", "email": "a@example.org", "type": "internal"},
	}
	return api
}

// Name and address change for people only; a field left out stays.
func TestUpdateUser(t *testing.T) {
	api := peopleAPI()
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()
	name := "Mallory"
	for user, want := range map[string]error{"root": ErrSuperuser, "cell-agent-ops": ErrNotPerson, PlatformAccount: ErrNotFound, "bob": ErrNotFound} {
		if _, err := c.UpdateUser(ctx, user, &name, nil); !errors.Is(err, want) {
			t.Errorf("updating %s: %v, want %v", user, err, want)
		}
	}
	for _, bad := range []string{"  ", "A\u0007"} {
		if _, err := c.UpdateUser(ctx, "alice", &bad, nil); !errors.Is(err, ErrInvalidName) {
			t.Errorf("name %q: %v", bad, err)
		}
	}
	for _, call := range api.calls {
		if strings.HasPrefix(call, "PATCH ") {
			t.Errorf("call reached authentik: %s", call)
		}
	}
	name = " Alice Brown "
	u, err := c.UpdateUser(ctx, "alice", &name, nil)
	if err != nil || u.Name != "Alice Brown" || u.Email != "a@example.org" {
		t.Fatalf("name change: %+v %v", u, err)
	}
	mail := "alice@example.org"
	if u, err = c.UpdateUser(ctx, "alice", nil, &mail); err != nil || u.Name != "Alice Brown" || u.Email != mail {
		t.Fatalf("mail change: %+v %v", u, err)
	}
}
