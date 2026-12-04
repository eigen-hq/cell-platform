package keycloak

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"unicode"
)

type Group struct {
	Name    string
	Members []string
	// Kind is KindDepartment, KindTeam or empty for a plain group.
	Kind string
	// Parent is the group whose apps this one may use: a team's department.
	Parent string
}

// Departments and teams. Keycloak nests groups and passes role mappings
// down, so a team may use its department's apps. The platform keeps it to
// two levels: a department has no parent, a team has exactly one, a
// department. Groups are known by name, so a name is unique at every level.

const (
	KindDepartment = "department"
	KindTeam       = "team"
	// kindAttr is the group attribute that holds the kind; none is a plain group.
	kindAttr = "cell-kind"
)

// ErrStructure is returned for a department or team that breaks the two
// levels.
var ErrStructure = errors.New("a team belongs to one department, a department to none, and a department with teams stays one")

// structureMu keeps two changes from building three levels, a cycle or two
// groups of one name. ponytail: one lock per process, enough for the one
// API pod, which an update replaces without overlap (strategy Recreate);
// more pods need a lock in the platform DB (pg_advisory_lock).
var structureMu sync.Mutex

// kgroup is a group as the admin API returns it.
type kgroup struct {
	ID         string              `json:"id"`
	Name       string              `json:"name"`
	Path       string              `json:"path"`
	ParentID   string              `json:"parentId"`
	Attributes map[string][]string `json:"attributes"`
}

func (g kgroup) kind() string {
	if k := g.Attributes[kindAttr]; len(k) > 0 && (k[0] == KindDepartment || k[0] == KindTeam) {
		return k[0]
	}
	return ""
}

// groups reads every group of the realm, those below others included.
func (c *Client) groups(ctx context.Context) ([]kgroup, error) {
	var top []kgroup
	if err := c.do(ctx, http.MethodGet, "groups?briefRepresentation=false&max=100000", nil, &top); err != nil {
		return nil, err
	}
	var all []kgroup
	var walk func([]kgroup) error
	walk = func(gs []kgroup) error {
		for _, g := range gs {
			all = append(all, g)
			var children []kgroup
			if err := c.do(ctx, http.MethodGet, "groups/"+g.ID+"/children?briefRepresentation=false&max=100000", nil, &children); err != nil {
				return err
			}
			if err := walk(children); err != nil {
				return err
			}
		}
		return nil
	}
	return all, walk(top)
}

// members are a group's direct members, hidden accounts left out.
func (c *Client) members(ctx context.Context, groupID string) ([]kuser, error) {
	var us []kuser
	if err := c.do(ctx, http.MethodGet, "groups/"+groupID+"/members?briefRepresentation=true&max=100000", nil, &us); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(us, func(u kuser) bool { return hiddenUser(u.Username) }), nil
}

// grantsSuperuser reports whether the group or one of its ancestors holds
// realm-admin (supers): Keycloak passes role mappings down to every
// descendant group. A parent missing from the list counts as granting it.
func grantsSuperuser(all []kgroup, g kgroup, supers map[string]bool) bool {
	for range len(all) + 1 {
		if supers[g.ID] {
			return true
		}
		if g.ParentID == "" {
			return false
		}
		i := slices.IndexFunc(all, func(p kgroup) bool { return p.ID == g.ParentID })
		if i < 0 {
			return true
		}
		g = all[i]
	}
	return true
}

func byName(all []kgroup, name string) (kgroup, bool) {
	i := slices.IndexFunc(all, func(g kgroup) bool { return g.Name == name })
	if i < 0 {
		return kgroup{}, false
	}
	return all[i], true
}

// memberGroup finds a group whose members the API may change: none that
// makes its members superusers, itself or through a parent group.
func (c *Client) memberGroup(ctx context.Context, name string) (kgroup, error) {
	all, err := c.groups(ctx)
	if err != nil {
		return kgroup{}, err
	}
	g, ok := byName(all, name)
	if !ok {
		return kgroup{}, fmt.Errorf("group %q: %w", name, ErrNotFound)
	}
	_, supers, err := c.superusers(ctx)
	if err != nil {
		return kgroup{}, err
	}
	if grantsSuperuser(all, g, supers) {
		return kgroup{}, fmt.Errorf("group %q: %w", name, ErrSuperuser)
	}
	return g, nil
}

