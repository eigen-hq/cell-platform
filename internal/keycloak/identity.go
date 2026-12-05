package keycloak

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// ErrNotFound is returned for a user, group or app the identity lacks.
var ErrNotFound = errors.New("not found")

// ErrSuperuser is returned for a change to an account or group with
// realm-admin: its rights are managed in the identity itself.
var ErrSuperuser = errors.New("superuser rights are managed in the identity itself")

// ErrReserved is returned for a name the platform keeps for itself.
var ErrReserved = errors.New("the name is reserved for the platform")

// ErrServiceAccount is returned for removing a machine account.
var ErrServiceAccount = errors.New("an agent's account belongs to its agent and stays")

// ErrInvalidName is returned for a name with control characters.
var ErrInvalidName = errors.New("the name holds control characters")

// ErrNotPerson is returned for an invite or account change of a machine
// account.
var ErrNotPerson = errors.New("only people's accounts, not service accounts")

// ErrPerson is returned for an app password of a person's account.
var ErrPerson = errors.New("a person signs in with their own password and second factor, not with an app password")

type User struct {
	Username, Name, Email string
	// UID is the account's fixed id, the sub of its tokens; a later
	// account of the same username gets another.
	UID    string
	Groups []string
	// Active is false for a locked account.
	Active bool
	// LastLogin is when the person last signed in; nil for never (or
	// before the identity's event log, which keeps 120 days).
	LastLogin *time.Time
	// Joined is when the account was made.
	Joined time.Time
	// Superuser accounts hold realm-admin and can change everything in the
	// identity.
	Superuser bool
	// Machine is a service account: agents log in with it.
	Machine bool
	// Removed is when a locked person was removed (E-271); nil for anyone
	// else. DropMailbox: their mailbox goes when they are deleted (E-272).
	Removed     *time.Time
	DropMailbox bool
}

// machineAttr marks a machine account; a person has none.
const machineAttr = "cell-machine"

// hiddenUser hides Keycloak's own accounts: every client with a service
// account (the platform's among them) has one of this name.
func hiddenUser(username string) bool { return strings.HasPrefix(username, "service-account-") }

// kuser is a user as the admin API returns it.
type kuser struct {
	ID         string              `json:"id"`
	Username   string              `json:"username"`
	FirstName  string              `json:"firstName"`
	LastName   string              `json:"lastName"`
	Email      string              `json:"email"`
	Enabled    bool                `json:"enabled"`
	Created    int64               `json:"createdTimestamp"`
	Attributes map[string][]string `json:"attributes"`
}

func (u kuser) machine() bool {
	return len(u.Attributes[machineAttr]) > 0 && u.Attributes[machineAttr][0] == "true"
}

func (u kuser) view(groups []string, superuser bool, last *time.Time) User {
	return User{Username: u.Username, Name: strings.TrimSpace(u.FirstName + " " + u.LastName), Email: u.Email, UID: u.ID,
		Groups: groups, Active: u.Enabled, LastLogin: last, Joined: time.UnixMilli(u.Created).UTC(), Superuser: superuser, Machine: u.machine(), Removed: u.removed(),
		DropMailbox: u.removed() != nil && len(u.Attributes[dropMailboxAttr]) > 0}
}

// removedAttr marks a removed person with the time of the removal; an
// account carries it only while it is locked (E-271).
const removedAttr = "cell-removed"

// dropMailboxAttr marks a removed person whose mailbox goes with them.
const dropMailboxAttr = "cell-removed-mailbox"

func (u kuser) removed() *time.Time {
	if v := u.Attributes[removedAttr]; len(v) > 0 && !u.Enabled {
		if t, err := time.Parse(time.RFC3339, v[0]); err == nil {
			return &t
		}
	}
	return nil
}

// users reads every account of the realm, hidden ones left out.
func (c *Client) users(ctx context.Context) ([]kuser, error) {
	var all []kuser
	if err := c.do(ctx, http.MethodGet, "users?briefRepresentation=false&max=100000", nil, &all); err != nil {
		return nil, err
	}
	out := all[:0]
	for _, u := range all {
		if !hiddenUser(u.Username) {
			out = append(out, u)
		}
	}
	return out, nil
}

// findUser finds an account by its exact name; nil if there is none.
// Hidden accounts count as missing, so no change reaches them.
func (c *Client) findUser(ctx context.Context, username string) (*kuser, error) {
	if hiddenUser(username) || username == "" {
		return nil, nil
	}
	var found []kuser
	q := url.Values{"username": {username}, "exact": {"true"}, "briefRepresentation": {"false"}}
	if err := c.do(ctx, http.MethodGet, "users?"+q.Encode(), nil, &found); err != nil {
		return nil, err
	}
	for _, u := range found {
		// Keycloak keeps names in lower case and compares them so.
		if strings.EqualFold(u.Username, username) {
			return &u, nil
		}
	}
	return nil, nil
}

