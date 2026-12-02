package authentik

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// People, groups and API access.

// ErrNotFound is returned when a named user or group does not exist.
var ErrNotFound = errors.New("not found")

// ErrSuperuser is returned for a change that would give or take authentik
// superuser rights: those are managed in authentik itself, never through
// the platform API.
var ErrSuperuser = errors.New("authentik superuser rights are managed in authentik itself")

// ErrReserved is returned for a new group with a name the platform or
// authentik keeps for itself.
var ErrReserved = errors.New("the name is reserved for the platform")

// ErrServiceAccount is returned for removing a machine account: the
// platform and its agents log in with them.
var ErrServiceAccount = errors.New("service accounts belong to the platform and stay")

// ErrInvalidName is returned for an empty name or one with control
// characters.
var ErrInvalidName = errors.New("the name holds control characters")

// Duplicate reports whether a 400 answer means "already exists" (authentik
// words it either way, depending on the field).
func (e *Error) Duplicate() bool {
	body := strings.ToLower(e.Body)
	return e.Status == http.StatusBadRequest && (strings.Contains(body, "already exists") || strings.Contains(body, "must be unique"))
}

type User struct {
	Username, Name, Email string
	// UID is authentik's fixed id of the account; a later account of the
	// same username gets another.
	UID    string
	Groups []string
	// Active is false for a locked account.
	Active bool
	// LastLogin is when the person last signed in; nil for never.
	LastLogin *time.Time
	// Joined is when the account was made.
	Joined time.Time
	// Superuser accounts can change everything in the identity.
	Superuser bool
	// Machine is a service account: agents and the platform log in with it.
	Machine bool
}

type Group struct {
	Name    string
	Members []string
	// Kind is KindDepartment, KindTeam or empty for a plain group.
	Kind string
	// Parent is the group whose apps this one may use: a team's department.
	// The platform sets one at most; of more set in authentik, the first.
	Parent string
}

// list reads every page of a list endpoint.
func (c *Client) list(ctx context.Context, path string, query url.Values) ([]map[string]any, error) {
	if query == nil {
		query = url.Values{}
	}
	query.Set("page_size", "100")
	var all []map[string]any
	for page := 1; page <= 1000; page++ {
		query.Set("page", fmt.Sprint(page))
		var res struct {
			Pagination struct {
				Next int `json:"next"`
			} `json:"pagination"`
			Results []map[string]any `json:"results"`
		}
		if err := c.do(ctx, http.MethodGet, path+"?"+query.Encode(), nil, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Results...)
		if res.Pagination.Next == 0 || len(res.Results) == 0 {
			return all, nil
		}
	}
	return nil, fmt.Errorf("authentik: %s has more than 1000 pages", path)
}

// PlatformAccount is the superuser account operator and API use (E-77);
// deploy/base/identity.yaml creates it.
const PlatformAccount = "cell-platform"

// internalUser hides authentik's own accounts (outposts, anonymous) and
// the platform's.
func internalUser(username string) bool {
	return username == "AnonymousUser" || username == PlatformAccount || strings.HasPrefix(username, "ak-outpost-")
}

// internalGroup hides the platform's superuser group and authentik's own
// built-in groups ("authentik Admins", "authentik Read-only", ...): the cell
// grants access through its cell-* and app groups only.
func internalGroup(name string) bool {
	return name == PlatformAccount || strings.HasPrefix(name, "authentik ")
}

// serviceAccount reports a machine account: authentik types them
// service_account or internal_service_account, and Contains matches both.
func serviceAccount(u map[string]any) bool {
	return strings.Contains(fmt.Sprint(u["type"]), "service_account")
}

func names(objs any, key string) []string {
	list, _ := objs.([]any)
	var out []string
	for _, o := range list {
		if m, ok := o.(map[string]any); ok {
			out = append(out, fmt.Sprint(m[key]))
		}
	}
	return out
}

