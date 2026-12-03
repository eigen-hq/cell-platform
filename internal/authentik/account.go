package authentik

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Account help for a person. Every call goes through person(): hidden
// accounts count as missing, machine accounts and superusers are refused.

// ErrLocked is returned for an invite of a locked person: the link would
// not sign them in.
var ErrLocked = errors.New("the account is locked; unlock it first")

// LockUser stops a person signing in and ends what is signed in already:
// sessions, tokens, app passwords and an open invite link. It is safe to
// repeat. An unlocked person signs in with the same password and second
// factor again; app passwords are made anew.
func (c *Client) LockUser(ctx context.Context, username string) (User, error) {
	u, err := c.person(ctx, username)
	if err != nil {
		return User{}, err
	}
	var out map[string]any
	if err := c.do(ctx, http.MethodPatch, fmt.Sprintf("core/users/%v/", u["pk"]), map[string]any{"is_active": false}, &out); err != nil {
		return User{}, err
	}
	if err := c.revokeInvite(ctx, u["uid"]); err != nil {
		return User{}, err
	}
	if err := c.RevokeAppPasswords(ctx, username); err != nil {
		return User{}, err
	}
	if _, err := c.endSessions(ctx, u["pk"]); err != nil {
		return User{}, err
	}
	return userFrom(out)
}

// CheckPerson changes nothing. It refuses an account as LockUser,
// ResetSecondFactor and RemoveUser do, so a caller can stop before it does
// anything else for that person.
func (c *Client) CheckPerson(ctx context.Context, username string) error {
	_, err := c.person(ctx, username)
	return err
}

// UnlockUser lets a locked person sign in again.
func (c *Client) UnlockUser(ctx context.Context, username string) (User, error) {
	u, err := c.person(ctx, username)
	if err != nil {
		return User{}, err
	}
	var out map[string]any
	if err := c.do(ctx, http.MethodPatch, fmt.Sprintf("core/users/%v/", u["pk"]), map[string]any{"is_active": true}, &out); err != nil {
		return User{}, err
	}
	return userFrom(out)
}

// EndSessions signs a person out everywhere: their sessions with the
// identity and the tokens apps and the console got for them. Apps keep
// their own sessions until those expire. It returns how many sessions
// ended.
func (c *Client) EndSessions(ctx context.Context, username string) (int, error) {
	u, err := c.person(ctx, username)
	if err != nil {
		return 0, err
	}
	return c.endSessions(ctx, u["pk"])
}

func (c *Client) endSessions(ctx context.Context, pk any) (int, error) {
	// Sessions end first, so none of them mints a token again.
	var res struct {
		Deleted int `json:"deleted"`
	}
	if err := c.do(ctx, http.MethodDelete, "core/authenticated_sessions/bulk_delete/?"+url.Values{"user_pks": {fmt.Sprint(pk)}}.Encode(), nil, &res); err != nil {
		return 0, err
	}
	if _, err := c.drainTokens(ctx, pk, nil); err != nil {
		return 0, err
	}
	return res.Deleted, nil
}

// drainTokens deletes a user's OAuth tokens, of one provider unless it is
// nil, and returns how many refresh tokens went. A refresh token can still
// rotate while its siblings are deleted, so the tokens are drained until a
// pass finds none.
func (c *Client) drainTokens(ctx context.Context, user, provider any) (int, error) {
	n := 0
	for range 5 {
		found := false
		for _, kind := range []string{"oauth2/refresh_tokens/", "oauth2/access_tokens/"} {
			tokens, err := c.tokens(ctx, kind, user, provider)
			if err != nil {
				return 0, err
			}
			for _, t := range tokens {
				found = true
				if kind == "oauth2/refresh_tokens/" {
					n++
				}
				if err := c.deleteGone(ctx, fmt.Sprintf("%s%v/", kind, t["pk"])); err != nil {
					return 0, err
				}
			}
		}
		if !found {
			return n, nil
		}
	}
	return 0, fmt.Errorf("user %v: new tokens keep appearing during sign-out; try again", user)
}

// tokens lists a user's OAuth tokens of a kind, of one provider unless it
// is nil. The filters are only a hint (see find): what comes back is
// checked.
func (c *Client) tokens(ctx context.Context, kind string, user, provider any) ([]map[string]any, error) {
	query := url.Values{"user": {fmt.Sprint(user)}}
	if provider != nil {
		query.Set("provider", fmt.Sprint(provider))
	}
	all, err := c.list(ctx, kind, query)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, t := range all {
		owner, _ := t["user"].(map[string]any)
		p, _ := t["provider"].(map[string]any)
		if owner == nil || fmt.Sprint(owner["pk"]) != fmt.Sprint(user) || provider != nil && (p == nil || fmt.Sprint(p["pk"]) != fmt.Sprint(provider)) {
			continue
		}
		out = append(out, t)
	}
	return out, nil
}

