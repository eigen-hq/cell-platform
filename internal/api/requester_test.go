package api

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/authentik"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// An agent's call in a task has only the rights both the agent and the
// person the task works for have (E-234).
func TestAgentCallsWithRequesterRights(t *testing.T) {
	viewers := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "viewer-ask", Annotations: map[string]string{assistantAnnotation: "false"}},
		Spec:   cellv1.TaskSpec{Kind: "diagnose", App: "notes", Requester: cellv1.Requester{Kind: "Human", Name: "viewer-user", ID: "uid-viewer-user"}},
		Status: cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}}
	h := newHarness(t, installed("notes", "oidc"), viewers)
	id := h.server.Identity.(*fakeIdentity)
	id.users["viewer-user"] = authentik.User{UID: "uid-viewer-user", Username: "viewer-user", Active: true, Groups: []string{GroupViewers}}

	// The admin's task keeps the agent's rights.
	h.agentTask = agentWork
	if code, _ := h.do("GET", "/v0/apps/notes/logs", "agent", nil); code == 403 {
		t.Errorf("logs in an admin's task: %d", code)
	}
	_, body := h.do("GET", "/v0/apps/notes", "agent", nil)
	if !strings.Contains(string(mustJSON(field(body, "spec"))), "version") {
		t.Errorf("admin's task reads the spec as an agent: %v", field(body, "spec"))
	}

	h.agentTask = "viewer-ask"
	for _, call := range [][2]string{{"GET", "/v0/apps/notes/logs"}, {"GET", "/v0/apps/notes/pods"}, {"GET", "/v0/mcp-servers"}} {
		if code, body := h.do(call[0], call[1], "agent", nil); code != 403 || !strings.Contains(field(body, "error").(string), "viewer-user") {
			t.Errorf("%s in a viewer's task: %d %v", call[1], code, body)
		}
	}
	if code, _ := h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"version": "2"}, "reason": "x"}); code != 403 {
		t.Errorf("proposal in a viewer's task: %d", code)
	}
	// What a viewer may read, the agent reads as a viewer.
	code, body := h.do("GET", "/v0/apps/notes", "agent", nil)
	if spec := string(mustJSON(field(body, "spec"))); code != 200 || strings.Contains(spec, "version") || !strings.Contains(spec, "access") {
		t.Errorf("app in a viewer's task: %d %s", code, spec)
	}
	// An app's tools run with the viewer's own login (E-143).
	if code, body := h.do("GET", "/v0/apps/notes/tools", "agent", nil); code == 403 && strings.Contains(field(body, "error").(string), "may not call") {
		t.Errorf("app tools in a viewer's task: %d %v", code, body)
	}

	// A task that ran for an admin, now a viewer, makes no call any more:
	// a tool call in flight would carry what it read as an admin.
	demoted := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "demoted-ask", Annotations: map[string]string{assistantAnnotation: "false"}},
		Spec:   cellv1.TaskSpec{Kind: "diagnose", App: "notes", Requester: cellv1.Requester{Kind: "Human", Name: "viewer-user", ID: "uid-viewer-user"}},
		Status: cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount, For: RoleAdmin}}
	if err := h.kube.Create(context.Background(), demoted); err != nil {
		t.Fatal(err)
	}
	if err := h.kube.Status().Update(context.Background(), demoted); err != nil {
		t.Fatal(err)
	}
	h.agentTask = "demoted-ask"
	if code, body := h.do("GET", "/v0/apps/notes/tools", "agent", nil); code != 403 || !strings.Contains(field(body, "error").(string), "lost the role") {
		t.Errorf("a call after the person lost the role: %d %v", code, body)
	}
	h.agentTask = "viewer-ask"

	// A task that ran for a viewer, now an admin, still reads as a viewer.
	var tk cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "viewer-ask"}, &tk); err != nil {
		t.Fatal(err)
	}
	tk.Status.For = RoleViewer
	if err := h.kube.Status().Update(context.Background(), &tk); err != nil {
		t.Fatal(err)
	}
	promoted := id.users["viewer-user"]
	promoted.Groups = []string{GroupAdmins}
	id.users["viewer-user"] = promoted
	if code, _ := h.do("GET", "/v0/apps/notes/logs", "agent", nil); code != 403 {
		t.Errorf("logs after the person became an admin: %d", code)
	}
	promoted.Groups = []string{GroupViewers}
	id.users["viewer-user"] = promoted

	// A locked account gets nothing done any more.
	u := id.users["viewer-user"]
	u.Active = false
	id.users["viewer-user"] = u
	if code, body := h.do("GET", "/v0/apps/notes", "agent", nil); code != 403 || !strings.Contains(field(body, "error").(string), "no active account") {
		t.Errorf("call for a locked account: %d %v", code, body)
	}
}

// A task reads the index with no group above the role it ran under, so a
// role gained since does not widen it (E-234).
func TestCapped(t *testing.T) {
	groups := []string{"sales-team", GroupAdmins, GroupViewers}
	for role, want := range map[string]string{"": "sales-team,cell-admins,cell-viewers", RoleAdmin: "sales-team,cell-admins,cell-viewers", RoleViewer: "sales-team,cell-viewers"} {
		if got := strings.Join(capped(groups, role), ","); got != want {
			t.Errorf("capped at %q: %s, want %s", role, got, want)
		}
	}
}