func (c *Client) user(ctx context.Context, username string) (*kuser, error) {
	u, err := c.findUser(ctx, username)
	if err == nil && u == nil {
		err = fmt.Errorf("user %q: %w", username, ErrNotFound)
	}
	return u, err
}

// realmManagement is the id of Keycloak's client whose roles grant admin
// rights in the realm.
func (c *Client) realmManagement(ctx context.Context) (string, error) {
	id, err := c.clientID(ctx, "realm-management")
	if err == nil && id == "" {
		err = errors.New("keycloak: the realm has no realm-management client")
	}
	return id, err
}

// superusers are the ids of the accounts and groups that hold realm-admin
// directly. Members of such a group, and of the groups below it, hold it too.
func (c *Client) superusers(ctx context.Context) (users, groups map[string]bool, err error) {
	rm, err := c.realmManagement(ctx)
	if err != nil {
		return nil, nil, err
	}
	var us, gs []struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodGet, "clients/"+rm+"/roles/realm-admin/users?max=100000", nil, &us); err != nil {
		return nil, nil, err
	}
	if err := c.do(ctx, http.MethodGet, "clients/"+rm+"/roles/realm-admin/groups?max=100000", nil, &gs); err != nil {
		return nil, nil, err
	}
	users, groups = map[string]bool{}, map[string]bool{}
	for _, u := range us {
		users[u.ID] = true
	}
	for _, g := range gs {
		groups[g.ID] = true
	}
	return users, groups, nil
}

// superuser reports whether one account holds realm-admin, directly or
// through a group.
func (c *Client) superuser(ctx context.Context, u *kuser) (bool, error) {
	users, groups, err := c.superusers(ctx)
	if err != nil || users[u.ID] {
		return users[u.ID], err
	}
	var mine []kgroup
	if err := c.do(ctx, http.MethodGet, "users/"+u.ID+"/groups?max=100000", nil, &mine); err != nil {
		return false, err
	}
	all, err := c.groups(ctx)
	if err != nil {
		return false, err
	}
	for _, g := range all {
		if slices.ContainsFunc(mine, func(m kgroup) bool { return m.ID == g.ID }) && grantsSuperuser(all, g, groups) {
			return true, nil
		}
	}
	return false, nil
}

// lastLogins is when each account last signed in, by id, from the LOGIN
// events. It reads them newest first until every account has one or the
// log ends.
func (c *Client) lastLogins(ctx context.Context, ids map[string]bool) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	const page = 1000
	for first := 0; len(out) < len(ids); first += page {
		var events []struct {
			Time   int64  `json:"time"`
			UserID string `json:"userId"`
		}
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("events?type=LOGIN&first=%d&max=%d", first, page), nil, &events); err != nil {
			return nil, err
		}
		for _, e := range events {
			if _, seen := out[e.UserID]; !seen && ids[e.UserID] {
				out[e.UserID] = time.UnixMilli(e.Time).UTC()
			}
		}
		if len(events) < page {
			break
		}
	}
	return out, nil
}

// lastLogin is one account's newest sign-in, to the client clientID when
// it is set; nil for never.
func (c *Client) lastLogin(ctx context.Context, userID, clientID string) (*time.Time, error) {
	q := url.Values{"type": {"LOGIN"}, "user": {userID}, "max": {"1"}}
	if clientID != "" {
		q.Set("client", clientID)
	}
	var events []struct {
		Time     int64  `json:"time"`
		UserID   string `json:"userId"`
		ClientID string `json:"clientId"`
	}
	if err := c.do(ctx, http.MethodGet, "events?"+q.Encode(), nil, &events); err != nil || len(events) == 0 {
		return nil, err
	}
	e := events[0]
	// A caller removes apps by it (E-192): a result that ignores its
	// filters is an error, never a date.
	if e.UserID != userID || clientID != "" && e.ClientID != clientID {
		return nil, fmt.Errorf("keycloak: the event list ignored its filters (user %q, client %q)", e.UserID, e.ClientID)
	}
	t := time.UnixMilli(e.Time).UTC()
	return &t, nil
}