// AssistantSignIns counts a person's assistants signed in with a client:
// their refresh tokens for it that still work (E-140).
func (c *Client) AssistantSignIns(ctx context.Context, username, client string) (int, error) {
	user, provider, err := c.userAndProvider(ctx, username, client)
	if err != nil {
		return 0, err
	}
	tokens, err := c.tokens(ctx, "oauth2/refresh_tokens/", user, provider)
	n := 0
	for _, t := range tokens {
		if t["revoked"] != true && t["is_expired"] != true {
			n++
		}
	}
	return n, err
}

// SignOutAssistants ends a person's sign-ins with a client: its refresh
// and access tokens go, so every assistant must sign in again. The gateway
// checks tokens offline, so one already given out works until it expires
// (minutes). It returns how many refresh tokens went.
func (c *Client) SignOutAssistants(ctx context.Context, username, client string) (int, error) {
	user, provider, err := c.userAndProvider(ctx, username, client)
	if err != nil {
		return 0, err
	}
	return c.drainTokens(ctx, user, provider)
}

func (c *Client) userAndProvider(ctx context.Context, username, client string) (user, provider any, err error) {
	if user, err = c.userPK(ctx, username); err != nil {
		return nil, nil, err
	}
	provider, err = c.pk(ctx, "providers/oauth2/", url.Values{"name": {client}})
	return user, provider, err
}

// deviceKinds maps authentik's device models to their admin endpoints.
var deviceKinds = map[string]string{
	"duodevice": "duo", "emaildevice": "email", "endpointdevice": "endpoint", "smsdevice": "sms",
	"staticdevice": "static", "totpdevice": "totp", "webauthndevice": "webauthn",
}

// ResetSecondFactor deletes every second factor of a person (authenticator
// apps, security keys, recovery codes) and returns how many it deleted. The
// normal sign-in skips the second factor of someone who has none and also
// takes an app password as the password, so both end first: the password
// becomes a random one nobody knows and the app passwords go. Whoever holds
// the lost device may be signed in, so the sessions end too. All of it
// happens while the devices are still there: a failed step leaves them, so
// a retry runs every step again instead of stopping at "no device". The way back
// in is a reset link, which sets a new password; with a second factor
// required, the next sign-in sets up a new one.
// A person without a device keeps their password; nothing got weaker. A
// device of a kind this adapter does not know is an error with nothing
// changed: the person would keep a factor the admin believes gone.
func (c *Client) ResetSecondFactor(ctx context.Context, username string) (int, error) {
	u, err := c.person(ctx, username)
	if err != nil {
		return 0, err
	}
	var devices []map[string]any
	if err := c.do(ctx, http.MethodGet, "authenticators/admin/all/?"+url.Values{"user": {fmt.Sprint(u["pk"])}}.Encode(), nil, &devices); err != nil {
		return 0, err
	}
	var paths []string
	for _, d := range devices {
		model := strings.ToLower(fmt.Sprint(d["meta_model_name"]))
		kind, ok := deviceKinds[model[strings.LastIndex(model, ".")+1:]]
		if !ok {
			return 0, fmt.Errorf("authentik: second factor %v of %q has the unknown kind %q; nothing deleted", d["pk"], username, model)
		}
		paths = append(paths, fmt.Sprintf("authenticators/admin/%s/%v/", kind, d["pk"]))
	}
	if len(paths) == 0 {
		return 0, nil
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("core/users/%v/set_password/", u["pk"]), map[string]any{"password": rand.Text()}, nil); err != nil {
		return 0, err
	}
	if err := c.RevokeAppPasswords(ctx, username); err != nil {
		return 0, err
	}
	if _, err := c.endSessions(ctx, u["pk"]); err != nil {
		return 0, err
	}
	for _, p := range paths {
		if err := c.deleteGone(ctx, p); err != nil {
			return 0, err
		}
	}
	return len(paths), nil
}

// SecondFactors counts the confirmed second factors of each person, by
// username. Service accounts and hidden accounts are left out: they sign
// in with tokens, not with a second factor.
// ponytail: one call per person; a cell with hundreds of people would
// want them in parallel.
func (c *Client) SecondFactors(ctx context.Context) (map[string]int, error) {
	users, err := c.list(ctx, "core/users/", nil)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, u := range users {
		name := fmt.Sprint(u["username"])
		if internalUser(name) || serviceAccount(u) {
			continue
		}
		var devices []map[string]any
		if err := c.do(ctx, http.MethodGet, "authenticators/admin/all/?"+url.Values{"user": {fmt.Sprint(u["pk"])}}.Encode(), nil, &devices); err != nil {
			return nil, err
		}
		n := 0
		for _, d := range devices {
			// An endpoint device vouches for a machine, not for the person;
			// an unconfirmed one was never finished.
			if d["confirmed"] == true && !strings.HasSuffix(strings.ToLower(fmt.Sprint(d["meta_model_name"])), ".endpointdevice") {
				n++
			}
		}
		out[name] = n
	}
	return out, nil
}

// deleteGone deletes an object; one that is gone already counts as done.
func (c *Client) deleteGone(ctx context.Context, path string) error {
	err := c.do(ctx, http.MethodDelete, path, nil, nil)
	var ak *Error
	if errors.As(err, &ak) && ak.Status == http.StatusNotFound {
		return nil
	}
	return err
}
