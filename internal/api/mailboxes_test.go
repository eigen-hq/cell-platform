package api

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/authentik"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
)

type fakeMailboxes struct {
	boxes     map[string]*stalwart.Mailbox
	n         int
	revokeErr error
	// entered and gate, if set, hold AddPassword before it makes the
	// password.
	entered, gate chan struct{}
}

func (f *fakeMailboxes) List(context.Context) ([]stalwart.Mailbox, error) {
	out := []stalwart.Mailbox{}
	for _, m := range f.boxes {
		out = append(out, *m)
	}
	return out, nil
}

func (f *fakeMailboxes) Create(_ context.Context, name, description string) (stalwart.Mailbox, error) {
	if _, ok := f.boxes[name]; ok {
		return stalwart.Mailbox{}, stalwart.ErrExists
	}
	f.boxes[name] = &stalwart.Mailbox{Name: name, Address: name + "@example.org", Description: description, Created: time.Now(), Passwords: []stalwart.Password{}}
	return *f.boxes[name], nil
}

func (f *fakeMailboxes) Remove(_ context.Context, name string) error {
	if _, ok := f.boxes[name]; !ok {
		return stalwart.ErrNotFound
	}
	delete(f.boxes, name)
	return nil
}

func (f *fakeMailboxes) AddPassword(_ context.Context, name, description string) (stalwart.Password, string, error) {
	if f.entered != nil {
		f.entered <- struct{}{}
		<-f.gate
	}
	m, ok := f.boxes[name]
	if !ok {
		return stalwart.Password{}, "", stalwart.ErrNotFound
	}
	f.n++
	p := stalwart.Password{ID: fmt.Sprint(f.n), Description: description, Created: time.Now()}
	m.Passwords = append(m.Passwords, p)
	return p, "secret", nil
}

func (f *fakeMailboxes) RemovePassword(_ context.Context, name, id string) error {
	m, ok := f.boxes[name]
	if !ok {
		return stalwart.ErrNotFound
	}
	for i, p := range m.Passwords {
		if p.ID == id {
			m.Passwords = append(m.Passwords[:i], m.Passwords[i+1:]...)
			return nil
		}
	}
	return stalwart.ErrNotFound
}

func (f *fakeMailboxes) RevokePasswords(_ context.Context, name string) error {
	if f.revokeErr != nil {
		return f.revokeErr
	}
	if m, ok := f.boxes[name]; ok {
		m.Passwords = []stalwart.Password{}
	}
	return nil
}

