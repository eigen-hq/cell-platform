package authentik

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func peopleAPI() *fakeAPI {
	api := newFakeAPI()
	api.objects["core/users/"] = []map[string]any{
		{"pk": 1, "username": "root", "is_superuser": true},
		{"pk": 2, "username": "cell-agent-ops", "type": "service_account"},
		{"pk": 7, "username": PlatformAccount, "is_superuser": true},
		{"pk": 9, "uid": "u9", "username": "alice", "name": "Alice", "email": "a@example.org", "type": "internal", "is_active": true},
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
	if err != nil || u.Name != "Alice Brown" || u.Email != "a@example.org" || !u.Active {
		t.Fatalf("name change: %+v %v", u, err)
	}
	mail := "alice@example.org"
	if u, err = c.UpdateUser(ctx, "alice", nil, &mail); err != nil || u.Name != "Alice Brown" || u.Email != mail {
		t.Fatalf("mail change: %+v %v", u, err)
	}
}

// accountAPI adds what the generic fake lacks: second factors, sessions,
// OAuth tokens and new passwords, whose filters it ignores like a server
// that drops them. It logs each delete and password, in order, and refuses
// every call whose path contains *fail. The first
// token deleted for alice rotates: her client gets a new pair meanwhile.
func accountAPI(api *fakeAPI, deleted *[]string, fail *string) http.Handler {
	tokens := map[string][]map[string]any{}
	for _, kind := range []string{"oauth2/access_tokens/", "oauth2/refresh_tokens/"} {
		tokens[kind] = []map[string]any{{"pk": 1, "user": map[string]any{"pk": 9}}, {"pk": 2, "user": map[string]any{"pk": 10}}}
	}
	rotated := false
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v3/")
		if *fail != "" && strings.Contains(path, *fail) {
			http.Error(w, `{"detail":"no"}`, http.StatusBadRequest)
			return
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/set_password/"):
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body["password"]) < 20 {
				http.Error(w, `{"detail":"no"}`, http.StatusBadRequest)
				return
			}
			*deleted = append(*deleted, path)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && path == "authenticators/admin/all/":
			if r.URL.Query().Get("user") != "9" {
				_ = json.NewEncoder(w).Encode([]any{})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"pk": "3", "meta_model_name": "authentik_stages_authenticator_totp.totpdevice"},
				{"pk": "4", "meta_model_name": "authentik_stages_authenticator_static.staticdevice"},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(path, "oauth2/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"results": tokens[path]})
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "oauth2/"):
			trimmed := strings.TrimSuffix(path, "/")
			i := strings.LastIndex(trimmed, "/")
			kind, id := trimmed[:i+1], trimmed[i+1:]
			tokens[kind] = slices.DeleteFunc(tokens[kind], func(t map[string]any) bool { return fmt.Sprint(t["pk"]) == id })
			if !rotated {
				rotated = true
				for _, k := range []string{"oauth2/access_tokens/", "oauth2/refresh_tokens/"} {
					tokens[k] = append(tokens[k], map[string]any{"pk": 6, "user": map[string]any{"pk": 9}})
				}
			}
			*deleted = append(*deleted, path)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && path == "core/authenticated_sessions/bulk_delete/":
			*deleted = append(*deleted, path+"?"+r.URL.RawQuery)
			_ = json.NewEncoder(w).Encode(map[string]int{"deleted": 2})
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "authenticators/"):
			*deleted = append(*deleted, path)
			w.WriteHeader(http.StatusNoContent)
		default:
			api.ServeHTTP(w, r)
		}
	})
}

