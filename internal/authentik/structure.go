package authentik

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

// Departments and teams. authentik nests groups through their parents and
// passes app access down, so a team may use its department's apps. The
// platform keeps it to two levels: a department has no parent, a team has
// exactly one, a department. So the nesting has no cycles, which authentik
// would allow.

const (
	KindDepartment = "department"
	KindTeam       = "team"
	// kindAttr is the group attribute that holds the kind; none is a plain group.
	kindAttr = "cell/kind"
)

// ErrStructure is returned for a department or team that breaks the two
// levels.
var ErrStructure = errors.New("a team belongs to one department, a department to none, and a department with teams stays one")

// structureMu keeps two changes from building three levels or a cycle
// between them. ponytail: one lock per process, enough for the one API pod,
// which an update replaces without overlap (strategy Recreate); more pods
// need a lock in the platform DB (pg_advisory_lock).
var structureMu sync.Mutex

func kindOf(o map[string]any) string {
	attrs, _ := o["attributes"].(map[string]any)
	switch k, _ := attrs[kindAttr].(string); k {
	case KindDepartment, KindTeam:
		return k
	}
	return ""
}

// structure checks a group's new kind and parent and returns the fields to
// write. g is nil for a new group. The caller holds structureMu.
func (c *Client) structure(ctx context.Context, name string, g map[string]any, kind, parent string) (map[string]any, error) {
	if kind != "" && kind != KindDepartment && kind != KindTeam || (kind == KindTeam) != (parent != "") || parent == name {
		return nil, fmt.Errorf("group %q: %w", name, ErrStructure)
	}
	// The role groups open the console and the mesh: nothing nests in or
	// under them, or their access would pass down.
	if strings.HasPrefix(name, "cell-") || strings.HasPrefix(parent, "cell-") {
		return nil, fmt.Errorf("group %q: %w", name, ErrReserved)
	}
	attrs := map[string]any{}
	if g != nil {
		old, _ := g["attributes"].(map[string]any)
		for k, v := range old {
			attrs[k] = v
		}
		if kind != KindDepartment {
			all, err := c.list(ctx, "core/groups/", nil)
			if err != nil {
				return nil, err
			}
			for _, o := range all {
				ps, _ := o["parents"].([]any)
				for _, p := range ps {
					if fmt.Sprint(p) == fmt.Sprint(g["pk"]) {
						return nil, fmt.Errorf("group %q has teams: %w", name, ErrStructure)
					}
				}
			}
		}
	}
	parents := []any{}
	if parent != "" {
		p, err := c.memberGroup(ctx, parent)
		if err != nil {
			return nil, err
		}
		if kindOf(p) != KindDepartment {
			return nil, fmt.Errorf("%q is no department: %w", parent, ErrStructure)
		}
		parents = append(parents, p["pk"])
	}
	if kind == "" {
		delete(attrs, kindAttr)
	} else {
		attrs[kindAttr] = kind
	}
	return map[string]any{"attributes": attrs, "parents": parents}, nil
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
	fields, err := c.structure(ctx, name, g, kind, parent)
	if err != nil {
		return Group{}, err
	}
	if err := c.do(ctx, http.MethodPatch, fmt.Sprintf("core/groups/%v/", g["pk"]), fields, nil); err != nil {
		return Group{}, err
	}
	return c.group(ctx, name)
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

// allGroupsMapping lists inherited groups in the token's groups claim,
// where authentik's own profile mapping lists direct ones only. The MCP
// gateway needs them: its rule checks the claim against an app's groups,
// and a team may use its department's apps. The platform API keeps the
// direct groups, so its roles never pass down.
const allGroupsMapping = "cell-profile-all-groups"

const allGroupsExpression = `return {
    "name": request.user.name,
    "preferred_username": request.user.username,
    "nickname": request.user.username,
    "groups": [group.name for group in request.user.all_groups()],
}`
