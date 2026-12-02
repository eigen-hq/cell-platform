package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// An internal error is recorded by its status only: its text may name
// anything inside the cell, and auditors read the record.
func TestActionRecordKeepsInternalErrorsOut(t *testing.T) {
	h := newHarnessWith(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		return errors.New("etcd at 10.0.0.7 is away")
	}}, installed("notes", "oidc"))
	mem := &store.Memory{}
	h.server.Actions = mem
	if code, body := h.do("POST", "/v0/apps/notes/restart", "admin", map[string]any{}); code != 500 {
		t.Fatalf("restart: %d %v", code, body)
	}
	all, _ := mem.Actions(context.Background(), store.ActionFilter{Limit: 10})
	if len(all) != 1 || all[0].Outcome != store.Failed || all[0].Detail != "HTTP 500" {
		t.Errorf("recorded %+v", all)
	}
}

// A changing call the API refuses a known caller is recorded as failed,
// with the refusal; reads and calls without a valid token are not.
func TestActionRecordKeepsRefusals(t *testing.T) {
	h := newHarness(t, installed("notes", "oidc"), installed("wiki", "oidc"))
	mem := &store.Memory{}
	h.server.Actions = mem
	for _, call := range []struct{ method, path, token string }{
		{"POST", "/v0/apps/notes/restart", "viewer"},
		{"POST", "/v0/apps/notes/restart", "none"},
		{"POST", "/v0/apps/wiki/restart", "agent"}, // its task is about notes
		{"GET", "/v0/users", "viewer"},
		{"POST", "/v0/apps/notes/restart", ""},
		{"POST", "/v0/apps/notes/restart", "forged"},
		{"POST", "/v0/apps/wiki/restart", "viewer"}, // a repeat in the same minute
	} {
		var body any // a GET has none
		if call.method == "POST" {
			body = map[string]any{}
		}
		if code, _ := h.do(call.method, call.path, call.token, body); code != 401 && code != 403 {
			t.Fatalf("%s %s as %q: %d", call.method, call.path, call.token, code)
		}
	}
	all, _ := mem.Actions(context.Background(), store.ActionFilter{Limit: 10})
	if len(all) != 3 {
		t.Fatalf("recorded %d actions: %+v", len(all), all)
	}
	agent, none, viewer := all[0], all[1], all[2]
	for _, a := range all {
		if a.Outcome != store.Failed || a.Action != "restartApp" || a.EndedAt == nil || !strings.HasPrefix(a.Key, "refused/") {
			t.Errorf("refusal: %+v", a)
		}
	}
	if viewer.Actor != "viewer-user" || viewer.ActorKind != store.ByPerson || !strings.Contains(viewer.Detail, "needs role") ||
		!slices.Equal(viewer.Targets, []string{"app/notes"}) {
		t.Errorf("viewer: %+v", viewer)
	}
	if none.Actor != "none-user" || !strings.Contains(none.Detail, "ask an admin") {
		t.Errorf("none: %+v", none)
	}
	if agent.ActorKind != store.ByAgent || agent.Task != agentWork || !strings.Contains(agent.Detail, "not wiki") ||
		!slices.Equal(agent.Targets, []string{"app/wiki"}) {
		t.Errorf("agent: %+v", agent)
	}

	// A refusal that cannot be recorded is still a refusal.
	h.server.Actions = brokenRecord{mem}
	if code, _ := h.do("POST", "/v0/apps/notes/restart", "viewer", map[string]any{}); code != 403 {
		t.Errorf("without a record: %d", code)
	}
}

type brokenRecord struct{ *store.Memory }

func (brokenRecord) RecordAction(context.Context, store.Action) (bool, error) {
	return false, errors.New("database down")
}

type brokenActions struct{ *store.Memory }

func (brokenActions) StartAction(context.Context, store.Action) (int64, error) {
	return 0, errors.New("database down")
}