// Every call a person's task may make past its role is a route.
func TestAsRequesterNamesRoutes(t *testing.T) {
	known := map[string]bool{}
	for _, rt := range (&Server{}).routes() {
		known[rt.method+" "+rt.path] = true
	}
	for call := range asRequester {
		if !known[call] {
			t.Errorf("%s is no route", call)
		}
	}
}

// A person's task is claimed only while their account is active, and a
// viewer's reads no notes (E-234).
func TestClaimForRequester(t *testing.T) {
	task := func(name, user string) *cellv1.Task {
		tk := pendingTask(name)
		tk.Spec.Requester = cellv1.Requester{Kind: "Human", Name: user, ID: "uid-" + user}
		return tk
	}
	older := task("older-1", "viewer-user") // ran before roles were recorded
	older.Status = cellv1.TaskStatus{Phase: cellv1.RunPending, Assignee: opsAccount, StartedAt: &metav1.Time{Time: time.Now()}}
	child := task("child-1", "viewer-user") // asked for by an admin's task
	child.Annotations = map[string]string{forAnnotation: RoleAdmin}
	h := newHarness(t, task("viewers-1", "viewer-user"), task("locked-1", "locked-user"), task("admins-1", "admin-user"), older, child)
	id := h.server.Identity.(*fakeIdentity)
	id.users["viewer-user"] = authentik.User{UID: "uid-viewer-user", Username: "viewer-user", Active: true, Groups: []string{GroupViewers}}
	id.users["locked-user"] = authentik.User{UID: "uid-locked-user", Username: "locked-user", Groups: []string{GroupAdmins}}
	mem := &store.Memory{}
	if _, err := mem.AddNote(context.Background(), store.Note{Scope: store.CellScope(), Text: "Board is used on weekdays.", WriterKind: store.ByPerson, Writer: "admin-user"}); err != nil {
		t.Fatal(err)
	}
	h.server.Notes = mem

	if code, body := h.do("POST", "/v0/tasks/admins-1/claim", "agent", nil); code != 200 || len(field(body, "notes").([]any)) != 1 {
		t.Errorf("an admin's task: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/tasks/viewers-1/claim", "agent", nil); code != 200 || len(field(body, "notes").([]any)) != 0 {
		t.Errorf("a viewer's task reads notes: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/v0/tasks/older-1/claim", "agent", nil); code != 409 {
		t.Errorf("a task that ran for an admin is claimed for a viewer: %d", code)
	}
	if code, _ := h.do("POST", "/v0/tasks/child-1/claim", "agent", nil); code != 409 {
		t.Errorf("a child of an admin's task is claimed for a viewer: %d", code)
	}
	if code, _ := h.do("POST", "/v0/tasks/locked-1/claim", "agent", nil); code != 409 {
		t.Errorf("a locked account's task is claimed: %d", code)
	}
	var tk cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "locked-1"}, &tk); err != nil || tk.Status.Phase != cellv1.RunFailed {
		t.Errorf("a locked account's task stays %q, %v", tk.Status.Phase, err)
	}

	// A reply to the admin's task after they became a viewer: what the task
	// read as an admin stays out of the viewer's reach.
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "admins-1"}, &tk); err != nil || tk.Status.For != RoleAdmin {
		t.Fatalf("the role a task ran under: %q %v", tk.Status.For, err)
	}
	tk.Status.Phase = cellv1.RunPending
	if err := h.kube.Status().Update(context.Background(), &tk); err != nil {
		t.Fatal(err)
	}
	demoted := id.users["admin-user"]
	demoted.Groups = []string{GroupViewers}
	id.users["admin-user"] = demoted
	if code, _ := h.do("POST", "/v0/tasks/admins-1/claim", "agent", nil); code != 409 {
		t.Errorf("a demoted person's task is claimed again: %d", code)
	}
}

// Before each model call of a running task, its person's account must be
// active and keep the role the task ran under (E-234).
func TestModelCallsForRequester(t *testing.T) {
	h := newHarness(t)
	h.agentTask = "" // the runtime asks outside the task: no step
	ctx := context.Background()
	var work cellv1.Task
	if err := h.kube.Get(ctx, client.ObjectKey{Name: agentWork}, &work); err != nil {
		t.Fatal(err)
	}
	work.Status.For = RoleAdmin
	if err := h.kube.Status().Update(ctx, &work); err != nil {
		t.Fatal(err)
	}
	id := h.server.Identity.(*fakeIdentity)
	ask := func(query string) int {
		t.Helper()
		code, _ := h.do("GET", "/v0/models"+query, "agent", nil)
		return code
	}
	if code := ask("?task=" + agentWork); code != 200 {
		t.Errorf("an admin's task: %d", code)
	}
	admin := id.users["admin-user"]
	demoted := admin
	demoted.Groups = []string{GroupViewers}
	id.users["admin-user"] = demoted
	if code := ask("?task=" + agentWork); code != 403 {
		t.Errorf("a demoted person's task: %d", code)
	}
	locked := admin
	locked.Active = false
	id.users["admin-user"] = locked
	if code := ask("?task=" + agentWork); code != 403 {
		t.Errorf("a locked person's task: %d", code)
	}
	if code := ask(""); code != 200 {
		t.Errorf("readiness outside a task: %d", code)
	}
}