func (c *Client) ListUsers(ctx context.Context) ([]User, error) {
	all, err := c.users(ctx)
	if err != nil {
		return nil, err
	}
	groups, err := c.groups(ctx)
	if err != nil {
		return nil, err
	}
	suUsers, suGroups, err := c.superusers(ctx)
	if err != nil {
		return nil, err
	}
	of := map[string][]string{}
	for _, g := range groups {
		su := grantsSuperuser(groups, g, suGroups)
		ms, err := c.members(ctx, g.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			of[m.ID] = append(of[m.ID], g.Name)
			suUsers[m.ID] = suUsers[m.ID] || su
		}
	}
	ids := map[string]bool{}
	for _, u := range all {
		ids[u.ID] = true
	}
	last, err := c.lastLogins(ctx, ids)
	if err != nil {
		return nil, err
	}
	users := make([]User, 0, len(all))
	for _, u := range all {
		var l *time.Time
		if t, ok := last[u.ID]; ok {
			l = &t
		}
		users = append(users, u.view(of[u.ID], suUsers[u.ID], l))
	}
	return users, nil
}

// one reads one account as ListUsers shows it, for a person (no superuser).
func (c *Client) one(ctx context.Context, id string) (User, error) {
	var u kuser
	if err := c.do(ctx, http.MethodGet, "users/"+id, nil, &u); err != nil {
		return User{}, err
	}
	var gs []struct {
		Name string `json:"name"`
	}
	if err := c.do(ctx, http.MethodGet, "users/"+id+"/groups?max=100000", nil, &gs); err != nil {
		return User{}, err
	}
	var names []string
	for _, g := range gs {
		names = append(names, g.Name)
	}
	last, err := c.lastLogin(ctx, id, "")
	if err != nil {
		return User{}, err
	}
	return u.view(names, false, last), nil
}

// person finds a person's account for a change made on their behalf.
// Hidden accounts count as missing. Machine accounts and superusers are
// refused: a new address, a reset password or a removed second factor
// would hand them over.
func (c *Client) person(ctx context.Context, username string) (*kuser, error) {
	u, err := c.user(ctx, username)
	if err != nil {
		return nil, err
	}
	if u.machine() {
		return nil, fmt.Errorf("user %q: %w", username, ErrNotPerson)
	}
	su, err := c.superuser(ctx, u)
	if err != nil {
		return nil, err
	}
	if su {
		return nil, fmt.Errorf("user %q: %w", username, ErrSuperuser)
	}
	return u, nil
}

// CheckPerson changes nothing. It refuses an account as LockUser,
// ResetSecondFactor and RemoveUser do, so a caller can stop before it does
// anything else for that person.
func (c *Client) CheckPerson(ctx context.Context, username string) error {
	_, err := c.person(ctx, username)
	return err
}

// update writes changed fields of an account: Keycloak takes the whole
// account, so it is read first.
func (c *Client) update(ctx context.Context, id string, change func(map[string]any)) error {
	var rep map[string]any
	if err := c.do(ctx, http.MethodGet, "users/"+id, nil, &rep); err != nil {
		return err
	}
	change(rep)
	return c.do(ctx, http.MethodPut, "users/"+id, rep, nil)
}

func cleanName(name string) (string, error) {
	n := strings.TrimSpace(name)
	if n == "" || strings.ContainsFunc(n, unicode.IsControl) {
		return "", fmt.Errorf("name %q: %w", name, ErrInvalidName)
	}
	return n, nil
}

// UpdateUser changes a person's name or mail address; a nil field stays.
// An empty address takes it away, so invites hand a password over instead.
func (c *Client) UpdateUser(ctx context.Context, username string, name, email *string) (User, error) {
	u, err := c.person(ctx, username)
	if err != nil {
		return User{}, err
	}
	var n string
	if name != nil {
		if n, err = cleanName(*name); err != nil {
			return User{}, err
		}
	}
	if err := c.update(ctx, u.ID, func(rep map[string]any) {
		if name != nil {
			rep["firstName"], rep["lastName"] = n, ""
		}
		if email != nil {
			rep["email"] = strings.TrimSpace(*email)
		}
	}); err != nil {
		return User{}, err
	}
	return c.one(ctx, u.ID)
}

// setPassword sets a password; a temporary one must be changed at the next
// sign-in.
func (c *Client) setPassword(ctx context.Context, id, password string, temporary bool) error {
	return c.do(ctx, http.MethodPut, "users/"+id+"/reset-password", map[string]any{"type": "password", "value": password, "temporary": temporary}, nil)
}

// checkPassword applies the length rule before a password is set, so a
// short one fails with ErrWeakPassword. Keycloak counts code points.
func (c *Client) checkPassword(ctx context.Context, password string) error {
	_, n, err := c.passwordPolicy(ctx)
	if err != nil {
		return err
	}
	if utf8.RuneCountInString(password) < n {
		return fmt.Errorf("%w: use at least %d characters", ErrWeakPassword, n)
	}
	return nil
}