func (c *Client) ListUsers(ctx context.Context) ([]User, error) {
	objs, err := c.list(ctx, "core/users/", nil)
	if err != nil {
		return nil, err
	}
	var users []User
	for _, o := range objs {
		u, err := userFrom(o)
		if err != nil {
			return nil, err
		}
		if !internalUser(u.Username) {
			users = append(users, u)
		}
	}
	return users, nil
}

func userFrom(o map[string]any) (User, error) {
	u := User{Username: fmt.Sprint(o["username"]), Name: fmt.Sprint(o["name"]), Email: fmt.Sprint(o["email"]), Active: o["is_active"] == true, Superuser: o["is_superuser"] == true,
		Machine: serviceAccount(o)}
	u.UID, _ = o["uid"].(string)
	if s, _ := o["last_login"].(string); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return User{}, fmt.Errorf("authentik: last login of %q: %w", u.Username, err)
		}
		u.LastLogin = &t
	}
	if s, _ := o["date_joined"].(string); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return User{}, fmt.Errorf("authentik: join date of %q: %w", u.Username, err)
		}
		u.Joined = t
	}
	for _, g := range names(o["groups_obj"], "name") {
		if !internalGroup(g) {
			u.Groups = append(u.Groups, g)
		}
	}
	return u, nil
}

// person finds a person's account for a change made on their behalf.
// Hidden accounts count as missing. Machine accounts and superusers are
// refused: a new address, a reset link or a removed second factor would
// hand them over.
func (c *Client) person(ctx context.Context, username string) (map[string]any, error) {
	if internalUser(username) {
		return nil, fmt.Errorf("user %q: %w", username, ErrNotFound)
	}
	u, err := c.find(ctx, "core/users/", url.Values{"username": {username}})
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, fmt.Errorf("user %q: %w", username, ErrNotFound)
	}
	if serviceAccount(u) {
		return nil, fmt.Errorf("user %q: %w", username, ErrNotPerson)
	}
	if u["is_superuser"] == true {
		return nil, fmt.Errorf("user %q: %w", username, ErrSuperuser)
	}
	return u, nil
}

// UpdateUser changes a person's name or mail address; a nil field stays.
// An empty address takes it away, so invites hand the link over instead.
func (c *Client) UpdateUser(ctx context.Context, username string, name, email *string) (User, error) {
	u, err := c.person(ctx, username)
	if err != nil {
		return User{}, err
	}
	body := map[string]any{}
	if name != nil {
		n := strings.TrimSpace(*name)
		if n == "" || strings.ContainsFunc(n, unicode.IsControl) {
			return User{}, fmt.Errorf("name %q: %w", *name, ErrInvalidName)
		}
		body["name"] = n
	}
	if email != nil {
		body["email"] = strings.TrimSpace(*email)
	}
	var out map[string]any
	if err := c.do(ctx, http.MethodPatch, fmt.Sprintf("core/users/%v/", u["pk"]), body, &out); err != nil {
		return User{}, err
	}
	return userFrom(out)
}

// userPK finds a user by name. Hidden accounts count as missing, so no app
// password or group change reaches them.
func (c *Client) userPK(ctx context.Context, username string) (any, error) {
	if internalUser(username) {
		return nil, fmt.Errorf("user %q: %w", username, ErrNotFound)
	}
	u, err := c.find(ctx, "core/users/", url.Values{"username": {username}})
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, fmt.Errorf("user %q: %w", username, ErrNotFound)
	}
	return u["pk"], nil
}

// groupObj finds a group by name. Hidden groups count as missing, so nobody
// joins or leaves them through the API.
func (c *Client) groupObj(ctx context.Context, name string) (map[string]any, error) {
	if internalGroup(name) {
		return nil, fmt.Errorf("group %q: %w", name, ErrNotFound)
	}
	g, err := c.find(ctx, "core/groups/", url.Values{"name": {name}})
	if err != nil {
		return nil, err
	}
	if g == nil {
		return nil, fmt.Errorf("group %q: %w", name, ErrNotFound)
	}
	return g, nil
}