// A person gets a mailbox and passwords for their mail clients; locking or
// removing them ends the passwords and keeps the mail.
func TestMailboxes(t *testing.T) {
	h := newHarness(t)
	if code, _ := h.do("GET", "/v0/mailboxes", "admin", nil); code != 409 {
		t.Errorf("no own mail server: %d", code)
	}
	cm := &corev1.ConfigMap{}
	cm.Namespace, cm.Name = "cell-system", cell.OwnMail
	cm.Data = map[string]string{"domain": "example.org", "address": "192.0.2.1", "selector": "mail", "dkim": "KEY"}
	if err := h.server.Kube.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	mail := &fakeMailboxes{boxes: map[string]*stalwart.Mailbox{}}
	h.server.Mailboxes = mail

	if code, _ := h.do("POST", "/v0/users/alice/mailbox", "admin", nil); code != 404 {
		t.Errorf("mailbox without a person: %d", code)
	}
	for _, u := range []string{"alice", "postmaster", "administrator", "a..b"} {
		h.do("POST", "/v0/users", "admin", map[string]any{"username": u, "name": "Name of " + u})
	}
	f := h.server.Identity.(*fakeIdentity)
	f.mu.Lock()
	f.users["chief"] = authentik.User{Username: "chief", Active: true, Superuser: true}
	f.users["agent"] = authentik.User{Username: "agent", Active: true, Machine: true}
	f.mu.Unlock()
	for _, u := range []string{"chief", "agent"} {
		if code, _ := h.do("POST", "/v0/users/"+u+"/mailbox", "admin", nil); code != 403 {
			t.Errorf("mailbox for %s: %d", u, code)
		}
	}
	for _, u := range []string{"postmaster", "administrator"} {
		if code, _ := h.do("POST", "/v0/users/"+u+"/mailbox", "admin", nil); code != 409 {
			t.Errorf("reserved name %s: %d", u, code)
		}
	}
	if code, _ := h.do("POST", "/v0/users/a..b/mailbox", "admin", nil); code != 400 {
		t.Errorf("no plain address: %d", code)
	}
	if code, body := h.do("POST", "/v0/users/alice/mailbox", "admin", nil); code != 201 || field(body, "address") != "alice@example.org" || field(body, "description") != "Name of alice" {
		t.Fatalf("create: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/v0/users/alice/mailbox", "admin", nil); code != 409 {
		t.Errorf("twice: %d", code)
	}
	if code, _ := h.do("POST", "/v0/users/alice/mailbox/passwords", "admin", map[string]any{}); code != 400 {
		t.Errorf("password without description: %d", code)
	}
	code, body := h.do("POST", "/v0/users/alice/mailbox/passwords", "admin", map[string]any{"description": "Phone"})
	if code != 201 || field(body, "secret") != "secret" {
		t.Fatalf("password: %d %v", code, body)
	}
	h.do("POST", "/v0/users/alice/mailbox/passwords", "admin", map[string]any{"description": "Laptop"})
	if code, _ := h.do("DELETE", "/v0/users/alice/mailbox/passwords/1", "admin", nil); code != 204 || len(mail.boxes["alice"].Passwords) != 1 {
		t.Errorf("remove password: %d %v", code, mail.boxes["alice"].Passwords)
	}
	if code, _ := h.do("DELETE", "/v0/users/alice/mailbox/passwords/1", "admin", nil); code != 404 {
		t.Errorf("remove password twice: %d", code)
	}

	if code, _ := h.do("POST", "/v0/users/alice/lock", "admin", nil); code != 200 || len(mail.boxes["alice"].Passwords) != 0 {
		t.Errorf("lock: %d %v", code, mail.boxes["alice"].Passwords)
	}
	if code, _ := h.do("POST", "/v0/users/alice/mailbox/passwords", "admin", map[string]any{"description": "Phone"}); code != 409 {
		t.Errorf("password while locked: %d", code)
	}
	code, body = h.do("GET", "/v0/mailboxes", "admin", nil)
	boxes, _ := field(body, "mailboxes").([]any)
	if code != 200 || field(body, "host") != "mail.example.org" || len(boxes) != 1 || field(boxes[0], "person") != "locked" {
		t.Fatalf("list: %d %v", code, body)
	}

	mail.revokeErr = errors.New("mail server down")
	if code, _ := h.do("DELETE", "/v0/users/alice", "admin", nil); code != 502 {
		t.Errorf("remove with the mail server down: %d", code)
	}
	if code, _ := h.do("GET", "/v0/mailboxes", "admin", nil); code != 200 {
		t.Fatal(code)
	}
	mail.revokeErr = nil
	if code, _ := h.do("DELETE", "/v0/users/alice", "admin", nil); code != 204 {
		t.Errorf("remove: %d", code)
	}
	_, body = h.do("GET", "/v0/mailboxes", "admin", nil)
	if boxes, _ := field(body, "mailboxes").([]any); len(boxes) != 1 || field(boxes[0], "person") != "removed" {
		t.Errorf("mail after the person: %v", body)
	}

	// Nor does another account renamed to alice.
	f.mu.Lock()
	f.users["alice"] = authentik.User{Username: "alice", Name: "Carol", Active: true, Joined: time.Now().Add(-time.Hour)}
	f.mu.Unlock()
	_, body = h.do("GET", "/v0/mailboxes", "admin", nil)
	if boxes, _ := field(body, "mailboxes").([]any); len(boxes) != 1 || field(boxes[0], "person") != "removed" {
		t.Errorf("earlier mail with a renamed account: %v", body)
	}
	if code, _ := h.do("POST", "/v0/users/alice/mailbox/passwords", "admin", map[string]any{"description": "Phone"}); code != 409 {
		t.Errorf("password for earlier mail after a rename: %d", code)
	}
	f.mu.Lock()
	delete(f.users, "alice")
	f.mu.Unlock()

	// A new alice does not get the earlier one's mail.
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "alice", "name": "New alice"})
	_, body = h.do("GET", "/v0/mailboxes", "admin", nil)
	if boxes, _ := field(body, "mailboxes").([]any); len(boxes) != 1 || field(boxes[0], "person") != "removed" {
		t.Errorf("earlier mail with a new person: %v", body)
	}
	if code, _ := h.do("POST", "/v0/users/alice/mailbox/passwords", "admin", map[string]any{"description": "Phone"}); code != 409 || len(mail.boxes["alice"].Passwords) != 0 {
		t.Errorf("password for earlier mail: %d", code)
	}
	if code, _ := h.do("DELETE", "/v0/users/alice/mailbox", "admin", nil); code != 204 || len(mail.boxes) != 0 {
		t.Errorf("remove mailbox: %d", code)
	}
	h.do("POST", "/v0/users/alice/mailbox", "admin", nil)
	if code, _ := h.do("POST", "/v0/users/alice/mailbox/passwords", "admin", map[string]any{"description": "Phone"}); code != 201 {
		t.Errorf("password for the new mailbox: %d", code)
	}
	if code, _ := h.do("DELETE", "/v0/users/nobody/mailbox", "admin", nil); code != 404 {
		t.Errorf("remove no mailbox: %d", code)
	}

	// An invite goes into no mailbox on the cell but the person's own.
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "bob", "name": "Bob", "email": "Alice@Example.org"})
	if code, _ := h.do("POST", "/v0/users/bob/invite", "admin", nil); code != 409 {
		t.Errorf("invite into another mailbox: %d", code)
	}
	h.do("PATCH", "/v0/users/bob", "admin", map[string]any{"email": "Bob@example.ORG"})
	if code, _ := h.do("POST", "/v0/users/bob/invite", "admin", nil); code != 201 {
		t.Errorf("invite into the own mailbox: %d", code)
	}
	mail.boxes["bob"] = &stalwart.Mailbox{Name: "bob", Created: time.Now()}
	if code, _ := h.do("POST", "/v0/users/bob/invite", "admin", nil); code != 409 {
		t.Errorf("invite into an earlier person's mailbox: %d", code)
	}
	recordOwner(t, h, *mail.boxes["bob"], f.users["bob"].UID)
	if code, _ := h.do("POST", "/v0/users/bob/invite", "admin", nil); code != 201 {
		t.Errorf("invite into the own mailbox made for them: %d", code)
	}
	// A mailbox upstream's image made keeps its owner by their fixed id.
	f.mu.Lock()
	f.users["erin"] = authentik.User{Username: "erin", UID: "uid-erin", Name: "Erin", Email: "erin@example.org", Active: true}
	f.mu.Unlock()
	mail.boxes["erin"] = &stalwart.Mailbox{Name: "erin", Created: time.Now(), Owner: "uid-erin"}
	if code, _ := h.do("POST", "/v0/users/erin/mailbox/passwords", "admin", map[string]any{"description": "Phone"}); code != 201 {
		t.Errorf("password for an earlier made mailbox of the same person: %d", code)
	}
	for _, o := range []string{"uid-other", ""} {
		mail.boxes["erin"].Owner = o
		if code, _ := h.do("POST", "/v0/users/erin/mailbox/passwords", "admin", map[string]any{"description": "Phone"}); code != 409 {
			t.Errorf("password for a mailbox of owner %q without a record: %d", o, code)
		}
	}

	// A mailbox whose record fails is taken back.
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "dan", "name": "Dan"})
	if err := h.server.Kube.Delete(context.Background(), mailboxOwners()); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do("POST", "/v0/users/dan/mailbox", "admin", nil); code == 201 || mail.boxes["dan"] != nil {
		t.Errorf("mailbox without its record: %d", code)
	}
	// The API makes only lowercase names, authentik itself also others.
	f.mu.Lock()
	f.users["Bob"] = authentik.User{Username: "Bob", Name: "Other Bob", Email: "bob@example.org", Active: true}
	f.mu.Unlock()
	if code, _ := h.do("POST", "/v0/users/Bob/invite", "admin", nil); code != 409 {
		t.Errorf("invite into the mailbox of another case: %d", code)
	}
}

