package keycloak

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Account help for a person. Every call goes through person(): hidden
// accounts count as missing, machine accounts and superusers are refused.

// ErrLocked is returned for an invite of a locked person: the link would
// not sign them in.
var ErrLocked = errors.New("the account is locked; unlock it first")

// LockUser stops a person signing in and ends what is signed in already:
// sessions, tokens, assistants' sign-ins and an open invite link (Keycloak
// refuses the link of a disabled account). It is safe to repeat. An
// unlocked person signs in with the same password and second factor again.
func (c *Client) LockUser(ctx context.Context, username string) (User, error) {
	u, err := c.person(ctx, username)
	if err != nil {
		return User{}, err
	}
	if err := c.update(ctx, u.ID, func(rep map[string]any) {
		// A mark on an account someone enabled in the identity itself is
		// stale: this lock is no removal (E-271).
		if attrs, _ := rep["attributes"].(map[string]any); attrs != nil && rep["enabled"] != false {
			delete(attrs, removedAttr)
			delete(attrs, dropMailboxAttr)
		}
		rep["enabled"] = false
	}); err != nil {
		return User{}, err
	}
	if err := c.signOut(ctx, u.ID, true); err != nil {
		return User{}, err
	}
	return c.one(ctx, u.ID)
}

// RemoveLater locks a person as LockUser does and marks them removed at at,
// in one write, so no account is marked and active. A person removed
// already keeps the first time (E-271). dropMailbox marks their mailbox to
// go with them; a later removal can add the mark, not take it (E-272).
func (c *Client) RemoveLater(ctx context.Context, username string, at time.Time, dropMailbox bool) (User, error) {
	u, err := c.person(ctx, username)
	if err != nil {
		return User{}, err
	}
	if err := c.update(ctx, u.ID, func(rep map[string]any) {
		attrs, _ := rep["attributes"].(map[string]any)
		if attrs == nil {
			attrs = map[string]any{}
		}
		if _, marked := attrs[removedAttr]; !marked || rep["enabled"] != false {
			attrs[removedAttr] = []string{at.UTC().Format(time.RFC3339)}
			delete(attrs, dropMailboxAttr)
		}
		if dropMailbox {
			attrs[dropMailboxAttr] = []string{"true"}
		}
		rep["attributes"], rep["enabled"] = attrs, false
	}); err != nil {
		return User{}, err
	}
	if err := c.signOut(ctx, u.ID, true); err != nil {
		return User{}, err
	}
	return c.one(ctx, u.ID)
}

// UnlockUser lets a locked person sign in again; a removed person is
// restored, in the same write (E-271). An invite from before works as it
// would after an unlock; a new one replaces it.
func (c *Client) UnlockUser(ctx context.Context, username string) (User, error) {
	u, err := c.person(ctx, username)
	if err != nil {
		return User{}, err
	}
	if len(u.Attributes[removedAttr]) > 0 {
		// A removal whose sign-out failed left sessions: they end before
		// the account opens again.
		if err := c.signOut(ctx, u.ID, true); err != nil {
			return User{}, err
		}
	}
	if err := c.update(ctx, u.ID, func(rep map[string]any) {
		if attrs, _ := rep["attributes"].(map[string]any); attrs != nil {
			delete(attrs, removedAttr)
			delete(attrs, dropMailboxAttr)
		}
		rep["enabled"] = true
	}); err != nil {
		return User{}, err
	}
	return c.one(ctx, u.ID)
}

type session struct {
	Clients map[string]string `json:"clients"`
}

// signOut ends every session of an account and makes its tokens fail:
// logout also sets the account's not-before, so access tokens issued
// before stop passing introspection. With consents, the grants of
// assistants (offline tokens) go too.
func (c *Client) signOut(ctx context.Context, id string, consents bool) error {
	if consents {
		var cs []struct {
			ClientID string `json:"clientId"`
		}
		if err := c.do(ctx, http.MethodGet, "users/"+id+"/consents", nil, &cs); err != nil {
			return err
		}
		for _, k := range cs {
			if err := c.deleteGone(ctx, "users/"+id+"/consents/"+esc(k.ClientID)); err != nil {
				return err
			}
		}
	}
	return c.do(ctx, http.MethodPost, "users/"+id+"/logout", nil, nil)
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
	var ss []session
	if err := c.do(ctx, http.MethodGet, "users/"+u.ID+"/sessions", nil, &ss); err != nil {
		return 0, err
	}
	return len(ss), c.signOut(ctx, u.ID, false)
}

// AssistantSignIns counts a person's assistants signed in with a client
// (E-140): their sessions with it, offline ones (refresh tokens that
// outlive the sign-in) included.
func (c *Client) AssistantSignIns(ctx context.Context, username, client string) (int, error) {
	u, err := c.user(ctx, username)
	if err != nil {
		return 0, err
	}
	id, err := c.clientID(ctx, client)
	if err != nil || id == "" {
		return 0, err
	}
	var online, offline []session
	if err := c.do(ctx, http.MethodGet, "users/"+u.ID+"/sessions", nil, &online); err != nil {
		return 0, err
	}
	if err := c.do(ctx, http.MethodGet, "users/"+u.ID+"/offline-sessions/"+id, nil, &offline); err != nil {
		return 0, err
	}
	n := len(offline)
	for _, s := range online {
		if _, ok := s.Clients[id]; ok {
			n++
		}
	}
	return n, nil
}

