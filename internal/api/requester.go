package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/store"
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
func (s *Server) requesterOf(ctx context.Context, r cellv1.Requester) (*keycloak.User, error) {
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
	u, err := s.activeRequester(ctx, task.Name, task.Requester, task.For)
	if err != nil {
		return nil, err
	}
	role := RoleOf(u.Groups)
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
	_, err = s.activeRequester(ctx, t.Name, t.Spec.Requester, ranUnder(t))
	return err
}

// activeRequester is the account of the person task works for; it refuses
// one that is no longer active or lost ran, the role the task ran under
// (E-234).
func (s *Server) activeRequester(ctx context.Context, task string, r cellv1.Requester, ran string) (*keycloak.User, error) {
	u, err := s.requesterOf(ctx, r)
	switch {
	case err != nil:
		return nil, err
	case u == nil:
		return nil, errorf(http.StatusForbidden, "task %s works for %s, who has no active account: nothing runs for them", task, r.Name)
	case rank[RoleOf(u.Groups)] < rank[ran]:
		return nil, errorf(http.StatusForbidden, "task %s works for %s, who lost the role (%s) it ran under", task, u.Username, ran)
	}
	return u, nil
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

// carriesOut are the agent calls that take what a task read past the person
// it works for: a note other tasks read, an outside tool, a remote agent
// (E-236). An app's tools run with that person's own login and stay open.
var carriesOut = map[string]bool{
	"POST /v0/notes": true, "PUT /v0/notes/{id}": true, "DELETE /v0/notes/{id}": true,
	"POST /v0/mcp-servers/{name}/tools/{tool}": true, "POST /v0/remote-agents/{name}/messages": true,
}

// privateEntry is an entry neither everyone nor the admins read, or one
// its app checks per person (E-241): an agent reads it only for the person
// its task works for (E-236).
func privateEntry(e store.ContextEntry) bool {
	return slices.Contains(e.Readers, store.ReadersCheck) ||
		!slices.Contains(e.Readers, store.ReadersAll) && !slices.Contains(e.Readers, store.Group(GroupAdmins))
}

// readPrivate marks the caller's task when what it read holds a private
// entry (E-236).
func (s *Server) readPrivate(ctx context.Context, c *Caller, es []store.ContextEntry) error {
	if task := taskOf(ctx); c.Role == RoleAgent && !task.Private && slices.ContainsFunc(es, privateEntry) {
		return s.taint(ctx, task.Name)
	}
	return nil
}

// taint marks task name private, and the tasks above it first: each reads
// the answer of the one it asked for, and a task marked has its parents
// marked (E-236). Messages other people queued for it before are dropped:
// they would reach the agent after it read what they may not.
func (s *Server) taint(ctx context.Context, name string) error {
	var t cellv1.Task
	if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &t); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil || t.Status.Private {
		return err
	}
	if p := t.Spec.Parent; p != "" {
		if err := s.taint(ctx, p); err != nil {
			return err
		}
	}
	// Not between a transcript post's read of the task and its write: what
	// the mark drops does not go in after it; nor between the list and the
	// create of a child it asks for, which takes the mark (newChild).
	asking.Lock()
	defer asking.Unlock()
	appending.Lock()
	defer appending.Unlock()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &t); err != nil {
			return err
		}
		t.Status.Private = true
		t.Status.Queued = slices.DeleteFunc(t.Status.Queued, func(r cellv1.TaskReply) bool { return others(&t, r) })
		// So does one the next run has yet to read; one a run took up
		// just before stays out of its transcript (dropped).
		switch r := t.Status.Reply; {
		case t.Status.Phase != cellv1.RunPending || r == nil || !others(&t, *r):
		case r.ByID == "":
			// The operator's news of another's rejection: the reason
			// stays on the change, the news goes on.
			if head, _, ok := strings.Cut(r.Text, "): "); ok {
				r.Text = head + ")."
			}
			r.Via = ViaPlatform
		default:
			t.Status.Reply = &cellv1.TaskReply{By: r.By, At: r.At, Via: ViaPlatform, Text: fmt.Sprintf("A message from %s was dropped: this task read what only %s reads.", r.By, t.Spec.Requester.Name)}
		}
		return s.Kube.Status().Update(ctx, &t)
	})
}

// ViaPlatform marks a reply the platform writes for a person (E-236).
const ViaPlatform = cellv1.ViaPlatform

// others tells whether r is a message to task t from another person, or an
// outside agent holding its person's token: a private task drops it (E-236).
func others(t *cellv1.Task, r cellv1.TaskReply) bool {
	return r.Change == "" && r.Via != ViaPlatform && (r.ByID != t.Spec.Requester.ID || r.Via == ViaA2A) && !strings.HasPrefix(r.By, cell.AgentPrefix)
}

// stillOpen refuses what an agent's call sends out of its task once a call
// it made in parallel marked the task (E-236): checked right before it goes.
func (s *Server) stillOpen(ctx context.Context) error {
	task := taskOf(ctx)
	if agentOf(ctx) == nil || task.Name == "" {
		return nil
	}
	t, err := s.task(ctx, task.Name)
	if err != nil {
		return err
	}
	if t.IsPrivate() {
		return errorf(http.StatusForbidden, "task %s read what only %s reads: it calls no outside tool and messages no remote agent", t.Name, t.Spec.Requester.Name)
	}
	return nil
}

// onlyRequester refuses a reply to a private task from anyone but the
// person it works for, and from an outside agent holding their token; the
// agent that asked for a child task still answers its question (E-236).
func onlyRequester(ctx context.Context, c *Caller, t *cellv1.Task) error {
	if !t.IsPrivate() || c.ID != "" && c.ID == t.Spec.Requester.ID && c.Via != ViaA2A || c.Role == RoleAgent && t.Spec.Parent != "" && taskOf(ctx).Name == t.Spec.Parent {
		return nil
	}
	return errorf(http.StatusForbidden, "task %s read what only %s reads: only %s replies to it", t.Name, t.Spec.Requester.Name, t.Spec.Requester.Name)
}
