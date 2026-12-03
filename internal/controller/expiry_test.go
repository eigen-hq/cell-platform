package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// A personal app lives 14 days from its owner's last sign-in: a failed
// lookup changes nothing, day 10 mails the owner once, day 14 records its
// removal decided policy:expiry. A company app never expires.
func TestExpiry(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	day := 24 * time.Hour
	app := func(name, owner string) *cellv1.App {
		return &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(now.Add(-20 * day))},
			Spec: cellv1.AppSpec{Owner: owner}, Status: cellv1.AppStatus{URL: "https://trial.cell.example.com"}}
	}
	m := cell.Mail{Host: "smtp.example.com", Port: 587, From: "cell@example.com"}
	c := fakeClient(k8s.Scheme(), app("trial", "ada"), app("board", ""),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-config"}, Data: map[string]string{"domain": "cell.example.com"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-mail"}, Data: m.Data()})
	var used time.Time
	var lookupErr error
	var mails []string
	r := &ExpiryReconciler{Client: c, Reader: c, Now: func() time.Time { return now },
		LastUse: func(_ context.Context, app, username string) (time.Time, error) {
			if app != "trial" || username != "ada" {
				t.Errorf("asked for %s of %s", username, app)
			}
			return used, lookupErr
		},
		Email: func(context.Context, string) (string, error) { return "ada@example.com", nil },
		Send: func(_ context.Context, _ cell.Mail, to []string, subject, body string) error {
			mails = append(mails, to[0]+"|"+subject+"|"+body)
			return nil
		}}
	run := func(name string) (ctrl.Result, error) {
		return r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
	}
	get := func() *cellv1.App {
		var a cellv1.App
		if err := c.Get(ctx, client.ObjectKey{Name: "trial"}, &a); err != nil {
			t.Fatal(err)
		}
		return &a
	}
	changes := func() []cellv1.ChangeRequest {
		var l cellv1.ChangeRequestList
		if err := c.List(ctx, &l); err != nil {
			t.Fatal(err)
		}
		return l.Items
	}

	lookupErr = errors.New("authentik unreachable")
	if _, err := run("trial"); err == nil || get().Status.ExpiresAt != nil || len(changes()) != 0 {
		t.Fatalf("a failed lookup: %v %v %d", err, get().Status.ExpiresAt, len(changes()))
	}
	lookupErr = nil

	used = now.Add(-5 * day)
	res, err := run("trial")
	if err != nil || !get().Status.ExpiresAt.Time.Equal(now.Add(9*day)) || len(mails) != 0 || res.RequeueAfter != expiryRecheck {
		t.Fatalf("day 5: %v %v %d %s", err, get().Status.ExpiresAt, len(mails), res.RequeueAfter)
	}

	used = now.Add(-11 * day)
	for range 2 {
		if _, err := run("trial"); err != nil {
			t.Fatal(err)
		}
	}
	if len(mails) != 1 || !strings.HasPrefix(mails[0], "ada@example.com|Your app trial will be removed on ") ||
		!strings.Contains(mails[0], "for 11 days") || !strings.Contains(mails[0], "open it: https://trial.cell.example.com") {
		t.Fatalf("day 11 mails %q", mails)
	}
	if w := get().Status.ExpiryWarned; w == nil || !w.Time.Equal(now.Add(3*day)) || len(changes()) != 0 {
		t.Fatalf("day 11: warned %v, %d changes", w, len(changes()))
	}

	used = time.Time{} // never opened: 20 days since its creation
	for range 2 {
		if _, err := run("trial"); err != nil {
			t.Fatal(err)
		}
	}
	crs := changes()
	if len(crs) != 1 {
		t.Fatalf("%d changes", len(crs))
	}
	cr := crs[0]
	if cr.Name != "expire-trial-"+now.UTC().Format("20060102") || cr.Spec.Action != actionRemove || !cr.Spec.DeleteData ||
		cr.Spec.Approval.By != cellv1.PolicyExpiry || cr.Spec.Approval.Decision != "Approved" || cr.Spec.Requester.Kind != "Operator" {
		t.Errorf("change %s %+v", cr.Name, cr.Spec)
	}
	if reason := byPolicy(&cr, false, get(), now); reason != "" {
		t.Errorf("the change controller refuses the expiry: %s", reason)
	}
	if len(mails) != 1 {
		t.Errorf("a removal mails: %d mails", len(mails))
	}

	if _, err := run("board"); err != nil || len(changes()) != 1 {
		t.Errorf("company app: %v, %d changes", err, len(changes()))
	}
}
