package api

import (
	"context"
	"net/http"
	"slices"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/authentik"
)

// asRequester are the agent calls a person who is no admin makes through
// their task although their role does not reach the route: an app's tools
// run with that person's own login (E-143), and a child task works for the
// same person and is checked the same way (E-165).
var asRequester = map[string]bool{
	"GET /v0/apps/{name}/tools": true, "POST /v0/apps/{name}/tools/{tool}": true,
	"POST /v0/agents/{name}/messages": true, "GET /v0/agents/{name}/tasks/{id}": true,
}

// requesterOf is the account of the person a task works for, as the
// identity knows it now: nil for a task the operator opened or a person's
// account that is gone, locked or another one of the same name (E-227).
// ponytail: asks the identity on every agent call; cache like rights if
// that shows in the agent's step times.
func (s *Server) requesterOf(ctx context.Context, r cellv1.Requester) (*authentik.User, error) {
	if r.Kind != "Human" || r.ID == "" {
		return nil, nil
	}
	users, err := s.Identity.ListUsers(ctx)
	if err != nil {
		return nil, identityError(err)
	}
	for _, u := range users {
		if u.UID == r.ID && u.Active {
			return &u, nil
		}
	}
	return nil, nil
}

// forRequester narrows an agent's call in a task to what the person the
// task works for may do (E-234): the call needs their role too, and what it
// reads it reads as they would (Caller.For). An admin's task and the
// operator's keep the agent's rights; a person's task whose account is no
// longer active, or who lost the role it ran under, gets nothing: what it
// read stays in its conversation.
func (s *Server) forRequester(ctx context.Context, c *Caller, rt route) (*Caller, error) {
	task := taskOf(ctx)
	if task.Requester.Kind != "Human" {
		return c, nil
	}
	u, err := s.requesterOf(ctx, task.Requester)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, errorf(http.StatusForbidden, "task %s works for %s, who has no active account: nothing runs for them", task.Name, task.Requester.Name)
	}
	role := RoleOf(u.Groups)
	if rank[role] < rank[task.For] {
		return nil, errorf(http.StatusForbidden, "task %s works for %s, who lost the role (%s) it ran under", task.Name, u.Username, task.For)
	}
	// Nor does a role gained since widen it: the model check holds the
	// task to the role it ran under.
	if task.For != "" {
		role = task.For
	}
	if role == RoleAdmin {
		return c, nil
	}
	call := rt.method + " " + rt.path
	if rank[role] < rank[rt.role] && !granted[role][call] && !asRequester[call] {
		return nil, errorf(http.StatusForbidden, "task %s works for %s, whose role (%s) may not call %s: an admin can", task.Name, u.Username, role, call)
	}
	narrow := *c
	narrow.For = role
	return &narrow, nil
}

// stillFor refuses a model call of a running task whose person's account is
// no longer active or lost the role the task ran under: its conversation
// holds what that role read (E-234). Model calls go to the gateway, not
// through the API: the agent asks here before each one.
func (s *Server) stillFor(ctx context.Context, name string) error {
	t, err := s.task(ctx, name)
	if err != nil || t.Spec.Requester.Kind != "Human" {
		return err
	}
	u, err := s.requesterOf(ctx, t.Spec.Requester)
	switch {
	case err != nil:
		return err
	case u == nil:
		return errorf(http.StatusForbidden, "task %s works for %s, who has no active account: nothing runs for them", t.Name, t.Spec.Requester.Name)
	case rank[RoleOf(u.Groups)] < rank[ranUnder(t)]:
		return errorf(http.StatusForbidden, "task %s works for %s, who lost the role (%s) it ran under", t.Name, u.Username, ranUnder(t))
	}
	return nil
}

// capped are the groups a task reads the index as: none above the role it
// ran under, which a role gained since does not widen (E-234).
func capped(groups []string, role string) []string {
	if role == "" {
		return groups
	}
	return slices.DeleteFunc(slices.Clone(groups), func(g string) bool { return rank[RoleOf([]string{g})] > rank[role] })
}

// ranUnder is the role a person's task ran under. One that ran before the
// role was recorded ran for an admin: only admins open tasks (E-141). A
// child not yet run keeps its parent's: its input may hold what the parent
// read.
func ranUnder(t *cellv1.Task) string {
	switch {
	case t.Status.For != "":
		return t.Status.For
	case t.Status.StartedAt != nil:
		return RoleAdmin
	}
	return t.Annotations[forAnnotation]
}

// forAnnotation holds the role a child's parent ran under (E-234).
var forAnnotation = cellv1.GroupVersion.Group + "/for"