// A lock that comes while a mail password is being made waits for it and
// then revokes it too.
func TestMailPasswordDuringLock(t *testing.T) {
	h := newHarness(t)
	cm := &corev1.ConfigMap{}
	cm.Namespace, cm.Name = "cell-system", cell.OwnMail
	cm.Data = map[string]string{"domain": "example.org", "address": "192.0.2.1", "selector": "mail", "dkim": "KEY"}
	if err := h.server.Kube.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	mail := &fakeMailboxes{boxes: map[string]*stalwart.Mailbox{}}
	h.server.Mailboxes = mail
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "bob", "name": "Bob"})
	if code, _ := h.do("POST", "/v0/users/bob/mailbox", "admin", nil); code != 201 {
		t.Fatal(code)
	}

	mail.entered, mail.gate = make(chan struct{}), make(chan struct{})
	made, locked := make(chan int, 1), make(chan int, 1)
	go func() {
		code, _ := h.do("POST", "/v0/users/bob/mailbox/passwords", "admin", map[string]any{"description": "Phone"})
		made <- code
	}()
	<-mail.entered
	go func() {
		code, _ := h.do("POST", "/v0/users/bob/lock", "admin", nil)
		locked <- code
	}()
	lock := 0
	select {
	case lock = <-locked:
		t.Error("the lock ended while a password was being made")
	case <-time.After(200 * time.Millisecond):
	}
	close(mail.gate)
	if code := <-made; code != 201 {
		t.Errorf("password: %d", code)
	}
	if lock == 0 {
		lock = <-locked
	}
	if lock != 200 {
		t.Errorf("lock: %d", lock)
	}
	if n := len(mail.boxes["bob"].Passwords); n != 0 {
		t.Errorf("%d password made during the lock outlived it", n)
	}
}