// Every changing call of a person or an agent is recorded, before it runs,
// with who made it, what it acted on and how it ended, never with its body.
// A call that cannot be recorded does not run.
func TestActionRecord(t *testing.T) {
	h := newHarness(t, installed("notes", "oidc"))
	mem := &store.Memory{}
	h.server.Actions = mem
	if code, body := h.do("POST", "/v0/users", "admin", map[string]any{"username": "bob", "name": "Bob", "password": "hunter2hunter2", "groups": []string{"staff"}}); code != 201 {
		t.Fatalf("create user: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/v0/users", "admin", map[string]any{"username": "", "name": "Nobody"}); code != 400 {
		t.Fatalf("create user without a name: %d", code)
	}
	code, body := h.do("POST", "/v0/apps/notes/restart", "agent", map[string]any{"reason": "hangs"})
	if code != 202 {
		t.Fatalf("restart: %d %v", code, body)
	}
	change := field(body, "name").(string)
	h.do("GET", "/v0/apps", "admin", nil) // reads leave no record

	all, _ := mem.Actions(context.Background(), store.ActionFilter{Limit: 10})
	if len(all) != 3 {
		t.Fatalf("recorded %d actions: %+v", len(all), all)
	}
	restart, failed, created := all[0], all[1], all[2] // newest first, by id when they start together
	if created.ActorKind != store.ByPerson || created.Actor != "admin-user" || created.Action != "createUser" ||
		!slices.Equal(created.Targets, []string{"user/bob", "group/staff"}) || created.Outcome != store.Succeeded || created.EndedAt == nil {
		t.Errorf("created: %+v", created)
	}
	if failed.Outcome != store.Failed || !strings.Contains(failed.Detail, "required") || !slices.Equal(failed.Targets, []string{"cell"}) {
		t.Errorf("failed: %+v", failed)
	}
	if restart.ActorKind != store.ByAgent || restart.Actor != opsAccount || restart.Action != "restartApp" || restart.Task != agentWork ||
		!slices.Equal(restart.Targets, []string{"app/notes", "change/" + change}) || restart.Outcome != store.Accepted {
		t.Errorf("restart: %+v", restart)
	}
	if raw, _ := json.Marshal(all); strings.Contains(string(raw), "hunter2") {
		t.Errorf("a password is in the record: %s", raw)
	}

	// Pages follow on from next; the record is for admins.
	code, body = h.do("GET", "/v0/actions?limit=2", "admin", nil)
	if code != 200 || len(field(body, "actions").([]any)) != 2 || field(body, "next") != field(body, "actions").([]any)[1].(map[string]any)["id"] {
		t.Fatalf("first page: %d %v", code, body)
	}
	code, body = h.do("GET", "/v0/actions?limit=2&before="+field(body, "next").(string), "admin", nil)
	if code != 200 || len(field(body, "actions").([]any)) != 1 || field(body, "next") != nil {
		t.Errorf("last page: %d %v", code, body)
	}
	if code, _ := h.do("GET", "/v0/actions?since=2026-11-20T00:00:00Z", "admin", nil); code != 200 {
		t.Errorf("since: %d", code)
	}
	for _, q := range []string{"limit=0", "limit=1001", "before=x", "since=yesterday"} {
		if code, _ := h.do("GET", "/v0/actions?"+q, "admin", nil); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
	if code, _ := h.do("GET", "/v0/actions", "viewer", nil); code != 403 {
		t.Errorf("viewer: %d", code)
	}

	h.server.Actions = brokenActions{mem}
	if code, _ := h.do("POST", "/v0/users", "admin", map[string]any{"username": "carol", "name": "Carol"}); code != 503 {
		t.Errorf("without a record: %d", code)
	}
	if _, ok := h.server.Identity.(*fakeIdentity).users["carol"]; ok {
		t.Error("a call ran that could not be recorded")
	}
}

// The operator's runs are recorded once each has ended, once also when
// the API starts again: approved changes and their rollbacks, scheduled
// and manual backups, but no change's own backup.
func TestRecordRuns(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 11, 19, 3, 0, 0, 0, time.UTC))
	done := metav1.NewTime(at.Add(time.Minute))
	change := func(name, uid string, phase cellv1.RunPhase) *cellv1.ChangeRequest {
		return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)},
			Spec:   cellv1.ChangeRequestSpec{App: "notes", Action: "update", Task: "notes-update-1"},
			Status: cellv1.ChangeRequestStatus{Phase: phase, Message: "health check failed, rolled back", StartedAt: &at, FinishedAt: &done}}
	}
	backup := func(name, uid, reason string) *cellv1.Backup {
		return &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}, Spec: cellv1.BackupSpec{App: "notes", Reason: reason},
			Status: cellv1.BackupStatus{Phase: cellv1.RunCompleted, Message: "2 volumes", StartedAt: &at, CompletedAt: &done}}
	}
	node := func(name, uid string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), CreationTimestamp: at}}
	}
	n2 := node("n2", "m2")
	h := newHarness(t, change("notes-update-a", "c1", cellv1.RunRolledBack), change("notes-update-b", "c2", cellv1.RunRunning),
		backup("notes-1", "b1", "scheduled"), backup("notes-2", "b2", "pre-change"), node("n1", "m1"), n2)
	mem := &store.Memory{}
	h.server.Actions = mem
	for range 2 { // a new API process forgets what it saw
		if err := h.server.recordRuns(context.Background(), map[string]bool{}); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := mem.Actions(context.Background(), store.ActionFilter{Limit: 10})
	if len(all) != 4 {
		t.Fatalf("recorded %d runs: %+v", len(all), all)
	}
	byKey := map[string]store.Action{}
	for _, a := range all {
		byKey[a.Key] = a
	}
	c := byKey["change/c1"]
	if c.ActorKind != store.ByOperator || c.Actor != operator || c.Action != "update" || c.Outcome != store.RolledBack || c.Task != "notes-update-1" ||
		!slices.Equal(c.Targets, []string{"app/notes", "change/notes-update-a"}) || !c.StartedAt.Equal(at.Time) || !c.EndedAt.Equal(done.Time) || c.Detail != "" {
		t.Errorf("change: %+v", c)
	}
	// Status messages stay out: auditors read the record, viewers never see them.
	if b := byKey["backup/b1"]; b.Action != "backup" || b.Outcome != store.Succeeded || b.Detail != "scheduled" {
		t.Errorf("backup: %+v", b)
	}
	if j := byKey["join/m2"]; j.ActorKind != store.ByMachine || j.Actor != "n2" || j.Action != "join" ||
		!slices.Equal(j.Targets, []string{"node/n2"}) || !j.StartedAt.Equal(at.Time) {
		t.Errorf("join: %+v", j)
	}

	// A machine that is gone has left, once, when it was first seen gone,
	// also when a thousand machines joined after it.
	for i := range 1000 {
		later := at.Add(time.Duration(i+1) * time.Second)
		if _, err := mem.RecordAction(context.Background(), store.Action{Key: fmt.Sprintf("join/x%d", i), ActorKind: store.ByMachine,
			Actor: fmt.Sprintf("x%d", i), Action: "join", Targets: []string{"node/x"}, Outcome: store.Succeeded, StartedAt: later, EndedAt: &later}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.kube.Delete(context.Background(), n2); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := h.server.recordRuns(context.Background(), map[string]bool{}); err != nil {
			t.Fatal(err)
		}
	}
	leaves, _ := mem.Actions(context.Background(), store.ActionFilter{Limit: 10, KeyPrefix: "leave/m"})
	if len(leaves) != 1 || leaves[0].Key != "leave/m2" || leaves[0].Actor != "n2" || leaves[0].Action != "leave" ||
		leaves[0].ActorKind != store.ByMachine || !leaves[0].StartedAt.Equal(h.server.now()) {
		t.Errorf("leaves: %+v", leaves)
	}
}

// A username that still owns a personal app, or a personal deploy under
// way, is taken, also when written so that the identity provider would
// trim it to the same name (E-189).
func TestCreateUserOwnerName(t *testing.T) {
	deploy := func(name, owner, stage string) *cellv1.Deploy {
		return &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:   cellv1.DeploySpec{Start: &cellv1.DeployStart{By: owner, Name: "notes-" + owner, Mode: "personal", Owner: owner}},
			Status: cellv1.DeployStatus{Stage: stage}}
	}
	h := newHarness(t, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "memo"}, Spec: cellv1.AppSpec{Owner: "ada"}},
		deploy("dep-cy", "cy", cellv1.DeployBuild), deploy("dep-di", "di", cellv1.DeployFailed))
	for name, want := range map[string]int{"ada": 409, " ada ": 400, "Ada": 400, "ada\n": 400, "bea": 201, "cy": 409, "di": 201} {
		if code, body := h.do("POST", "/v0/users", "admin", map[string]any{"username": name, "name": "A"}); code != want {
			t.Errorf("username %q: %d %v, want %d", name, code, body, want)
		}
	}
}

