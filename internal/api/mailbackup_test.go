package api

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
)

// An admin restores a copy of the mail server's store the target holds, as
// a change for an admin to approve; once the restored server answers, the
// mail passwords it brought back of people who are not active are revoked
// again, and the server stays closed to mail apps until they are (E-276).
func TestMailRestore(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	mail := &fakeMailboxes{boxes: map[string]*stalwart.Mailbox{}}
	h.server.Mailboxes = mail
	f := h.server.Identity.(*fakeIdentity)
	f.mu.Lock()
	for _, u := range []keycloak.User{
		{Username: "bob", UID: "u-bob", Active: true},
		{Username: "dave", UID: "u-dave", Active: true},
	} {
		f.users[u.Username] = u
	}
	f.mu.Unlock()
	own := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.OwnMail},
		Data: map[string]string{"domain": "example.org", "address": "192.0.2.1", "selector": "mail", "dkim": "KEY"}}
	if err := h.server.Kube.Create(ctx, own); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"bob", "dave"} {
		if code, body := h.do("POST", "/v0/users/"+u+"/mailbox", "admin", nil); code != 201 {
			t.Fatalf("mailbox for %s: %d %v", u, code, body)
		}
		if code, body := h.do("POST", "/v0/users/"+u+"/mailbox/passwords", "admin", map[string]any{"description": "Phone"}); code != 201 {
			t.Fatalf("password for %s: %d %v", u, code, body)
		}
	}
	// The copy holds bob's password, though bob was locked since, and the
	// mailbox of carol, removed since, with hers.
	f.mu.Lock()
	bob := f.users["bob"]
	bob.Active = false
	f.users["bob"] = bob
	f.mu.Unlock()
	mail.boxes["carol"] = &stalwart.Mailbox{Name: "carol", Passwords: []stalwart.Password{{ID: "carol"}}}

	// Only copies the target holds, and only admins.
	status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailBackupStatus},
		Data: cell.MailBackup{Copy: "backup-20261205T023000Z", Copies: []string{"backup-20261205T023000Z", "backup-20261204T023000Z"}}.Data()}
	if err := h.server.Kube.Create(ctx, status); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("GET", "/v0/mail/backup", "admin", nil); code != 200 || len(field(body, "copies").([]any)) != 2 {
		t.Fatalf("list: %d %v", code, body)
	}
	for _, c := range []struct {
		token, copy string
		code        int
	}{{"viewer", "backup-20261204T023000Z", 403}, {"admin", "backup-20261101T023000Z", 404}, {"admin", "../db", 400}} {
		if code, body := h.do("POST", "/v0/mail/restore", c.token, map[string]any{"copy": c.copy}); code != c.code {
			t.Errorf("%s restores %s: %d %v", c.token, c.copy, code, body)
		}
	}
	code, body := h.do("POST", "/v0/mail/restore", "admin", map[string]any{"copy": "backup-20261204T023000Z"})
	if code != 202 || field(body, "app") != cell.MailBackupKey || field(body, "action") != "restore" || field(body, "phase") == "Succeeded" {
		t.Fatalf("restore: %d %v", code, body)
	}
	var cr cellv1.ChangeRequest
	if err := h.server.Kube.Get(ctx, client.ObjectKey{Name: field(body, "name").(string)}, &cr); err != nil || cr.Spec.Backup != "backup-20261204T023000Z" || cr.Spec.Approval.Decision != "" {
		t.Fatalf("change: %v %+v", err, cr.Spec)
	}
	if code, body := h.do("POST", "/v0/changes/"+cr.Name+"/approve", "admin", map[string]any{"revision": ""}); code != 200 {
		t.Fatalf("approve: %d %v", code, body)
	}

	// The operator notes the check while the server is stopped; the server
	// starts closed, and a drain with nobody held keeps the note.
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailRevoke},
		Data: map[string][]byte{cell.MailRevokeCheck: []byte(cr.Name)}}
	if err := h.server.Kube.Create(ctx, sec); err != nil {
		t.Fatal(err)
	}
	mail.restart(t, h.server.Kube)
	if !mail.recovery {
		t.Fatal("the restored server opens to mail apps before the passwords are revoked again")
	}
	if err := h.server.DrainMail(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.server.syncAdminMail(ctx); err != nil {
		t.Fatal(err)
	}
	held, names, err := h.server.heldMail(ctx)
	if err != nil || !slices.Equal(names, []string{"bob", "carol"}) || held.Data[cell.MailRevokeCheck] != nil {
		t.Fatalf("held after the restore: %v %v %v", names, held.Data, err)
	}
	if err := h.server.DrainMail(ctx); err != nil {
		t.Fatal(err)
	}
	mail.restart(t, h.server.Kube)
	if mail.recovery || mail.login("bob", "1") || mail.login("carol", "carol") || !mail.login("dave", "2") {
		t.Errorf("after the drain: closed %v, bob %v, carol %v, dave %v", mail.recovery, mail.login("bob", "1"), mail.login("carol", "carol"), mail.login("dave", "2"))
	}
}