// memberGroup finds a group whose members the API may change: none that
// makes its members superusers, itself or through a parent group.
func (c *Client) memberGroup(ctx context.Context, name string) (map[string]any, error) {
	g, err := c.groupObj(ctx, name)
	if err != nil {
		return nil, err
	}
	su, err := c.grantsSuperuser(ctx, g)
	if err != nil {
		return nil, err
	}
	if su {
		return nil, fmt.Errorf("group %q: %w", name, ErrSuperuser)
	}
	return g, nil
}

// grantsSuperuser reports whether the group or one of its ancestors has
// is_superuser (authentik passes it down to every descendant group). A
// parent missing from the list counts as granting it.
func (c *Client) grantsSuperuser(ctx context.Context, g map[string]any) (bool, error) {
	if g["is_superuser"] == true {
		return true, nil
	}
	if parents, _ := g["parents"].([]any); len(parents) == 0 {
		return false, nil
	}
	all, err := c.list(ctx, "core/groups/", nil)
	if err != nil {
		return false, err
	}
	byPK := map[string]map[string]any{}
	for _, o := range all {
		byPK[fmt.Sprint(o["pk"])] = o
	}
	seen := map[string]bool{}
	todo, _ := g["parents"].([]any)
	for len(todo) > 0 {
		pk := fmt.Sprint(todo[0])
		todo = todo[1:]
		if seen[pk] {
			continue
		}
		seen[pk] = true
		p, ok := byPK[pk]
		if !ok || p["is_superuser"] == true {
			return true, nil
		}
		more, _ := p["parents"].([]any)
		todo = append(todo, more...)
	}
	return false, nil
}

// CreateUser creates a person (active, in the given groups) and sets an
// initial password if one is given; the password rules apply to it.
func (c *Client) CreateUser(ctx context.Context, u User, password string) (User, error) {
	if password != "" {
		if err := c.checkPassword(ctx, password); err != nil {
			return User{}, err
		}
	}
	groups := []any{}
	for _, g := range u.Groups {
		obj, err := c.memberGroup(ctx, g)
		if err != nil {
			return User{}, err
		}
		groups = append(groups, obj["pk"])
	}
	var created map[string]any
	if err := c.do(ctx, http.MethodPost, "core/users/", map[string]any{
		"username": u.Username, "name": u.Name, "email": u.Email, "is_active": true, "groups": groups,
	}, &created); err != nil {
		return User{}, err
	}
	if password != "" {
		if err := c.do(ctx, http.MethodPost, fmt.Sprintf("core/users/%v/set_password/", created["pk"]), map[string]any{"password": password}, nil); err != nil {
			return User{}, err
		}
	}
	u.Active = true
	return u, nil
}

// RemoveUser deletes a person. Superusers (their rights stay in authentik),
// service accounts (agents and the platform log in with them) and hidden
// accounts are refused. authentik deletes the person's tokens and sessions
// with them, so an open invite link and every app password end too.
func (c *Client) RemoveUser(ctx context.Context, username string) error {
	if internalUser(username) {
		return fmt.Errorf("user %q: %w", username, ErrNotFound)
	}
	u, err := c.find(ctx, "core/users/", url.Values{"username": {username}})
	if err != nil {
		return err
	}
	if u == nil {
		return fmt.Errorf("user %q: %w", username, ErrNotFound)
	}
	if serviceAccount(u) {
		return fmt.Errorf("user %q: %w", username, ErrServiceAccount)
	}
	if u["is_superuser"] == true {
		return fmt.Errorf("removing %q: %w", username, ErrSuperuser)
	}
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("core/users/%v/", u["pk"]), nil, nil)
}

