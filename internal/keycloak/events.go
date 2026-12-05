package keycloak

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// What an admin changed in the identity outside the platform (E-264).
const (
	AdminJoined         = "adminJoined"   // added to the cell's admins
	AdminLeft           = "adminLeft"     // removed from them
	AdminCreated        = "adminCreated"  // a new account, made an admin at once
	RightsGranted       = "rightsGranted" // rights to administer the identity itself
	RightsRevoked       = "rightsRevoked"
	SecondFactorRemoved = "secondFactorRemoved"
	CredentialRemoved   = "credentialRemoved" // a password, second factor or passkey
	PasswordSet         = "passwordSet"
	Impersonated        = "impersonated"
)

// AdminChange is a change to who may do what in the cell, made in the
// identity's own admin console or its admin API, not by the platform.
type AdminChange struct {
	// ID is the event's id, or its time and path when Keycloak gives none.
	ID string
	At time.Time
	// By is who made it; "" for an admin of another realm (Keycloak's own
	// master realm).
	By   string
	Kind string
	// User is the account it concerns.
	User string
	// Roles are the rights granted or revoked.
	Roles []string
}

// identityRights are the realm-management roles: whoever holds one
// administers the identity, and with it who is an admin of the cell.
var identityRights = []string{"realm-admin", "manage-users", "manage-realm", "manage-clients", "manage-authorization",
	"manage-identity-providers", "manage-events", "impersonation", "create-client"}

type kevent struct {
	ID          string `json:"id"`
	Time        int64  `json:"time"`
	AuthDetails struct {
		ClientID string `json:"clientId"`
		UserID   string `json:"userId"`
	} `json:"authDetails"`
	OperationType  string `json:"operationType"`
	ResourceType   string `json:"resourceType"`
	ResourcePath   string `json:"resourcePath"`
	Representation string `json:"representation"`
	Error          string `json:"error"`
}

// AdminChanges reads the changes to who may do what that were made in the
// identity since since, leaving out the platform's own (the action record
// holds those). The first call turns on the realm's admin events.
func (c *Client) AdminChanges(ctx context.Context, since time.Time) ([]AdminChange, error) {
	if err := c.adminEventsOn(ctx); err != nil {
		return nil, err
	}
	self, err := c.self(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{"dateFrom": {strconv.FormatInt(since.UnixMilli(), 10)}, "max": {"1000"},
		"resourceTypes": {"USER", "GROUP_MEMBERSHIP", "CLIENT_ROLE_MAPPING"}}
	var events []kevent
	if err := c.do(ctx, http.MethodGet, "admin-events?"+q.Encode(), nil, &events); err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, nil
	}
	var users []kuser
	if err := c.do(ctx, http.MethodGet, "users?briefRepresentation=true&max=100000", nil, &users); err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, u := range users {
		names[u.ID] = u.Username
	}
	groups, err := c.groups(ctx)
	if err != nil {
		return nil, err
	}
	paths := map[string]string{}
	for _, g := range groups {
		paths[g.ID] = g.Path
	}
	var out []AdminChange
	for _, e := range events {
		if e.AuthDetails.UserID == self || e.AuthDetails.ClientID == PlatformClient {
			continue
		}
		if ch, ok := adminChangeOf(e, names, paths); ok {
			out = append(out, ch)
		}
	}
	slices.SortFunc(out, func(a, b AdminChange) int { return a.At.Compare(b.At) })
	return out, nil
}

// adminChangeOf says what an admin event changed of who may do what; false
// for anything else.
func adminChangeOf(e kevent, names, paths map[string]string) (AdminChange, bool) {
	if e.Error != "" {
		return AdminChange{}, false
	}
	parts := strings.Split(strings.Trim(e.ResourcePath, "/"), "/")
	if len(parts) < 2 || parts[0] != "users" {
		return AdminChange{}, false
	}
	ch := AdminChange{ID: e.ID, At: time.UnixMilli(e.Time).UTC(), By: names[e.AuthDetails.UserID], User: names[parts[1]]}
	if ch.ID == "" {
		ch.ID = fmt.Sprintf("%d-%s-%s", e.Time, e.OperationType, e.ResourcePath)
	}
	if ch.User == "" {
		ch.User = parts[1] // gone since, or created and named in the representation below
	}
	admins := "/" + cell.AdminGroup
	switch {
	case e.ResourceType == "GROUP_MEMBERSHIP" && len(parts) == 4 && parts[2] == "groups" && paths[parts[3]] == admins:
		ch.Kind = map[string]string{"CREATE": AdminJoined, "DELETE": AdminLeft}[e.OperationType]
	case e.ResourceType == "CLIENT_ROLE_MAPPING":
		var roles []struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal([]byte(e.Representation), &roles) // without details: no roles, no change
		for _, r := range roles {
			if slices.Contains(identityRights, r.Name) {
				ch.Roles = append(ch.Roles, r.Name)
			}
		}
		if len(ch.Roles) > 0 {
			ch.Kind = map[string]string{"CREATE": RightsGranted, "DELETE": RightsRevoked}[e.OperationType]
		}
	case e.ResourceType != "USER":
	case e.OperationType == "CREATE" && len(parts) == 2:
		var u struct {
			Username string   `json:"username"`
			Groups   []string `json:"groups"`
		}
		if json.Unmarshal([]byte(e.Representation), &u) == nil && slices.Contains(u.Groups, admins) {
			ch.Kind, ch.User = AdminCreated, u.Username
		}
	case e.OperationType == "DELETE" && len(parts) == 4 && parts[2] == "credentials":
		ch.Kind = CredentialRemoved
	case e.OperationType == "ACTION" && len(parts) == 3:
		ch.Kind = map[string]string{"remove-totp": SecondFactorRemoved, "reset-password": PasswordSet, "impersonation": Impersonated}[parts[2]]
	}
	return ch, ch.Kind != ""
}

// adminEventsOn turns on the realm's admin events with their details,
// once per process.
func (c *Client) adminEventsOn(ctx context.Context) error {
	c.mu.Lock()
	on := c.eventsOn
	c.mu.Unlock()
	if on {
		return nil
	}
	var realm struct {
		Admin   bool `json:"adminEventsEnabled"`
		Details bool `json:"adminEventsDetailsEnabled"`
	}
	if err := c.do(ctx, http.MethodGet, "", nil, &realm); err != nil {
		return err
	}
	if !realm.Admin || !realm.Details {
		if err := c.do(ctx, http.MethodPut, "", map[string]bool{"adminEventsEnabled": true, "adminEventsDetailsEnabled": true}, nil); err != nil {
			return err
		}
	}
	c.mu.Lock()
	c.eventsOn = true
	c.mu.Unlock()
	return nil
}

// self is the id of the platform's own account, the service account of
// PlatformClient.
func (c *Client) self(ctx context.Context) (string, error) {
	c.mu.Lock()
	id := c.selfID
	c.mu.Unlock()
	if id != "" {
		return id, nil
	}
	var clients []struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodGet, "clients?clientId="+PlatformClient, nil, &clients); err != nil {
		return "", err
	}
	if len(clients) != 1 {
		return "", fmt.Errorf("keycloak: %d clients named %s", len(clients), PlatformClient)
	}
	var u kuser
	if err := c.do(ctx, http.MethodGet, "clients/"+esc(clients[0].ID)+"/service-account-user", nil, &u); err != nil {
		return "", err
	}
	c.mu.Lock()
	c.selfID = u.ID
	c.mu.Unlock()
	return u.ID, nil
}