func (c *Client) ListGroups(ctx context.Context) ([]Group, error) {
	all, err := c.groups(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, g := range all {
		names[g.ID] = g.Name
	}
	groups := make([]Group, 0, len(all))
	for _, g := range all {
		us, err := c.members(ctx, g.ID)
		if err != nil {
			return nil, err
		}
		out := Group{Name: g.Name, Kind: g.kind(), Parent: names[g.ParentID], Members: []string{}}
		for _, u := range us {
			out.Members = append(out.Members, u.Username)
		}
		groups = append(groups, out)
	}
	return groups, nil
}

// group reads one group as ListGroups shows it.
func (c *Client) group(ctx context.Context, name string) (Group, error) {
	groups, err := c.ListGroups(ctx)
	if err != nil {
		return Group{}, err
	}
	for _, g := range groups {
		if g.Name == name {
			return g, nil
		}
	}
	return Group{}, fmt.Errorf("group %q: %w", name, ErrNotFound)
}

// structure checks a group's new kind and parent and returns the parent
// (zero for none) and the attributes to write. g is nil for a new group.
// The caller holds structureMu.
func (c *Client) structure(ctx context.Context, all []kgroup, name string, g *kgroup, kind, parent string) (kgroup, map[string][]string, error) {
	if kind != "" && kind != KindDepartment && kind != KindTeam || (kind == KindTeam) != (parent != "") || parent == name {
		return kgroup{}, nil, fmt.Errorf("group %q: %w", name, ErrStructure)
	}
	// The role groups open the console and the mesh: nothing nests in or
	// under them, or their access would pass down.
	if strings.HasPrefix(name, "cell-") || strings.HasPrefix(parent, "cell-") {
		return kgroup{}, nil, fmt.Errorf("group %q: %w", name, ErrReserved)
	}
	attrs := map[string][]string{}
	if g != nil {
		for k, v := range g.Attributes {
			attrs[k] = v
		}
		if kind != KindDepartment && slices.ContainsFunc(all, func(o kgroup) bool { return o.ParentID == g.ID }) {
			return kgroup{}, nil, fmt.Errorf("group %q has teams: %w", name, ErrStructure)
		}
	}
	var p kgroup
	if parent != "" {
		var err error
		if p, err = c.memberGroup(ctx, parent); err != nil {
			return kgroup{}, nil, err
		}
		if p.kind() != KindDepartment {
			return kgroup{}, nil, fmt.Errorf("%q is no department: %w", parent, ErrStructure)
		}
	}
	if kind == "" {
		delete(attrs, kindAttr)
	} else {
		attrs[kindAttr] = []string{kind}
	}
	return p, attrs, nil
}

// CreateGroup creates a group; a kind and parent make it a department or
// team in the same call.
func (c *Client) CreateGroup(ctx context.Context, g Group) (Group, error) {
	if strings.ContainsFunc(g.Name, unicode.IsControl) {
		return Group{}, fmt.Errorf("group %q: %w", g.Name, ErrInvalidName)
	}
	name := strings.TrimSpace(g.Name)
	structureMu.Lock()
	defer structureMu.Unlock()
	all, err := c.groups(ctx)
	if err != nil {
		return Group{}, err
	}
	if _, ok := byName(all, name); ok {
		return Group{}, &Error{Method: http.MethodPost, Path: "groups", Status: http.StatusConflict, Body: fmt.Sprintf("a group named %q exists", name)}
	}
	obj := map[string]any{"name": name}
	path := "groups"
	if g.Kind != "" || g.Parent != "" {
		p, attrs, err := c.structure(ctx, all, name, nil, g.Kind, g.Parent)
		if err != nil {
			return Group{}, err
		}
		obj["attributes"] = attrs
		if p.ID != "" {
			path = "groups/" + p.ID + "/children"
		}
	}
	if _, err := c.create(ctx, path, obj); err != nil {
		return Group{}, err
	}
	return Group{Name: name, Kind: g.Kind, Parent: g.Parent, Members: []string{}}, nil
}

// SetGroupStructure makes a group a department, a team of a department, or
// a plain group again.
func (c *Client) SetGroupStructure(ctx context.Context, name, kind, parent string) (Group, error) {
	structureMu.Lock()
	defer structureMu.Unlock()
	g, err := c.memberGroup(ctx, name)
	if err != nil {
		return Group{}, err
	}
	all, err := c.groups(ctx)
	if err != nil {
		return Group{}, err
	}
	p, attrs, err := c.structure(ctx, all, name, &g, kind, parent)
	if err != nil {
		return Group{}, err
	}
	if p.ID != g.ParentID {
		// Moving keeps the id, so members and role mappings stay.
		to := "groups"
		if p.ID != "" {
			to = "groups/" + p.ID + "/children"
		}
		if err := c.do(ctx, http.MethodPost, to, map[string]any{"id": g.ID, "name": g.Name}, nil); err != nil {
			return Group{}, err
		}
	}
	if err := c.do(ctx, http.MethodPut, "groups/"+g.ID, map[string]any{"name": g.Name, "attributes": attrs}, nil); err != nil {
		return Group{}, err
	}
	return c.group(ctx, name)
}

// setMember adds (in) or removes a person from a group.
func (c *Client) setMember(ctx context.Context, g kgroup, username string, in bool) error {
	u, err := c.user(ctx, username)
	if err != nil {
		return err
	}
	method := http.MethodDelete
	if in {
		method = http.MethodPut
	}
	return c.do(ctx, method, "users/"+u.ID+"/groups/"+g.ID, nil, nil)
}

// SetGroupMembers makes exactly the given users members of the group.
func (c *Client) SetGroupMembers(ctx context.Context, group string, usernames []string) (Group, error) {
	g, err := c.memberGroup(ctx, group)
	if err != nil {
		return Group{}, err
	}
	have, err := c.members(ctx, g.ID)
	if err != nil {
		return Group{}, err
	}
	// Every new member first, so a name that does not exist fails before
	// anyone is removed.
	for _, u := range usernames {
		if err := c.setMember(ctx, g, u, true); err != nil {
			return Group{}, err
		}
	}
	for _, u := range have {
		if !slices.ContainsFunc(usernames, func(n string) bool { return strings.EqualFold(n, u.Username) }) {
			if err := c.do(ctx, http.MethodDelete, "users/"+u.ID+"/groups/"+g.ID, nil, nil); err != nil {
				return Group{}, err
			}
		}
	}
	return c.group(ctx, group)
}

// ChangeGroupMembers adds and removes single users and returns the group as
// it is afterwards.
func (c *Client) ChangeGroupMembers(ctx context.Context, group string, add, remove []string) (Group, error) {
	g, err := c.memberGroup(ctx, group)
	if err != nil {
		return Group{}, err
	}
	for _, u := range add {
		if err := c.setMember(ctx, g, u, true); err != nil {
			return Group{}, err
		}
	}
	for _, u := range remove {
		if err := c.setMember(ctx, g, u, false); err != nil {
			return Group{}, err
		}
	}
	return c.group(ctx, group)
}

// EnsureGroup creates a group if missing and adds the given users to it.
func (c *Client) EnsureGroup(ctx context.Context, name string, members ...string) error {
	g, err := c.memberGroup(ctx, name)
	if errors.Is(err, ErrNotFound) {
		if _, err := c.CreateGroup(ctx, Group{Name: name}); err != nil {
			return err
		}
		g, err = c.memberGroup(ctx, name)
	}
	if err != nil {
		return err
	}
	for _, m := range members {
		if err := c.setMember(ctx, g, m, true); err != nil {
			return err
		}
	}
	return nil
}
