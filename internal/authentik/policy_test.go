package authentik

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// The policy is read back from the identity; a required second factor
// needs the invite's setup stages, and a first password the rules.
func TestLoginPolicy(t *testing.T) {
	api := newFakeAPI()
	stage := map[string]any{"pk": "s-mfa", "name": "default-authentication-mfa-validation", "not_configured_action": "skip"}
	rules := map[string]any{"pk": "p-rules", "name": "cell-password-rules", "length_min": 12}
	api.objects["stages/authenticator/validate/"] = []map[string]any{stage}
	api.objects["policies/password/"] = []map[string]any{rules}
	api.objects["stages/authenticator/totp/"] = []map[string]any{{"pk": "s-totp", "name": "cell-invite-totp"}}
	api.objects["stages/authenticator/webauthn/"] = []map[string]any{}
	api.objects["core/users/"] = []map[string]any{}
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()

	if p, err := c.LoginPolicy(ctx); err != nil || p != (LoginPolicy{PasswordMinLength: 12}) {
		t.Fatalf("policy: %+v %v", p, err)
	}
	// Without a way to set one up, a required second factor would lock out
	// everyone who has none: nothing changes.
	if _, err := c.SetLoginPolicy(ctx, LoginPolicy{SecondFactorRequired: true, PasswordMinLength: 14}); err == nil {
		t.Fatal("required without the setup stages")
	}
	for _, call := range api.calls {
		if strings.HasPrefix(call, "PATCH ") {
			t.Fatalf("a refused change reached authentik: %s", call)
		}
	}
	api.objects["stages/authenticator/webauthn/"] = []map[string]any{{"pk": "s-webauthn", "name": "cell-invite-webauthn"}}
	if _, err := c.SetLoginPolicy(ctx, LoginPolicy{SecondFactorRequired: true, PasswordMinLength: 14}); err != nil {
		t.Fatal(err)
	}
	if stage["not_configured_action"] != "configure" || fmt.Sprint(stage["configuration_stages"]) != "[s-totp s-webauthn]" ||
		rules["length_min"] != 14.0 || rules["error_message"] != "Use at least 14 characters." {
		t.Fatalf("stage %v, rules %v", stage, rules)
	}
	if p, err := c.LoginPolicy(ctx); err != nil || p != (LoginPolicy{SecondFactorRequired: true, PasswordMinLength: 14}) {
		t.Fatalf("policy read back: %+v %v", p, err)
	}

	// The API sets a first password without the identity's rules: the
	// adapter applies the length, in characters, before anything is made.
	api.calls = nil
	if _, err := c.CreateUser(ctx, User{Username: "bob", Name: "Bob"}, strings.Repeat("ü", 13)); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("a short first password: %v", err)
	}
	for _, call := range api.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Fatalf("a refused person reached authentik: %s", call)
		}
	}
	if err := c.checkPassword(ctx, strings.Repeat("ü", 14)); err != nil {
		t.Fatalf("14 characters: %v", err)
	}
	// authentik stores the password without the spaces around it.
	for _, space := range []string{" ", "\u3000", "\x1c", "\x1f"} {
		if err := c.checkPassword(ctx, strings.Repeat(space, 13)+"x"); !errors.Is(err, ErrWeakPassword) {
			t.Fatalf("%q around one character: %v", space, err)
		}
	}

	if _, err := c.SetLoginPolicy(ctx, LoginPolicy{PasswordMinLength: 14}); err != nil || stage["not_configured_action"] != "skip" {
		t.Fatalf("optional again: %v %v", err, stage)
	}
}

// A cell asks for a second factor until an admin decides otherwise; what an
// admin decided stays across restarts of the API.
func TestEnsureLoginPolicy(t *testing.T) {
	api := newFakeAPI()
	stage := map[string]any{"pk": "s-mfa", "name": "default-authentication-mfa-validation", "not_configured_action": "skip", "configuration_stages": []any{}}
	rules := map[string]any{"pk": "p-rules", "name": "cell-password-rules", "length_min": 12}
	api.objects["stages/authenticator/validate/"] = []map[string]any{stage}
	api.objects["policies/password/"] = []map[string]any{rules}
	api.objects["stages/authenticator/totp/"] = []map[string]any{{"pk": "s-totp", "name": "cell-invite-totp"}}
	api.objects["stages/authenticator/webauthn/"] = []map[string]any{{"pk": "s-webauthn", "name": "cell-invite-webauthn"}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()

	if err := c.EnsureLoginPolicy(ctx); err != nil {
		t.Fatal(err)
	}
	if p, err := c.LoginPolicy(ctx); err != nil || p != (LoginPolicy{SecondFactorRequired: true, PasswordMinLength: 12}) {
		t.Fatalf("a new cell: %+v %v", p, err)
	}
	if _, err := c.SetLoginPolicy(ctx, LoginPolicy{PasswordMinLength: 12}); err != nil {
		t.Fatal(err)
	}
	if err := c.EnsureLoginPolicy(ctx); err != nil {
		t.Fatal(err)
	}
	if p, err := c.LoginPolicy(ctx); err != nil || p.SecondFactorRequired {
		t.Fatalf("turned off, then the API restarted: %+v %v", p, err)
	}
}

// Two changes at once end as one of them, never a mix: the first is held
// after its rules are written while the second runs.
func TestLoginPolicyConcurrent(t *testing.T) {
	api := newFakeAPI()
	stage := map[string]any{"pk": "s-mfa", "name": "default-authentication-mfa-validation", "not_configured_action": "skip"}
	rules := map[string]any{"pk": "p-rules", "name": "cell-password-rules", "length_min": 12}
	api.objects["stages/authenticator/validate/"] = []map[string]any{stage}
	api.objects["policies/password/"] = []map[string]any{rules}
	api.objects["stages/authenticator/totp/"] = []map[string]any{{"pk": "s-totp", "name": "cell-invite-totp"}}
	api.objects["stages/authenticator/webauthn/"] = []map[string]any{{"pk": "s-webauthn", "name": "cell-invite-webauthn"}}
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(w, r)
		if r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "policies/password/") {
			once.Do(func() { close(held); <-release })
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()}
	ctx := context.Background()

	first, second := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := c.SetLoginPolicy(ctx, LoginPolicy{SecondFactorRequired: true, PasswordMinLength: 16})
		first <- err
	}()
	<-held
	go func() {
		_, err := c.SetLoginPolicy(ctx, LoginPolicy{PasswordMinLength: 12})
		second <- err
	}()
	select { // without the lock the second finishes here
	case err := <-second:
		second <- err
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	for _, done := range []chan error{first, second} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	p, err := c.LoginPolicy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p != (LoginPolicy{SecondFactorRequired: true, PasswordMinLength: 16}) && p != (LoginPolicy{PasswordMinLength: 12}) {
		t.Fatalf("a mix of two changes: %+v", p)
	}
}