// RemoveServiceAccount deletes a machine account, and with it every app
// password and token it holds; one that does not exist is gone already.
// It never deletes a person's account.
func (c *Client) RemoveServiceAccount(ctx context.Context, username string) error {
	if internalUser(username) {
		return fmt.Errorf("user %q: %w", username, ErrNotFound)
	}
	u, err := c.find(ctx, "core/users/", url.Values{"username": {username}})
	if err != nil || u == nil {
		return err
	}
	if !serviceAccount(u) {
		return fmt.Errorf("user %q is no service account: not removed", username)
	}
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("core/users/%v/", u["pk"]), nil, nil)
}

// EnsureServiceAccount creates a machine account if it is missing (no
// password login; it logs in with app passwords) and adds it to groups.
func (c *Client) EnsureServiceAccount(ctx context.Context, username string, groups ...string) error {
	switch _, err := c.userPK(ctx, username); {
	case errors.Is(err, ErrNotFound):
		if err := c.do(ctx, http.MethodPost, "core/users/", map[string]any{
			"username": username, "name": username, "type": "service_account", "is_active": true,
		}, nil); err != nil {
			return err
		}
	case err != nil:
		return err
	}
	for _, g := range groups {
		if err := c.EnsureGroup(ctx, g, username); err != nil {
			return err
		}
	}
	return nil
}

// RevokeAppPasswords deletes every app password of username, so none
// handed out before still logs in; a user that does not exist has none.
// The filters are only a hint (see find): a token is deleted only if it is
// an app password of that user.
func (c *Client) RevokeAppPasswords(ctx context.Context, username string) error {
	if internalUser(username) {
		return fmt.Errorf("user %q: %w", username, ErrNotFound)
	}
	u, err := c.find(ctx, "core/users/", url.Values{"username": {username}})
	if err != nil || u == nil {
		return err
	}
	pk := u["pk"]
	tokens, err := c.list(ctx, "core/tokens/", url.Values{"user__username": {username}, "intent": {"app_password"}})
	if err != nil {
		return err
	}
	for _, t := range tokens {
		if t["intent"] != "app_password" || fmt.Sprint(t["user"]) != fmt.Sprint(pk) {
			continue
		}
		err := c.do(ctx, http.MethodDelete, "core/tokens/"+url.PathEscape(fmt.Sprint(t["identifier"]))+"/", nil, nil)
		var ak *Error
		if err != nil && (!errors.As(err, &ak) || ak.Status != http.StatusNotFound) {
			return err
		}
	}
	return nil
}

var notSlug = regexp.MustCompile(`[^-a-zA-Z0-9_]`)

// CreateAppPassword creates a non-expiring app password for API logins
// (client credentials grant) and returns its key. authentik makes a token
// a caller without superuser rights creates its own, whatever user the
// request names: the owner is read back, and a token of anyone else is
// deleted and never handed out.
//
// A superuser gets none: an app password logs in to authentik too, so it
// would be a second, never expiring superuser credential.
func (c *Client) CreateAppPassword(ctx context.Context, username string) (string, error) {
	if internalUser(username) {
		return "", fmt.Errorf("user %q: %w", username, ErrNotFound)
	}
	u, err := c.find(ctx, "core/users/", url.Values{"username": {username}})
	if err != nil {
		return "", err
	}
	if u == nil {
		return "", fmt.Errorf("user %q: %w", username, ErrNotFound)
	}
	if u["is_superuser"] == true {
		return "", fmt.Errorf("app password for %q: %w", username, ErrSuperuser)
	}
	pk := u["pk"]
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	// A slug: an agent's account has a dot, a person's may have more.
	id := "cell-api-" + notSlug.ReplaceAllString(username, "-") + "-" + hex.EncodeToString(b)
	if err := c.do(ctx, http.MethodPost, "core/tokens/", map[string]any{
		"identifier": id, "intent": "app_password", "user": pk, "expiring": false, "description": "cell platform API",
	}, nil); err != nil {
		return "", err
	}
	var created struct {
		User any `json:"user"`
	}
	if err := c.do(ctx, http.MethodGet, "core/tokens/"+id+"/", nil, &created); err != nil {
		return "", err
	}
	if fmt.Sprint(created.User) != fmt.Sprint(pk) {
		err := fmt.Errorf("authentik: app password %s belongs to user %v, not %q (%v)", id, created.User, username, pk)
		if derr := c.do(ctx, http.MethodDelete, "core/tokens/"+id+"/", nil, nil); derr != nil {
			err = errors.Join(err, fmt.Errorf("deleting it: %w", derr))
		}
		return "", err
	}
	var key struct {
		Key string `json:"key"`
	}
	if err := c.do(ctx, http.MethodGet, "core/tokens/"+id+"/view_key/", nil, &key); err != nil {
		return "", err
	}
	return key.Key, nil
}

