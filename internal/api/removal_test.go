package api

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// A removal locks a person at once and keeps them restorable for 20 days;
// then the platform deletes them and says so in the audit log (E-271).
func TestRemoveLater(t *testing.T) {
	h := newHarness(t)
	actions := &store.Memory{}
	h.server.Actions = actions
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	h.server.Now = func() time.Time { return now }
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "alice", "name": "Alice"})

	code, body := h.do("DELETE", "/v0/users/alice", "admin", nil)
	if code != 200 || field(body, "active") != false || field(body, "deleteAt") != "2026-12-09T12:00:00Z" {
		t.Fatalf("remove: %d %v", code, body)
	}
	// A second removal keeps the first date.
	now = now.Add(time.Hour)
	if _, body = h.do("DELETE", "/v0/users/alice", "admin", nil); field(body, "deleteAt") != "2026-12-09T12:00:00Z" {
		t.Errorf("removed twice: %v", body)
	}
	if code, body = h.do("POST", "/v0/users", "admin", map[string]any{"username": "alice", "name": "Alice 2"}); code != 409 {
		t.Errorf("a new alice while the old one waits: %d %v", code, body)
	}

	if code, _ := h.do("POST", "/v0/users/admin-user/unlock", "admin", nil); code != 400 {
		t.Errorf("an admin unlocks themself: %d", code)
	}
	// An unlock restores, and nothing is deleted after the 20 days.
	if code, body = h.do("POST", "/v0/users/alice/unlock", "admin", nil); code != 200 || field(body, "deleteAt") != nil || field(body, "active") != true {
		t.Fatalf("restore: %d %v", code, body)
	}
	now = now.Add(30 * 24 * time.Hour)
	if err := h.server.deleteRemoved(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.server.Identity.(*fakeIdentity).users["alice"]; !ok {
		t.Fatal("a restored person was deleted")
	}

	// Removed again: kept for 20 days less a second, deleted at 20 days.
	h.do("DELETE", "/v0/users/alice", "admin", nil)
	now = now.Add(removeAfter - time.Second)
	if err := h.server.deleteRemoved(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.server.Identity.(*fakeIdentity).users["alice"]; !ok {
		t.Fatal("deleted before the 20 days")
	}
	now = now.Add(time.Second)
	if err := h.server.deleteRemoved(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.server.Identity.(*fakeIdentity).users["alice"]; ok {
		t.Fatal("not deleted after 20 days")
	}
	recorded, _ := actions.Actions(context.Background(), store.ActionFilter{Limit: 100})
	recorded = slices.DeleteFunc(recorded, func(a store.Action) bool { return a.Actor != operator })
	removals, _ := actions.Actions(context.Background(), store.ActionFilter{Limit: 100})
	if i := slices.IndexFunc(removals, func(a store.Action) bool { return a.Action == "removeUser" }); i < 0 || removals[i].Detail != "locked, deleted on January 8" {
		t.Errorf("the removal's record: %+v", removals)
	}
	if len(recorded) != 1 || recorded[0].Action != "deleteUser" || recorded[0].Outcome != store.Succeeded || recorded[0].Targets[0] != "user/alice" || recorded[0].EndedAt == nil {
		t.Fatalf("recorded %+v", recorded)
	}
	if code, body = h.do("POST", "/v0/users", "admin", map[string]any{"username": "alice", "name": "Alice 2"}); code != 201 {
		t.Errorf("a new alice after the deletion: %d %v", code, body)
	}
}

// Removing a person can take their mailbox along: at once with now=true,
// else when they are deleted, so a restore keeps the mail (E-272).
func TestRemoveWithMailbox(t *testing.T) {
	h := newHarness(t)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	h.server.Now = func() time.Time { return now }
	for _, u := range []string{"alice", "bob", "carol", "dave"} {
		h.do("POST", "/v0/users", "admin", map[string]any{"username": u, "name": u})
	}
	if code, _ := h.do("DELETE", "/v0/users/alice?mailbox=true", "admin", nil); code != 409 {
		t.Errorf("the mailbox without an own mail server: %d", code)
	}
	if _, ok := h.server.Identity.(*fakeIdentity).users["alice"]; !ok || !h.server.Identity.(*fakeIdentity).users["alice"].Active {
		t.Fatal("a refused removal changed the person")
	}
	cm := &corev1.ConfigMap{}
	cm.Namespace, cm.Name = "cell-system", cell.OwnMail
	cm.Data = map[string]string{"domain": "example.org", "address": "192.0.2.1", "selector": "mail", "dkim": "KEY"}
	if err := h.server.Kube.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	mail := &fakeMailboxes{boxes: map[string]*stalwart.Mailbox{"alice": {Name: "alice"}, "bob": {Name: "bob"}, "carol": {Name: "carol"}, "dave": {Name: "dave"}}}
	h.server.Mailboxes = mail

	if code, _ := h.do("DELETE", "/v0/users/bob?now=true&mailbox=true", "admin", nil); code != 204 || mail.boxes["bob"] != nil {
		t.Errorf("deleted at once with the mailbox: %d %v", code, mail.boxes)
	}
	if code, _ := h.do("DELETE", "/v0/users/alice?mailbox=true", "admin", nil); code != 200 || mail.boxes["alice"] == nil {
		t.Fatalf("removed: %d, mailbox kept until the deletion: %v", code, mail.boxes)
	}
	now = now.Add(removeAfter)
	if err := h.server.deleteRemoved(context.Background()); err != nil {
		t.Fatal(err)
	}
	if mail.boxes["alice"] != nil {
		t.Error("the mailbox outlived its person")
	}
	if _, ok := h.server.Identity.(*fakeIdentity).users["alice"]; ok {
		t.Error("not deleted")
	}

	// Deleting at once keeps the word of a removal that took the mailbox.
	h.do("DELETE", "/v0/users/carol?mailbox=true", "admin", nil)
	if code, _ := h.do("DELETE", "/v0/users/carol?now=true", "admin", nil); code != 204 || mail.boxes["carol"] != nil {
		t.Errorf("deleted at once after a removal with the mailbox: %d %v", code, mail.boxes)
	}

	// A cell whose own mail server is gone (E-122) still deletes the person.
	h.do("DELETE", "/v0/users/dave?mailbox=true", "admin", nil)
	if err := h.server.Kube.Delete(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	mail.removeErr = errors.New("mail server: no answer")
	now = now.Add(removeAfter)
	if err := h.server.deleteRemoved(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.server.Identity.(*fakeIdentity).users["dave"]; ok {
		t.Error("no own mail server held up the deletion")
	}
}