// CreateUser creates a person (active, in the given groups) and sets an
// initial password if one is given; the password rules apply to it. With
// u.Machine it creates a machine account instead, e.g. for a script: it
// signs in with an app password and no second factor.
func (c *Client) CreateUser(ctx context.Context, u User, password string) (User, error) {
	if hiddenUser(u.Username) {
		return User{}, fmt.Errorf("user %q: %w", u.Username, ErrReserved)
	}
	if password != "" {
		if err := c.checkPassword(ctx, password); err != nil {
			return User{}, err
		}
	}
	paths := []string{}
	for _, name := range u.Groups {
		g, err := c.memberGroup(ctx, name)
		if err != nil {
			return User{}, err
		}
		paths = append(paths, g.Path)
	}
	rep := map[string]any{
		"username": u.Username, "firstName": strings.TrimSpace(u.Name), "email": strings.TrimSpace(u.Email), "enabled": true, "groups": paths,
	}
	if u.Machine {
		rep["attributes"] = map[string][]string{machineAttr: {"true"}}
	}
	id, err := c.create(ctx, "users", rep)
	if err != nil {
		return User{}, err
	}
	if password != "" {
		if err := c.setPassword(ctx, id, password, false); err != nil {
			return User{}, err
		}
	}
	return c.one(ctx, id)
}

// RemoveUser deletes a person or a script's machine account, and with the
// account its sessions and tokens. Superusers, agents' accounts (their
// Agent owns them) and hidden accounts are refused.
func (c *Client) RemoveUser(ctx context.Context, username string) error {
	u, err := c.user(ctx, username)
	if err != nil {
		return err
	}
	if u.machine() {
		agent, err := c.inGroup(ctx, u.ID, cell.AgentGroup)
		if err != nil {
			return err
		}
		if agent {
			return fmt.Errorf("user %q: %w", username, ErrServiceAccount)
		}
	}
	if su, err := c.superuser(ctx, u); err != nil {
		return err
	} else if su {
		return fmt.Errorf("removing %q: %w", username, ErrSuperuser)
	}
	return c.do(ctx, http.MethodDelete, "users/"+u.ID, nil, nil)
}

func (c *Client) inGroup(ctx context.Context, id, group string) (bool, error) {
	var gs []struct{ Name string }
	if err := c.do(ctx, http.MethodGet, "users/"+id+"/groups?max=100000", nil, &gs); err != nil {
		return false, err
	}
	for _, g := range gs {
		if g.Name == group {
			return true, nil
		}
	}
	return false, nil
}

// RemoveServiceAccount deletes a machine account and with it its password
// and tokens; one that does not exist is gone already. It never deletes a
// person's account.
func (c *Client) RemoveServiceAccount(ctx context.Context, username string) error {
	u, err := c.findUser(ctx, username)
	if err != nil || u == nil {
		return err
	}
	if !u.machine() {
		return fmt.Errorf("user %q is no service account: not removed", username)
	}
	return c.deleteGone(ctx, "users/"+u.ID)
}

// EnsureServiceAccount creates a machine account if it is missing (it
// signs in with a password the platform keeps, CreateAppPassword) and adds
// it to groups.
func (c *Client) EnsureServiceAccount(ctx context.Context, username string, groups ...string) error {
	u, err := c.findUser(ctx, username)
	if err != nil {
		return err
	}
	if u == nil {
		if _, err := c.create(ctx, "users", map[string]any{
			"username": username, "firstName": username, "enabled": true, "attributes": map[string][]string{machineAttr: {"true"}},
		}); err != nil {
			return err
		}
	} else if !u.machine() {
		return fmt.Errorf("user %q is a person, no service account", username)
	}
	for _, g := range groups {
		if err := c.EnsureGroup(ctx, g, username); err != nil {
			return err
		}
	}
	return nil
}

// RevokeAppPasswords makes the machine account's password one nobody
// knows, so none handed out before still signs in; an account that does
// not exist has none.
func (c *Client) RevokeAppPasswords(ctx context.Context, username string) error {
	u, err := c.findUser(ctx, username)
	if err != nil || u == nil {
		return err
	}
	if !u.machine() {
		return fmt.Errorf("user %q is a person, no service account", username)
	}
	if err := c.setPassword(ctx, u.ID, rand.Text()+rand.Text(), false); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "users/"+u.ID+"/logout", nil, nil)
}

// CreateAppPassword sets a new random password of a machine account and
// returns it; the account signs in with it (password grant of the API's
// client). A person gets none: people sign in with their own password and
// second factor.
func (c *Client) CreateAppPassword(ctx context.Context, username string) (string, error) {
	u, err := c.user(ctx, username)
	if err != nil {
		return "", err
	}
	if !u.machine() {
		return "", fmt.Errorf("user %q: %w", username, ErrPerson)
	}
	password := rand.Text() + rand.Text()
	return password, c.setPassword(ctx, u.ID, password, false)
}
