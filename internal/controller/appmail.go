package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
)

// AppMail gives apps logins of their own on the cell's mail server (E-341);
// *stalwart.Client, nil on a cell without its own server.
type AppMail interface {
	SetDomain(domain string)
	AppLogin(ctx context.Context, app, have string) (stalwart.Login, error)
	RemoveApp(ctx context.Context, app string) error
}

// mailSends: an app that declares mail gets a login that sends, unless it
// is personal or a copy: those send nothing as the company (E-341).
func mailSends(app *cellv1.App) bool {
	return app.Spec.Needs.Mail && app.Spec.Owner == "" && app.Spec.CopyOf == nil
}

// ensureMail keeps the app's login in its Secret cell.AppMailSecret and
// returns what templates see as .mail. A personal app or a copy gets the
// same settings with a password the server does not know.
func (r *AppReconciler) ensureMail(ctx context.Context, app *cellv1.App) (map[string]any, string, error) {
	if r.Mail == nil {
		return nil, "the cell has no mail server of its own, so it gives apps no mail login (E-341)", nil
	}
	var dns corev1.ConfigMap
	if err := r.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.OwnMail}, &dns); err != nil {
		return nil, "", err
	}
	domain := dns.Data[cell.OwnMailDomain]
	if domain == "" {
		domain = dns.Data["domain"]
	}
	ns := Namespace(app.Name)
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: cell.AppMailSecret, Labels: map[string]string{cellv1.LabelApp: app.Name}}}
	err := r.Get(ctx, client.ObjectKeyFromObject(sec), sec)
	if client.IgnoreNotFound(err) != nil {
		return nil, "", err
	}
	exists := err == nil
	want := map[string]string{}
	for k, v := range sec.Data {
		want[k] = string(v)
	}
	if !mailSends(app) {
		want["username"] = app.Name + "@" + domain
		if want["password"] == "" || want["passwordId"] != "" {
			want = map[string]string{"username": want["username"], "password": token()}
		}
	} else {
		r.Mail.SetDomain(domain)
		login, err := r.Mail.AppLogin(ctx, app.Name, want["passwordId"])
		switch {
		case errors.Is(err, stalwart.ErrTaken):
			return nil, fmt.Sprintf("%s@%s is a person's mailbox or kept for the mail server: the app needs another name to send mail", app.Name, domain), nil
		case errors.Is(err, stalwart.ErrNotReady):
			return nil, err.Error(), nil
		case err != nil:
			return nil, "", err
		}
		want["username"], want["passwordId"] = login.Address, login.PasswordID
		if login.Secret != "" {
			want["password"] = login.Secret
		}
	}
	old := map[string]string{}
	for k, v := range sec.Data {
		old[k] = string(v)
	}
	if !maps.Equal(old, want) {
		sec.Type, sec.Data = corev1.SecretTypeOpaque, map[string][]byte{}
		for k, v := range want {
			sec.Data[k] = []byte(v)
		}
		if exists {
			err = r.Update(ctx, sec)
		} else {
			err = r.Create(ctx, sec)
		}
		if err != nil {
			return nil, "", err
		}
	}
	app.Status.Mail = &cellv1.MailStatus{Address: want["username"], Sends: mailSends(app), Relay: r.mailRelay(ctx)}
	return map[string]any{"host": cell.OwnMailHost, "port": fmt.Sprint(stalwart.AppsPort), "from": want["username"],
		"username": want["username"], "secretName": cell.AppMailSecret}, "", nil
}

// mailRelay is the admin's mail server apps' mail goes out through, empty
// while the cell's own server delivers it or the settings are unreadable.
func (r *AppReconciler) mailRelay(ctx context.Context) string {
	var sec corev1.Secret
	if err := r.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailSettings}, &sec); err != nil {
		return ""
	}
	if h := string(sec.Data["host"]); h != cell.OwnMailHost {
		return h
	}
	return ""
}

// dropMail revokes the login of an app that no longer declares mail: its
// account goes with the mail it got, and so does its Secret.
func (r *AppReconciler) dropMail(ctx context.Context, app *cellv1.App) error {
	app.Status.Mail = nil
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace(app.Name), Name: cell.AppMailSecret}}
	err := r.Get(ctx, client.ObjectKeyFromObject(sec), sec)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.Mail != nil && len(sec.Data["passwordId"]) > 0 {
		if err := r.Mail.RemoveApp(ctx, app.Name); err != nil {
			return err
		}
	}
	return client.IgnoreNotFound(r.Delete(ctx, sec))
}
