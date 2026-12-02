package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

const (
	// expireAfter is how long a personal app lives unopened (E-192).
	expireAfter = 14 * 24 * time.Hour
	// warnBefore is how long before that its owner is warned.
	warnBefore = 4 * 24 * time.Hour
	// expiryRecheck bounds how long a new sign-in goes unseen.
	expiryRecheck = 6 * time.Hour
	// expiryFresh is how long an expiry decision holds: a removal that
	// waits longer is decided again, after a new look at the sign-ins.
	expiryFresh = 2 * time.Minute
)

// ExpiryReconciler removes a personal app its owner has not opened for 14
// days and mails the owner 4 days before (E-192). The clock starts at the
// later of the app's creation and the owner's last sign-in to it at the
// cell's login, so opening the app keeps it. A failed lookup removes
// nothing. The removal is a remove change decided policy:expiry, which the
// change controller checks again before it runs (byPolicy).
type ExpiryReconciler struct {
	client.Client
	// Reader reads Secrets uncached (E-70).
	Reader client.Reader
	// LastUse is when username last signed in to app; zero for never.
	LastUse func(ctx context.Context, app, username string) (time.Time, error)
	// Email is username's mail address, "" for none.
	Email func(ctx context.Context, username string) (string, error)
	// Send is cell.Mail.Send; tests replace it.
	Send sendFunc
	Now  func() time.Time
}

func (r *ExpiryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	personal := predicate.NewPredicateFuncs(func(o client.Object) bool {
		app, ok := o.(*cellv1.App)
		return ok && app.Spec.Owner != ""
	})
	// Status updates do not wake it: it asks the login on its own schedule.
	return ctrl.NewControllerManagedBy(mgr).Named("expiry").
		For(&cellv1.App{}, builder.WithPredicates(personal, predicate.GenerationChangedPredicate{})).Complete(r)
}

func (r *ExpiryReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *ExpiryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var app cellv1.App
	if err := r.Get(ctx, req.NamespacedName, &app); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if app.Spec.Owner == "" || !app.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	used, err := r.LastUse(ctx, app.Name, app.Spec.Owner)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("last use of %s: %w", app.Name, err)
	}
	start := app.CreationTimestamp.Time
	if used.After(start) {
		start = used
	}
	expires := start.Add(expireAfter).Truncate(time.Second)
	warnAt := expires.Add(-warnBefore)
	now := r.now()
	status := map[string]any{}
	if at := app.Status.ExpiresAt; at == nil || !at.Equal(&metav1.Time{Time: expires}) {
		status["expiresAt"] = metav1.NewTime(expires)
	}
	next := warnAt.Sub(now)
	switch {
	case !now.Before(expires):
		if err := r.expire(ctx, &app, now); err != nil {
			return ctrl.Result{}, err
		}
		next = expiryRecheck
	case !now.Before(warnAt):
		if at := app.Status.ExpiryWarned; at == nil || !at.Equal(&metav1.Time{Time: expires}) {
			if err := r.warn(ctx, &app, expires, now); err != nil {
				return ctrl.Result{}, err
			}
			status["expiryWarned"] = metav1.NewTime(expires)
		}
		next = expires.Sub(now)
	}
	if len(status) > 0 {
		patch, err := json.Marshal(map[string]any{"status": status})
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Status().Patch(ctx, &app, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: min(next, expiryRecheck)}, nil
}

// expire records the app's removal, at most one change a day: one that
// waited too long fails, and the next day's look decides again.
func (r *ExpiryReconciler) expire(ctx context.Context, app *cellv1.App, now time.Time) error {
	cr := &cellv1.ChangeRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "expire-" + app.Name + "-" + now.UTC().Format("20060102")},
		Spec: cellv1.ChangeRequestSpec{
			App: app.Name, Action: actionRemove, DeleteData: true, Risk: "low",
			Requester: cellv1.Requester{Kind: "Operator", Name: operatorName},
			Reason:    fmt.Sprintf("Personal app of %s, not opened for %d days (E-192).", app.Spec.Owner, int(expireAfter.Hours()/24)),
			Approval: cellv1.Approval{Required: true, Decision: "Approved", By: cellv1.PolicyExpiry, At: ptr(metav1.NewTime(now)),
				AppUID: string(app.UID)},
		},
	}
	if err := r.Create(ctx, cr); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// warn mails the owner when the app goes and how to keep it. Without a
// mail server or an address there is no mail; the console shows the date.
func (r *ExpiryReconciler) warn(ctx context.Context, app *cellv1.App, expires, now time.Time) error {
	m, err := cellMail(ctx, r.Reader)
	if err != nil || m == nil {
		return err
	}
	to, err := r.Email(ctx, app.Spec.Owner)
	if err != nil || to == "" {
		return err
	}
	cfg, err := cell.LoadConfig(ctx, r.Reader)
	if err != nil {
		return err
	}
	link := app.Status.URL
	if link == "" {
		link = "https://" + cfg.Host("console") + "/apps/" + app.Name
	}
	day := expires.UTC().Format("Monday, 2 January 2006")
	subject := fmt.Sprintf("Your app %s will be removed on %s (%s)", app.Name, day, cfg.Domain)
	body := fmt.Sprintf("You have not opened your app %s in the cell %s for %d days. On %s the cell removes it with its data.\n\n"+
		"To keep it, open it: %s\n", app.Name, cfg.Domain, int(now.Sub(expires.Add(-expireAfter)).Hours()/24), day, link)
	if err := sender(r.Send)(ctx, *m, []string{to}, subject, body); err != nil {
		return fmt.Errorf("expiry warning for %s: %w", app.Name, err)
	}
	return nil
}
