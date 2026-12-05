// Package keycloak is the platform's one adapter to its identity (E-207):
// people, groups, sign-in rules and the login clients of apps, all in the
// realm "cell" of Keycloak, read and written through its admin API.
package keycloak

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Realm is the cell's realm; deploy/base/identity.yaml declares it.
const Realm = "cell"

// PlatformClient is the client operator and API act as (E-77): it holds
// realm-admin and introspects tokens.
const PlatformClient = "cell-platform"

// ConsoleClient is the console's login client; an invite link ends there.
const ConsoleClient = "cell-console"

type Client struct {
	// BaseURL of Keycloak inside the cell, e.g.
	// http://keycloak.cell-system.svc.cluster.local:8080.
	BaseURL string
	// ClientSecret of PlatformClient.
	ClientSecret string
	HTTP         *http.Client
	// ConsoleURL is the console's address; invites send people there.
	ConsoleURL string

	mu      sync.Mutex
	token   string
	expires time.Time
	// eventsOn: this process saw the realm's admin events on; selfID is
	// the platform's own account (events.go).
	eventsOn bool
	selfID   string
}

// Error is a non-2xx answer of the API.
type Error struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *Error) Error() string {
	return fmt.Sprintf("keycloak %s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

// Issuer is the realm's issuer under base, e.g. https://auth.example.com/realms/cell.
func Issuer(base string) string { return strings.TrimSuffix(base, "/") + "/realms/" + Realm }

// Endpoints are the realm's OAuth 2.0 endpoints under its issuer, for apps
// that take them one by one instead of reading the discovery document.
func Endpoints(issuer string) (authorize, token, userinfo string) {
	p := strings.TrimSuffix(issuer, "/") + "/protocol/openid-connect/"
	return p + "auth", p + "token", p + "userinfo"
}

// accessToken returns the platform's token, fetched anew 30 seconds before
// the old one expires.
func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.expires) {
		return c.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {PlatformClient}, "client_secret": {c.ClientSecret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, Issuer(c.BaseURL)+"/protocol/openid-connect/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", &Error{Method: http.MethodPost, Path: "token", Status: resp.StatusCode, Body: string(body)}
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("keycloak: the platform's token: %v", err)
	}
	c.token, c.expires = tok.AccessToken, time.Now().Add(time.Duration(tok.ExpiresIn)*time.Second-30*time.Second)
	return c.token, nil
}

// do calls the realm's admin API at path (relative to /admin/realms/cell/).
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	_, err := c.send(ctx, method, path, in, out)
	return err
}

func (c *Client) send(ctx context.Context, method, path string, in, out any) (http.Header, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	token, err := c.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.BaseURL, "/")+"/admin/realms/"+Realm+"/"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, &Error{Method: method, Path: path, Status: resp.StatusCode, Body: string(raw)}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, fmt.Errorf("keycloak %s %s: %w", method, path, err)
		}
	}
	return resp.Header, nil
}

// create posts a new object and returns its id from the Location header.
func (c *Client) create(ctx context.Context, path string, obj any) (string, error) {
	h, err := c.send(ctx, http.MethodPost, path, obj, nil)
	if err != nil {
		return "", err
	}
	loc := h.Get("Location")
	if loc == "" {
		return "", fmt.Errorf("keycloak POST %s: no Location in the answer", path)
	}
	return loc[strings.LastIndex(loc, "/")+1:], nil
}

// deleteGone deletes an object; one that is gone already counts as done.
func (c *Client) deleteGone(ctx context.Context, path string) error {
	if err := c.do(ctx, http.MethodDelete, path, nil, nil); !notFound(err) {
		return err
	}
	return nil
}

func notFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func esc(s string) string { return url.PathEscape(s) }
