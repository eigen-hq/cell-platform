package api

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cellv1 "github.com/eigen-hq/cell-platform/api/v1alpha1"
	"github.com/eigen-hq/cell-platform/internal/store"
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
	h := newHarness(t, change("notes-update-a", "c1", cellv1.RunRolledBack), change("notes-update-b", "c2", cellv1.RunRunning),
		backup("notes-1", "b1", "scheduled"), backup("notes-2", "b2", "pre-change"))
	mem := &store.Memory{}
	h.server.Actions = mem
	for range 2 { // a new API process forgets what it saw
		if err := h.server.recordRuns(context.Background(), map[string]bool{}); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := mem.Actions(context.Background(), store.ActionFilter{Limit: 10})
	if len(all) != 2 {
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
}