// A person's assistant calls only what the contract opens to assistants,
// as the person; the record says it came through the assistant (E-141).
func TestAssistantCalls(t *testing.T) {
	done := pendingTask("done")
	done.UID = "u-done"
	done.Status = cellv1.TaskStatus{Phase: cellv1.RunSucceeded, Assignee: opsAccount}
	h := newHarness(t, installed("notes", "oidc"), done)
	mem := &store.Memory{}
	h.server.Actions = mem
	ts := &store.Memory{}
	h.server.Transcripts = ts
	if err := ts.Append(context.Background(), "u-done", 0, []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","parts":[{"mediaType":"text/plain","text":"brief"}]}`)}); err != nil {
		t.Fatal(err)
	}
	// A task the assistant opened or answered is marked (E-205).
	marked := func(name string) bool {
		t.Helper()
		var task cellv1.Task
		if err := h.kube.Get(context.Background(), client.ObjectKey{Name: name}, &task); err != nil {
			t.Fatal(err)
		}
		return task.Annotations[assistantAnnotation] == "true"
	}
	if code, body := h.do("POST", "/v0/tasks/done/reply", "assistant", map[string]any{"text": "And?"}); code != 200 || !marked("done") {
		t.Errorf("assistant reply: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/whoami", "assistant", nil); code != 200 || body.(map[string]any)["via"] != "assistant" {
		t.Errorf("assistant whoami: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/apps", "assistant", nil); code != 200 {
		t.Errorf("list apps: %d %v", code, body)
	}
	if code, body := h.do("POST", "/v0/tasks", "assistant", map[string]any{"kind": "ask", "app": "notes", "input": "why is notes slow?"}); code != 201 || !marked(field(body, "name").(string)) {
		t.Errorf("ask: %d %v", code, body)
	}
	for _, call := range [][2]string{{"GET", "/v0/users"}, {"POST", "/v0/apps/notes/restart"}, {"POST", "/v0/changes/x/approve"}} {
		if code, body := h.do(call[0], call[1], "assistant", nil); code != 403 || !strings.Contains(fmt.Sprint(body), "an assistant may not") {
			t.Errorf("%s %s: %d %v", call[0], call[1], code, body)
		}
	}
	all, _ := mem.Actions(context.Background(), store.ActionFilter{Limit: 10})
	slices.SortFunc(all, func(a, b store.Action) int { return strings.Compare(a.Action, b.Action) })
	if len(all) != 4 || all[0].Action != "approveChange" || all[1].Action != "createTask" || all[2].Action != "replyTask" || all[3].Action != "restartApp" {
		t.Fatalf("recorded %+v", all)
	}
	for _, a := range all {
		if a.Actor != "admin-user" || a.ActorKind != store.ByPerson || !strings.HasPrefix(a.Detail, "via assistant") {
			t.Errorf("record %+v", a)
		}
	}
}

func (f *fakeIdentity) AssistantSignIns(_ context.Context, username, client string) (int, error) {
	if client != AssistantClient {
		return 0, fmt.Errorf("client %s", client)
	}
	return len(username), nil
}

func (f *fakeIdentity) SignOutAssistants(_ context.Context, username, client string) (int, error) {
	return f.AssistantSignIns(context.Background(), username, client)
}

// Anyone signed in sees and ends their own assistants' sign-ins, in the
// console: an assistant cannot sign the person out.
func TestOwnAssistants(t *testing.T) {
	h := newHarness(t)
	mem := &store.Memory{}
	h.server.Actions = mem
	if code, body := h.do("GET", "/v0/me/assistants", "none", nil); code != 200 || field(body, "signedIn") != float64(len("none-user")) {
		t.Errorf("list: %d %v", code, body)
	}
	if code, body := h.do("DELETE", "/v0/me/assistants", "viewer", nil); code != 200 || field(body, "signedOut") != float64(len("viewer-user")) {
		t.Errorf("sign out: %d %v", code, body)
	}
	if code, body := h.do("DELETE", "/v0/me/assistants", "assistant", nil); code != 403 {
		t.Errorf("assistant signs out: %d %v", code, body)
	}
	all, _ := mem.Actions(context.Background(), store.ActionFilter{Limit: 10})
	slices.SortFunc(all, func(a, b store.Action) int { return strings.Compare(a.Actor, b.Actor) })
	if len(all) != 2 || all[1].Action != "signOutAssistants" || !slices.Equal(all[1].Targets, []string{"user/viewer-user"}) || all[1].Outcome != store.Succeeded {
		t.Errorf("recorded %+v", all)
	}
}