func (c *Client) ListGroups(ctx context.Context) ([]Group, error) {
	objs, err := c.list(ctx, "core/groups/", url.Values{"include_users": {"true"}})
	if err != nil {
		return nil, err
	}
	byPK := map[string]string{}
	for _, o := range objs {
		byPK[fmt.Sprint(o["pk"])] = fmt.Sprint(o["name"])
	}
	var groups []Group
	for _, o := range objs {
		g := Group{Name: fmt.Sprint(o["name"]), Kind: kindOf(o)}
		if internalGroup(g.Name) {
			continue
		}
		if ps, _ := o["parents"].([]any); len(ps) > 0 && !internalGroup(byPK[fmt.Sprint(ps[0])]) {
			g.Parent = byPK[fmt.Sprint(ps[0])]
		}
		for _, u := range names(o["users_obj"], "username") {
			if !internalUser(u) {
				g.Members = append(g.Members, u)
			}
		}
		groups = append(groups, g)
	}
	return groups, nil
}

// CreateGroup refuses control characters (Python's strip in authentik
// removes some that Go keeps) and trims the name as authentik does, so the
// reserved-name check sees the name authentik stores. A kind and parent
// make it a department or team in the same call.
func (c *Client) CreateGroup(ctx context.Context, g Group) (Group, error) {
	if strings.ContainsFunc(g.Name, unicode.IsControl) {
		return Group{}, fmt.Errorf("group %q: %w", g.Name, ErrInvalidName)
	}
	name := strings.TrimSpace(g.Name)
	if internalGroup(name) {
		return Group{}, fmt.Errorf("group %q: %w", name, ErrReserved)
	}
	obj := map[string]any{"name": name}
	if g.Kind != "" || g.Parent != "" {
		structureMu.Lock()
		defer structureMu.Unlock()
		fields, err := c.structure(ctx, name, nil, g.Kind, g.Parent)
		if err != nil {
			return Group{}, err
		}
		maps.Copy(obj, fields)
	}
	if err := c.do(ctx, http.MethodPost, "core/groups/", obj, nil); err != nil {
		return Group{}, err
	}
	return Group{Name: name, Kind: g.Kind, Parent: g.Parent}, nil
}

// SetGroupMembers makes exactly the given users members of the group.
func (c *Client) SetGroupMembers(ctx context.Context, group string, usernames []string) (Group, error) {
	g, err := c.memberGroup(ctx, group)
	if err != nil {
		return Group{}, err
	}
	pks := []any{}
	for _, u := range usernames {
		pk, err := c.userPK(ctx, u)
		if err != nil {
			return Group{}, err
		}
		pks = append(pks, pk)
	}
	if err := c.do(ctx, http.MethodPatch, fmt.Sprintf("core/groups/%v/", g["pk"]), map[string]any{"users": pks}, nil); err != nil {
		return Group{}, err
	}
	return Group{Name: group, Members: usernames}, nil
}