// Lock ends everything signed in and refuses an invite; unlock restores
// sign-in. The guards hold for every call.
func TestAccountHelp(t *testing.T) {
	api := peopleAPI()
	alice := api.objects["core/users/"][3]
	api.objects["core/users/"] = append(api.objects["core/users/"], map[string]any{"pk": 10, "uid": "u10", "username": "bob", "type": "internal", "is_active": true})
	api.objects["core/tokens/"] = []map[string]any{
		{"pk": "app-1", "identifier": "app-1", "intent": "app_password", "user": 9, "user__username": "alice"},
	}
	var deleted []string
	fail := "set_password"
	srv := httptest.NewServer(accountAPI(api, &deleted, &fail))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client(), PublicURL: "https://auth.example.test"}
	ctx := context.Background()

	for user, want := range map[string]error{"root": ErrSuperuser, "cell-agent-ops": ErrNotPerson, PlatformAccount: ErrNotFound} {
		if _, err := c.LockUser(ctx, user); !errors.Is(err, want) {
			t.Errorf("locking %s: %v", user, err)
		}
		if _, err := c.ResetSecondFactor(ctx, user); !errors.Is(err, want) {
			t.Errorf("second factor of %s: %v", user, err)
		}
		if _, err := c.EndSessions(ctx, user); !errors.Is(err, want) {
			t.Errorf("sessions of %s: %v", user, err)
		}
		if err := c.CheckPerson(ctx, user); !errors.Is(err, want) {
			t.Errorf("checking %s: %v", user, err)
		}
	}
	if err := c.CheckPerson(ctx, "alice"); err != nil {
		t.Errorf("checking alice: %v", err)
	}
	if len(deleted) > 0 {
		t.Fatalf("refused calls deleted %v", deleted)
	}

	// Sessions end first; the pair rotated meanwhile goes too, and another
	// person's tokens stay.
	n, err := c.EndSessions(ctx, "alice")
	if err != nil || n != 2 ||
		strings.Join(deleted, " ") != "core/authenticated_sessions/bulk_delete/?user_pks=9 oauth2/refresh_tokens/1/ oauth2/access_tokens/1/ oauth2/access_tokens/6/ oauth2/refresh_tokens/6/" {
		t.Fatalf("sessions: %d %v %v", n, err, deleted)
	}
	deleted = nil

	// The password ends before the devices: a failure in between must not
	// leave the password alone to sign in.
	if _, err := c.ResetSecondFactor(ctx, "alice"); err == nil || len(deleted) > 0 {
		t.Fatalf("a failed new password: %v, deleted %v", err, deleted)
	}
	fail = ""
	if n, err := c.ResetSecondFactor(ctx, "bob"); err != nil || n != 0 || len(deleted) > 0 {
		t.Fatalf("a person without a second factor keeps the password: %d %v %v", n, err, deleted)
	}
	// Whoever holds the lost device may be signed in: the sessions end
	// too, before a device goes, so a failed sign-out leaves the devices
	// and the retry runs every step again.
	fail = "bulk_delete"
	if _, err := c.ResetSecondFactor(ctx, "alice"); err == nil || strings.Join(deleted, " ") != "core/users/9/set_password/" {
		t.Fatalf("a failed sign-out: %v, deleted %v", err, deleted)
	}
	fail, deleted = "", nil
	n, err = c.ResetSecondFactor(ctx, "alice")
	if err != nil || n != 2 || strings.Join(deleted, " ") != "core/users/9/set_password/ core/authenticated_sessions/bulk_delete/?user_pks=9 authenticators/admin/totp/3/ authenticators/admin/static/4/" {
		t.Fatalf("second factor reset: %d %v %v", n, err, deleted)
	}
	// The sign-in takes an app password as the password: they go too.
	if len(api.objects["core/tokens/"]) != 0 {
		t.Fatalf("app passwords survive the second factor reset: %v", api.objects["core/tokens/"])
	}
	api.objects["core/tokens/"] = []map[string]any{
		{"pk": "app-2", "identifier": "app-2", "intent": "app_password", "user": 9, "user__username": "alice"},
	}

	u, err := c.LockUser(ctx, "alice")
	if err != nil || u.Active || alice["is_active"] != false {
		t.Fatalf("lock: %+v %v", u, err)
	}
	if len(api.objects["core/tokens/"]) != 0 {
		t.Errorf("app passwords survive the lock: %v", api.objects["core/tokens/"])
	}
	if _, err := c.InviteUser(ctx, "alice", time.Hour); !errors.Is(err, ErrLocked) {
		t.Errorf("invite of a locked person: %v", err)
	}
	if u, err = c.UnlockUser(ctx, "alice"); err != nil || !u.Active {
		t.Fatalf("unlock: %+v %v", u, err)
	}
}