// SignOutAssistants ends a person's sign-ins with a client: Keycloak drops
// the consent, the offline tokens and the client's sessions, so every
// assistant must sign in again. The gateway checks tokens offline, so one
// already given out works until it expires (minutes). It returns how many
// sign-ins ended.
func (c *Client) SignOutAssistants(ctx context.Context, username, client string) (int, error) {
	n, err := c.AssistantSignIns(ctx, username, client)
	if err != nil {
		return 0, err
	}
	u, err := c.user(ctx, username)
	if err != nil {
		return 0, err
	}
	return n, c.deleteGone(ctx, "users/"+u.ID+"/consents/"+esc(client))
}

type credential struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

// factors are an account's second factors: every credential but the
// password (authenticator apps, security keys, recovery codes).
func (c *Client) factors(ctx context.Context, id string) ([]credential, error) {
	var cs []credential
	if err := c.do(ctx, http.MethodGet, "users/"+id+"/credentials", nil, &cs); err != nil {
		return nil, err
	}
	out := cs[:0]
	for _, k := range cs {
		if k.Type != "password" {
			out = append(out, k)
		}
	}
	return out, nil
}

// ResetSecondFactor deletes every second factor of a person and returns
// how many it deleted. The sign-in skips the second factor of someone who
// has none, so the password goes first: it becomes a random one nobody
// knows. Whoever holds the lost device may be signed in, so the sessions
// end too. All of it happens while the factors are still there: a failed
// step leaves them, so a retry runs every step again. The way back in is
// an invite, which sets a new password; with a second factor required, the
// next sign-in sets up a new one. A person without a factor keeps their
// password; nothing got weaker.
func (c *Client) ResetSecondFactor(ctx context.Context, username string) (int, error) {
	u, err := c.person(ctx, username)
	if err != nil {
		return 0, err
	}
	fs, err := c.factors(ctx, u.ID)
	if err != nil || len(fs) == 0 {
		return 0, err
	}
	if err := c.setPassword(ctx, u.ID, rand.Text()+rand.Text(), false); err != nil {
		return 0, err
	}
	if err := c.signOut(ctx, u.ID, true); err != nil {
		return 0, err
	}
	for _, f := range fs {
		if err := c.deleteGone(ctx, "users/"+u.ID+"/credentials/"+f.ID); err != nil {
			return 0, err
		}
	}
	return len(fs), nil
}

// SecondFactors counts the second factors of each person, by username.
// Service accounts and hidden accounts are left out: they sign in without
// one. ponytail: one call per person; a cell with hundreds of people would
// want them in parallel.
func (c *Client) SecondFactors(ctx context.Context) (map[string]int, error) {
	users, err := c.users(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, u := range users {
		if u.machine() {
			continue
		}
		fs, err := c.factors(ctx, u.ID)
		if err != nil {
			return nil, err
		}
		out[u.Username] = len(fs)
	}
	return out, nil
}

// Invite is what an invite did: mailed a link, or returned a one-time
// password to hand over with the console's address.
type Invite struct {
	Mailed bool
	// Link is where the person signs in.
	Link string
	// Password is a one-time password; the first sign-in replaces it.
	Password string
	// Expires is when a mailed link stops working; zero for a password.
	Expires time.Time
}

// InviteUser lets a person set their password, and a second factor where
// one is required. With mail set and an address on file Keycloak mails a
// link valid for the given time; otherwise the person gets a one-time
// password to hand over, which the first sign-in replaces. A new invite
// replaces the person's last password. Superusers and machine accounts get
// none: the invite signs in as that account.
func (c *Client) InviteUser(ctx context.Context, username string, valid time.Duration) (Invite, error) {
	u, err := c.person(ctx, username)
	if err != nil {
		return Invite{}, err
	}
	if !u.Enabled {
		return Invite{}, fmt.Errorf("invite for %q: %w", username, ErrLocked)
	}
	m, err := c.GetMail(ctx)
	if err != nil {
		return Invite{}, err
	}
	if m != nil && u.Email != "" {
		q := url.Values{"lifespan": {fmt.Sprint(int(valid.Seconds()))}, "client_id": {ConsoleClient}, "redirect_uri": {c.ConsoleURL}}
		if err := c.do(ctx, http.MethodPut, "users/"+u.ID+"/execute-actions-email?"+q.Encode(), []string{"UPDATE_PASSWORD"}, nil); err != nil {
			return Invite{}, err
		}
		return Invite{Mailed: true, Expires: time.Now().Add(valid)}, nil
	}
	password := rand.Text()
	if err := c.setPassword(ctx, u.ID, password, true); err != nil {
		return Invite{}, err
	}
	return Invite{Link: c.ConsoleURL, Password: password}, nil
}