// ChangeGroupMembers adds and removes single users, each in one call of its
// own, and returns the group as it is afterwards.
func (c *Client) ChangeGroupMembers(ctx context.Context, group string, add, remove []string) (Group, error) {
	g, err := c.memberGroup(ctx, group)
	if err != nil {
		return Group{}, err
	}
	for op, users := range map[string][]string{"add_user": add, "remove_user": remove} {
		for _, u := range users {
			pk, err := c.userPK(ctx, u)
			if err != nil {
				return Group{}, err
			}
			if err := c.do(ctx, http.MethodPost, fmt.Sprintf("core/groups/%v/%s/", g["pk"], op), map[string]any{"pk": pk}, nil); err != nil {
				return Group{}, err
			}
		}
	}
	return c.group(ctx, group)
}

// EnsureGroup creates a group if missing and adds the given users to it.
func (c *Client) EnsureGroup(ctx context.Context, name string, members ...string) error {
	if _, err := c.groupObj(ctx, name); errors.Is(err, ErrNotFound) {
		if _, err := c.CreateGroup(ctx, Group{Name: name}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if len(members) == 0 {
		return nil
	}
	groups, err := c.ListGroups(ctx)
	if err != nil {
		return err
	}
	for _, g := range groups {
		if g.Name != name {
			continue
		}
		have := map[string]bool{}
		for _, m := range g.Members {
			have[m] = true
		}
		missing := false
		for _, m := range members {
			missing = missing || !have[m]
			have[m] = true
		}
		if !missing {
			return nil
		}
		var all []string
		for m := range have {
			all = append(all, m)
		}
		_, err := c.SetGroupMembers(ctx, name, all)
		return err
	}
	return nil
}

// EnsureAPIClient registers the platform API as an OAuth2 client that
// issues JWTs to users who log in with username and app password
// (client credentials grant). Its issuer is <authentik>/application/o/<slug>/.
// A tokenValidity (authentik's format, e.g. "minutes=5") sets how long its
// access tokens last; empty keeps authentik's default. gateway marks the
// MCP gateway's client: its tokens carry inherited groups, not only direct
// ones, and a person's own assistant signs in with it (E-140).
func (c *Client) EnsureAPIClient(ctx context.Context, slug, title, tokenValidity string, gateway bool) error {
	authz, invalidation, err := c.flows(ctx)
	if err != nil {
		return err
	}
	key, err := c.pk(ctx, "crypto/certificatekeypairs/", url.Values{"name": {"authentik Self-signed Certificate"}})
	if err != nil {
		return err
	}
	var mappings []any
	for _, scope := range []string{"openid", "email", "profile"} {
		pk, err := c.pk(ctx, "propertymappings/provider/scope/", url.Values{"managed": {"goauthentik.io/providers/oauth2/scope-" + scope}})
		if err != nil {
			return err
		}
		mappings = append(mappings, pk)
	}
	if gateway {
		pk, err := c.ensure(ctx, "propertymappings/provider/scope/", "pk", url.Values{"name": {allGroupsMapping}},
			map[string]any{"name": allGroupsMapping, "scope_name": "profile", "expression": allGroupsExpression})
		if err != nil {
			return err
		}
		mappings[len(mappings)-1] = pk
	}
	provider := map[string]any{
		"name":               slug,
		"authorization_flow": authz,
		"invalidation_flow":  invalidation,
		"client_type":        "public",
		"client_id":          slug,
		"signing_key":        key,
		"property_mappings":  mappings,
		"redirect_uris":      []map[string]string{},
		"grant_types":        []string{"client_credentials"},
		// See EnsureOIDC: sub is the account's id for the API.
		"sub_mode": "hashed_user_id",
	}
	if tokenValidity != "" {
		provider["access_token_validity"] = tokenValidity
	}
	if gateway {
		// An assistant (Claude, Claude Code, ...) signs the person in
		// with code and PKCE, asks them to consent, and keeps a refresh
		// token the person can revoke. App passwords keep working.
		offline, err := c.pk(ctx, "propertymappings/provider/scope/", url.Values{"managed": {"goauthentik.io/providers/oauth2/scope-offline_access"}})
		if err != nil {
			return err
		}
		consent, err := c.pk(ctx, "flows/instances/", url.Values{"slug": {"default-provider-authorization-explicit-consent"}})
		if err != nil {
			return err
		}
		provider["property_mappings"] = append(mappings, offline)
		provider["authorization_flow"] = consent
		provider["grant_types"] = []string{"client_credentials", "authorization_code", "refresh_token"}
		provider["refresh_token_validity"] = "days=30"
		provider["redirect_uris"] = assistantRedirects
	}
	providerPK, err := c.ensure(ctx, "providers/oauth2/", "pk", url.Values{"name": {slug}}, provider)
	if err != nil {
		return err
	}
	return c.ensureApplication(ctx, slug, title, "", providerPK)
}

// assistantRedirects are where an assistant may receive the person's
// sign-in: claude.ai's connectors, and any port on the person's own device
// (Claude Code, MCP Inspector, ...; RFC 8252). A web client with another
// callback needs an entry here.
var assistantRedirects = []map[string]string{
	{"matching_mode": "strict", "url": "https://claude.ai/api/mcp/auth_callback", "redirect_uri_type": "authorization"},
	{"matching_mode": "strict", "url": "https://claude.com/api/mcp/auth_callback", "redirect_uri_type": "authorization"},
	{"matching_mode": "regex", "url": loopbackRedirect, "redirect_uri_type": "authorization"},
}

// loopbackRedirect allows the loopback host itself, not a name that starts
// like it (localhost.evil.example) or one hidden behind credentials
// (localhost:1@evil.example).
const loopbackRedirect = `^http://(localhost|127\.0\.0\.1|\[::1\])(:[0-9]{1,5})?(/[^#]*)?$`

// denyPolicy never passes. Bound to every restricted application, it keeps
// the application closed when authentik deletes the last group or user
// binding along with its group or user: without bindings it would pass
// everyone. The applications pass when any binding passes.
const denyPolicy = "cell-deny"

// EnsureAccess limits an application to members of the given groups, or to
// its owner alone when owner is set (a personal app, E-189). No groups and
// no owner means everyone may use it (authentik passes without bindings).
// New bindings come before old ones go, so a failure halfway leaves the
// application restricted, never open.
func (c *Client) EnsureAccess(ctx context.Context, slug string, groups []string, owner string) error {
	app, err := c.findApplication(ctx, slug)
	if err != nil {
		return err
	}
	if app == nil {
		return fmt.Errorf("application %q: %w", slug, ErrNotFound)
	}
	deny, err := c.ensure(ctx, "policies/expression/", "pk", url.Values{"name": {denyPolicy}},
		map[string]any{"name": denyPolicy, "expression": "return False"})
	if err != nil {
		return err
	}
	// want maps "group:<pk>", "user:<pk>" or "policy:<pk>" to the binding's
	// field and pk.
	type subject struct {
		field string
		pk    any
	}
	want := map[string]subject{}
	for _, name := range groups {
		g, err := c.groupObj(ctx, name)
		if err != nil {
			return err
		}
		want["group:"+fmt.Sprint(g["pk"])] = subject{"group", g["pk"]}
	}
	if owner != "" {
		pk, err := c.userPK(ctx, owner)
		if err != nil {
			return err
		}
		want = map[string]subject{"user:" + fmt.Sprint(pk): {"user", pk}}
	}
	if len(want) > 0 {
		want["policy:"+fmt.Sprint(deny)] = subject{"policy", deny}
	}
	bindings, err := c.list(ctx, "policies/bindings/", url.Values{"target": {fmt.Sprint(app["pk"])}})
	if err != nil {
		return err
	}
	have := map[string]bool{}
	var obsolete []map[string]any
	for _, b := range bindings {
		if fmt.Sprint(b["target"]) != fmt.Sprint(app["pk"]) {
			continue
		}
		var key string
		switch {
		case b["group"] != nil:
			key = "group:" + fmt.Sprint(b["group"])
		case b["user"] != nil:
			key = "user:" + fmt.Sprint(b["user"])
		case fmt.Sprint(b["policy"]) == fmt.Sprint(deny):
			key = "policy:" + fmt.Sprint(deny)
		default:
			continue // a policy someone else bound
		}
		if _, ok := want[key]; ok {
			have[key] = true
		} else {
			obsolete = append(obsolete, b)
		}
	}
	order := len(bindings)
	for key, s := range want {
		if have[key] {
			continue
		}
		order++
		if err := c.do(ctx, http.MethodPost, "policies/bindings/", map[string]any{
			"target": app["pk"], s.field: s.pk, "order": order, "enabled": true, "negate": false, "timeout": 30,
		}, nil); err != nil {
			return err
		}
	}
	for _, b := range obsolete {
		if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("policies/bindings/%v/", b["pk"]), nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// LastUse is when username last signed in to the application at the cell's
// login (its newest authorize_application event); zero when never or when
// the application does not exist. A result that does not match the filters
// is an error, never a zero: a caller removes apps by it (E-192).
func (c *Client) LastUse(ctx context.Context, slug, username string) (time.Time, error) {
	app, err := c.findApplication(ctx, slug)
	if err != nil || app == nil {
		return time.Time{}, err
	}
	pk := strings.ReplaceAll(fmt.Sprint(app["pk"]), "-", "")
	q := url.Values{"action": {"authorize_application"}, "username": {username}, "context_authorized_app": {pk},
		"ordering": {"-created"}, "page_size": {"1"}}
	var res struct {
		Results []struct {
			Created time.Time `json:"created"`
			User    struct {
				Username string `json:"username"`
			} `json:"user"`
			Context struct {
				App struct {
					PK string `json:"pk"`
				} `json:"authorized_application"`
			} `json:"context"`
		} `json:"results"`
	}
	if err := c.do(ctx, http.MethodGet, "events/events/?"+q.Encode(), nil, &res); err != nil {
		return time.Time{}, err
	}
	if len(res.Results) == 0 {
		return time.Time{}, nil
	}
	e := res.Results[0]
	if e.User.Username != username || strings.ReplaceAll(e.Context.App.PK, "-", "") != pk {
		return time.Time{}, fmt.Errorf("authentik: the event list ignored its filters (user %q, application %q)", e.User.Username, e.Context.App.PK)
	}
	return e.Created, nil
}

// CheckAccess tells whether a person passes the login policy of the
// application slug: the check authentik makes when they open the app
// (E-144). for_user counts only for a superuser, so the platform's account
// must be one; authentik's check skips whether the account is locked, so
// that is checked here.
func (c *Client) CheckAccess(ctx context.Context, slug, username string) (bool, error) {
	var me struct {
		User struct {
			Superuser bool `json:"is_superuser"`
		} `json:"user"`
	}
	if err := c.do(ctx, http.MethodGet, "core/users/me/", nil, &me); err != nil {
		return false, err
	}
	if !me.User.Superuser {
		return false, fmt.Errorf("authentik: the platform's account is no superuser, so it cannot check access for %q", username)
	}
	if internalUser(username) {
		return false, nil
	}
	u, err := c.find(ctx, "core/users/", url.Values{"username": {username}})
	if err != nil {
		return false, err
	}
	if u == nil || u["is_active"] != true {
		return false, nil // removed or locked: passes nothing
	}
	var out struct {
		Passing bool `json:"passing"`
	}
	path := "core/applications/" + url.PathEscape(slug) + "/check_access/?for_user=" + url.QueryEscape(fmt.Sprint(u["pk"]))
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return false, err
	}
	return out.Passing, nil
}