// Only finished second factors of people count: an unconfirmed device was
// never set up, an endpoint device vouches for a machine.
func TestSecondFactors(t *testing.T) {
	api := peopleAPI()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/authenticators/admin/all/" {
			api.ServeHTTP(w, r)
			return
		}
		devices := []map[string]any{}
		if r.URL.Query().Get("user") == "9" {
			devices = []map[string]any{
				{"pk": "3", "meta_model_name": "authentik_stages_authenticator_totp.totpdevice", "confirmed": true},
				{"pk": "4", "meta_model_name": "authentik_stages_authenticator_totp.totpdevice", "confirmed": false},
				{"pk": "5", "meta_model_name": "authentik_endpoints.EndpointDevice", "confirmed": true},
			}
		}
		_ = json.NewEncoder(w).Encode(devices)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	got, err := c.SecondFactors(context.Background())
	if err != nil || fmt.Sprint(got) != "map[alice:1 root:0]" {
		t.Fatalf("second factors: %v %v", got, err)
	}
}

// A person sees and ends their assistants' sign-ins with the gateway's
// client; other clients' tokens and other people's stay. The token lists
// ignore their filters, like a server that drops them.
func TestAssistantSignIns(t *testing.T) {
	api := peopleAPI()
	api.objects["providers/oauth2/"] = []map[string]any{{"pk": 4, "name": "cell-api"}, {"pk": 5, "name": "cell-mcp"}}
	token := func(pk, user, provider int, more ...any) map[string]any {
		t := map[string]any{"pk": pk, "user": map[string]any{"pk": user}, "provider": map[string]any{"pk": provider}}
		for i := 0; i < len(more); i += 2 {
			t[more[i].(string)] = more[i+1]
		}
		return t
	}
	tokens := map[string][]map[string]any{
		"oauth2/refresh_tokens/": {token(1, 9, 5), token(2, 9, 5, "revoked", true), token(3, 9, 5, "is_expired", true), token(4, 9, 4), token(5, 10, 5)},
		"oauth2/access_tokens/":  {token(6, 9, 5), token(7, 9, 4)},
	}
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v3/")
		kind := path[:strings.LastIndex(strings.TrimSuffix(path, "/"), "/")+1]
		switch {
		case r.Method == http.MethodGet && tokens[path] != nil:
			_ = json.NewEncoder(w).Encode(map[string]any{"results": tokens[path]})
		case r.Method == http.MethodDelete && tokens[kind] != nil:
			id := strings.TrimSuffix(strings.TrimPrefix(path, kind), "/")
			tokens[kind] = slices.DeleteFunc(tokens[kind], func(t map[string]any) bool { return fmt.Sprint(t["pk"]) == id })
			deleted = append(deleted, path)
			w.WriteHeader(http.StatusNoContent)
		default:
			api.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()
	if n, err := c.AssistantSignIns(ctx, "alice", "cell-mcp"); err != nil || n != 1 {
		t.Fatalf("sign-ins: %d %v", n, err)
	}
	if _, err := c.SignOutAssistants(ctx, PlatformAccount, "cell-mcp"); !errors.Is(err, ErrNotFound) {
		t.Errorf("platform account: %v", err)
	}
	n, err := c.SignOutAssistants(ctx, "alice", "cell-mcp")
	if err != nil || n != 3 || strings.Join(deleted, " ") != "oauth2/refresh_tokens/1/ oauth2/refresh_tokens/2/ oauth2/refresh_tokens/3/ oauth2/access_tokens/6/" {
		t.Fatalf("sign-out: %d %v %v", n, err, deleted)
	}
	if n, err := c.AssistantSignIns(ctx, "alice", "cell-mcp"); err != nil || n != 0 {
		t.Errorf("after sign-out: %d %v", n, err)
	}
}