// A change of address that comes while an invite is going out waits for
// it: the invite goes to the address it was checked for.
func TestAddressDuringInvite(t *testing.T) {
	h := newHarness(t)
	cm := &corev1.ConfigMap{}
	cm.Namespace, cm.Name = "cell-system", cell.OwnMail
	cm.Data = map[string]string{"domain": "example.org", "address": "192.0.2.1", "selector": "mail", "dkim": "KEY"}
	if err := h.server.Kube.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	h.do("POST", "/v0/users", "admin", map[string]any{"username": "bob", "name": "Bob", "email": "bob@example.org"})
	if code, _ := h.do("POST", "/v0/users/bob/invite", "admin", nil); code != 409 {
		t.Errorf("invite with no way to check the mailbox: %d", code)
	}
	h.server.Mailboxes = &fakeMailboxes{boxes: map[string]*stalwart.Mailbox{}}
	f := h.server.Identity.(*fakeIdentity)
	f.inviting, f.release = make(chan struct{}), make(chan struct{})
	invited, changed := make(chan int, 1), make(chan int, 1)
	go func() {
		code, _ := h.do("POST", "/v0/users/bob/invite", "admin", nil)
		invited <- code
	}()
	<-f.inviting
	go func() {
		code, _ := h.do("PATCH", "/v0/users/bob", "admin", map[string]any{"email": "alice@example.org"})
		changed <- code
	}()
	select {
	case <-changed:
		t.Error("the address changed while an invite was going out")
	case <-time.After(200 * time.Millisecond):
	}
	close(f.release)
	if code := <-invited; code != 201 {
		t.Errorf("invite: %d", code)
	}
}

// mailboxOwners is the empty record of mailbox owners the cell ships with.
func mailboxOwners() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailboxOwners}}
}

// recordOwner records uid as the person m was made for.
func recordOwner(t *testing.T, h *harness, m stalwart.Mailbox, uid string) {
	t.Helper()
	cm := mailboxOwners()
	if err := h.server.Kube.Get(context.Background(), client.ObjectKeyFromObject(cm), cm); err != nil {
		t.Fatal(err)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[m.Name] = ownerRecord(m, uid)
	if err := h.server.Kube.Update(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
}
