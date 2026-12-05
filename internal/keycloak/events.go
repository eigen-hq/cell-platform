package keycloak

import (
	"cmp"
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
	// AuditOff: the realm's admin events were found off and turned on again.
	AuditOff = "auditOff"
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
	// User is the account it concerns, Group the group for rights granted
	// to a group.
	User, Group string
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
// holds those). Each call makes sure the realm records admin events: the
// first turns them on, a later one that finds them off turns them on again
// and tells so (AuditOff).
func (c *Client) AdminChanges(ctx context.Context, since time.Time) ([]AdminChange, error) {
	var out []AdminChange
	if wasOff, err := c.adminEventsOn(ctx); err != nil {
		return nil, err
	} else if wasOff {
		now := time.Now().UTC()
		out = append(out, AdminChange{ID: "audit-off-" + strconv.FormatInt(now.UnixMilli(), 10), At: now, Kind: AuditOff})
	}
	self, err := c.self(ctx)
	if err != nil {
		return nil, err
	}
	var events []kevent
	for page := 0; ; page += 1000 {
		q := url.Values{"dateFrom": {strconv.FormatInt(since.UnixMilli(), 10)}, "first": {strconv.Itoa(page)}, "max": {"1000"},
			"resourceTypes": {"USER", "GROUP_MEMBERSHIP", "CLIENT_ROLE_MAPPING"}}
		var part []kevent
		if err := c.do(ctx, http.MethodGet, "admin-events?"+q.Encode(), nil, &part); err != nil {
			return nil, err
		}
		events = append(events, part...)
		if len(part) < 1000 {
			break
		}
	}
	if len(events) == 0 {
		return out, nil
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
	if len(parts) < 2 || parts[0] != "users" && parts[0] != "groups" {
		return AdminChange{}, false
	}
	ch := AdminChange{ID: e.ID, At: time.UnixMilli(e.Time).UTC(), By: names[e.AuthDetails.UserID]}
	if ch.ID == "" {
		ch.ID = fmt.Sprintf("%d-%s-%s", e.Time, e.OperationType, e.ResourcePath)
	}
	if parts[0] == "groups" {
		// Only rights granted to a group count: its members hold them.
		if e.ResourceType != "CLIENT_ROLE_MAPPING" {
			return AdminChange{}, false
		}
		ch.Group = strings.TrimPrefix(cmp.Or(paths[parts[1]], parts[1]), "/")
	} else {
		// An id for an account gone since; a new one is named below.
		ch.User = cmp.Or(names[parts[1]], parts[1])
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

// adminEventsOn makes sure the realm records admin events with their
// details. wasOff: they were off although this process had seen them on,
// so someone turned them off since.
func (c *Client) adminEventsOn(ctx context.Context) (wasOff bool, err error) {
	var realm struct {
		Admin   bool `json:"adminEventsEnabled"`
		Details bool `json:"adminEventsDetailsEnabled"`
	}
	if err := c.do(ctx, http.MethodGet, "", nil, &realm); err != nil {
		return false, err
	}
	c.mu.Lock()
	seen := c.eventsOn
	c.mu.Unlock()
	if !realm.Admin || !realm.Details {
		if err := c.do(ctx, http.MethodPut, "", map[string]bool{"adminEventsEnabled": true, "adminEventsDetailsEnabled": true}, nil); err != nil {
			return false, err
		}
	}
	c.mu.Lock()
	c.eventsOn = true
	c.mu.Unlock()
	return seen && (!realm.Admin || !realm.Details), nil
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
