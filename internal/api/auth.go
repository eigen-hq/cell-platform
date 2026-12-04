package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
)

// Tokens checks bearer tokens with the identity by introspection (RFC
// 7662): it accepts only tokens it issued that are still valid, and answers
// with the account's current groups. The token must come from one of the
// platform's own clients (the API's and those of its first-party clients
// such as the console), so a token an app got for its users does not work
// here. A token of Assistant, the client of the MCP gateway, belongs to a
// person's own assistant (E-141): it works only for the operations the
// contract opens to assistants, never for an agent's account.

type Tokens struct {
	// Introspect is the identity's introspection endpoint; the platform's
	// client (keycloak.PlatformClient) asks it with Secret.
	Introspect string
	Secret     string
	ClientIDs  []string
	Assistant  string
	HTTP       *http.Client
	// TTL of a checked token in the cache; group changes take this long.
	TTL time.Duration
	Now func() time.Time

	mu    sync.Mutex
	cache map[[32]byte]cachedCaller
}

type cachedCaller struct {
	caller  Caller
	expires time.Time
}

func (t *Tokens) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// Check returns the caller a token belongs to.
func (t *Tokens) Check(ctx context.Context, token string) (*Caller, error) {
	key := sha256.Sum256([]byte(token))
	now := t.now()
	t.mu.Lock()
	if c, ok := t.cache[key]; ok && now.Before(c.expires) {
		t.mu.Unlock()
		caller := c.caller
		return &caller, nil
	}
	t.mu.Unlock()

	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.Introspect, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(keycloak.PlatformClient, t.Secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := t.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("identity unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("identity: introspection failed (HTTP %d)", resp.StatusCode)
	}
	var info struct {
		Active   bool     `json:"active"`
		Type     string   `json:"typ"`
		Sub      string   `json:"sub"`
		Username string   `json:"preferred_username"`
		Groups   []string `json:"groups"`
		Client   string   `json:"azp"`
		Exp      int64    `json:"exp"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("introspection: %w", err)
	}
	if !info.Active {
		return nil, errors.New("the identity does not accept it")
	}
	// Keycloak also calls ID and refresh tokens active; only an access token counts.
	if info.Type != "Bearer" {
		return nil, fmt.Errorf("a %q token is no access token", info.Type)
	}
	if info.Username == "" || info.Sub == "" {
		return nil, errors.New("token lacks preferred_username or sub")
	}
	var via string
	switch {
	case slices.Contains(t.ClientIDs, info.Client):
	case t.Assistant != "" && info.Client == t.Assistant:
		via = ViaAssistant
	default:
		return nil, fmt.Errorf("token is from %q, not from %v", info.Client, t.ClientIDs)
	}
	exp := time.Unix(info.Exp, 0)
	if via != "" && slices.Contains(info.Groups, cell.AgentGroup) {
		return nil, errors.New("an agent's account has no assistant: it calls the API with a token of its own")
	}
	caller := Caller{ID: info.Sub, Username: info.Username, Groups: info.Groups, Role: RoleOf(info.Groups), Via: via, Checked: now}
	if caller.Groups == nil {
		caller.Groups = []string{}
	}
	expires := now.Add(t.TTL)
	if exp.Before(expires) {
		expires = exp
	}
	t.mu.Lock()
	if t.cache == nil || len(t.cache) > 10000 {
		t.cache = map[[32]byte]cachedCaller{} // ponytail: drop all instead of LRU; refill costs one introspection per token
	}
	t.cache[key] = cachedCaller{caller: caller, expires: expires}
	t.mu.Unlock()
	return &caller, nil
}
