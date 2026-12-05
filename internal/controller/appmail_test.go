package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
)

type fakeAppMail struct {
	domain  string
	have    []string
	removed []string
	err     error
}

func (f *fakeAppMail) SetDomain(d string) { f.domain = d }

func (f *fakeAppMail) AppLogin(_ context.Context, app, have string) (stalwart.Login, error) {
	f.have = append(f.have, have)
	if f.err != nil {
		return stalwart.Login{}, f.err
	}
	if have != "" {
		return stalwart.Login{Address: app + "@" + f.domain, PasswordID: have}, nil
	}
	return stalwart.Login{Address: app + "@" + f.domain, PasswordID: "p1", Secret: "s1"}, nil
}

func (f *fakeAppMail) RemoveApp(_ context.Context, app string) error {
	f.removed = append(f.removed, app)
	return nil
}

// An app that declares mail gets a login of its own on the mail domain,
// kept in its Secret; a personal app gets one that does not work; the
// login goes when the app stops declaring mail (E-341).
func TestAppMail(t *testing.T) {
	ctx := context.Background()
	dns := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.OwnMail},
		Data: map[string]string{"domain": "cell.example", cell.OwnMailDomain: "example.com"}}
	settings := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailSettings},
		Data: map[string][]byte{"host": []byte(cell.OwnMailHost)}}
	c := fakeClient(k8s.Scheme(), dns, settings)
	wiki := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wiki"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Mail: true}}}
	secret := func(app string) map[string]string {
		t.Helper()
		var s corev1.Secret
		err := c.Get(ctx, client.ObjectKey{Namespace: Namespace(app), Name: cell.AppMailSecret}, &s)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for k, v := range s.Data {
			out[k] = string(v)
		}
		return out
	}

	// Without a mail server of its own the app waits.
	r := &AppReconciler{Client: c}
	if _, wait, err := r.ensureMail(ctx, wiki); err != nil || !strings.Contains(wait, "no mail server") {
		t.Fatalf("no server: %q %v", wait, err)
	}

	// Nor once the server is removed and its ConfigMap went with it
	// (E-122): the app waits, and its removal does not.
	gone := &fakeAppMail{}
	without := &AppReconciler{Client: fakeClient(k8s.Scheme()), Mail: gone}
	if _, wait, err := without.ensureMail(ctx, wiki); err != nil || !strings.Contains(wait, "no mail server") {
		t.Fatalf("server removed: %q %v", wait, err)
	}
	if err := without.removeMail(ctx, wiki); err != nil || len(gone.removed) != 0 {
		t.Fatalf("removal without a server: %v %v", err, gone.removed)
	}

	mail := &fakeAppMail{}
	r.Mail = mail
	data, wait, err := r.ensureMail(ctx, wiki)
	if err != nil || wait != "" {
		t.Fatalf("login: %q %v", wait, err)
	}
	if mail.domain != "example.com" || data["username"] != "wiki@example.com" || data["port"] != "2525" || data["secretName"] != cell.AppMailSecret {
		t.Fatalf("data: %v, domain %q", data, mail.domain)
	}
	if s := secret("wiki"); s["username"] != "wiki@example.com" || s["password"] != "s1" || s["passwordId"] != "p1" {
		t.Fatalf("secret: %v", s)
	}
	if m := wiki.Status.Mail; m == nil || m.Address != "wiki@example.com" || !m.Sends || m.Relay != "" {
		t.Fatalf("status: %+v", m)
	}

	// The next pass keeps the password; with the admin's provider the
	// app's mail is relayed there.
	settings.Data["host"] = []byte("smtp.provider.example")
	if err := c.Update(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.ensureMail(ctx, wiki); err != nil || mail.have[1] != "p1" {
		t.Fatalf("again: %v %v", err, mail.have)
	}
	if s := secret("wiki"); s["password"] != "s1" {
		t.Fatalf("password changed: %v", s)
	}
	if m := wiki.Status.Mail; m.Relay != "smtp.provider.example" {
		t.Fatalf("relay: %+v", m)
	}

	// A name a person has waits for another.
	taken := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "anna"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Mail: true}}}
	mail.err = stalwart.ErrTaken
	if _, wait, err := r.ensureMail(ctx, taken); err != nil || !strings.Contains(wait, "anna@example.com") {
		t.Fatalf("taken: %q %v", wait, err)
	}
	mail.err = nil

	// A personal app gets a login the server does not know.
	notes := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}, Spec: cellv1.AppSpec{Owner: "anna", Needs: cellv1.Needs{Mail: true}}}
	calls := len(mail.have)
	if _, _, err := r.ensureMail(ctx, notes); err != nil || len(mail.have) != calls {
		t.Fatalf("personal: %v, %d logins", err, len(mail.have)-calls)
	}
	if s := secret("notes"); s["username"] != "notes@example.com" || s["password"] == "" || s["passwordId"] != "" {
		t.Fatalf("personal secret: %v", s)
	}
	if m := notes.Status.Mail; m == nil || m.Sends {
		t.Fatalf("personal status: %+v", m)
	}

	// Dropped: the account and the Secret go; a personal app's has no
	// account on the server.
	if err := r.dropMail(ctx, wiki); err != nil || secret("wiki") != nil || wiki.Status.Mail != nil {
		t.Fatalf("drop: %v %v %+v", err, secret("wiki"), wiki.Status.Mail)
	}
	if err := r.dropMail(ctx, notes); err != nil || secret("notes") != nil {
		t.Fatalf("drop personal: %v", err)
	}
	if len(mail.removed) != 1 || mail.removed[0] != "wiki" {
		t.Fatalf("removed: %v", mail.removed)
	}
}
