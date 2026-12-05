package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/health"
	"github.com/eigen-hq/eigen-platform/internal/notify"
)

// WarnedAnnotation marks a task whose warning went out, with the time, and
// on a change its task follows, what IT was warned of (E-109).
const WarnedAnnotation = "cell.internal/warned"

// warnFor is how long after an app needed attention its warning still goes
// out: an older one IT has seen in the console, or the mail server was set
// only later.
const warnFor = time.Hour

// WarningReconciler mails the cell's admins when an app or the cell needs
// attention (E-82, E-212): once per diagnose task the operator opens, and for a change a
// task proposed (E-109) once for each failure of it, through the cell's
// mail server. Without one set there is no mail; the console shows it all.
type WarningReconciler struct {
	client.Client
	// Reader reads Secrets uncached (E-70).
	Reader client.Reader
	// Recipients are the admins' mail addresses.
	Recipients func(context.Context) ([]string, error)
	// Send is cell.Mail.Send; tests replace it.
	Send func(ctx context.Context, m cell.Mail, to []string, subject, body string) error
	Now  func() time.Time
}

func (r *WarningReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// New tasks only; a restart lists every task as new, so none is missed.
	created := predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	if err := ctrl.NewControllerManagedBy(mgr).Named("warnings").
		For(&cellv1.Task{}, builder.WithPredicates(created)).Complete(r); err != nil {
		return err
	}
	// A change a task proposed is read again whenever it changes, once it
	// ended.
	followed := predicate.NewPredicateFuncs(func(o client.Object) bool {
		cr, ok := o.(*cellv1.ChangeRequest)
		return ok && warnsItself(cr)
	})
	return ctrl.NewControllerManagedBy(mgr).Named("change-warnings").
		For(&cellv1.ChangeRequest{}, builder.WithPredicates(followed)).Complete(changeWarnings{r})
}

func (r *WarningReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *WarningReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var t cellv1.Task
	if err := r.Get(ctx, req.NamespacedName, &t); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	now := r.now()
	if t.Spec.Kind != "diagnose" || t.Spec.Requester.Kind != "Operator" || t.Annotations[WarnedAnnotation] != "" ||
		now.Sub(t.CreationTimestamp.Time) > warnFor {
		return ctrl.Result{}, nil
	}
	if t.Spec.App != "" {
		// IT heard of the cell's incident in its own mail: the apps it
		// takes down mail nobody (E-212).
		st, err := health.Load(ctx, r.Reader, now)
		if err != nil {
			return ctrl.Result{}, err
		}
		if st.State == health.StateDegraded && !st.Stale() {
			return ctrl.Result{}, mark(ctx, r, &t, "with the cell's incident since "+st.Since.UTC().Format(time.RFC3339))
		}
	}
	cause, _, _ := strings.Cut(strings.TrimPrefix(t.Spec.Input, "Cause: "), "\n")
	warned, err := r.mail(ctx, t.Spec.App, cause, "The ops agent", now)
	if err != nil || warned == "" {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, mark(ctx, r, &t, warned)
}

// changeWarnings warns of what went wrong with a change a task proposed:
// its failed end and each check that failed or stayed inconclusive, each
// once and only within the hour of the failure. It is the one mail for
// them: the diagnose tasks a fallback opens for the change carry its mark
// and mail nobody. While the task follows the change, the mail goes out
// once the task heard the news (status.told), so it waits while the task's
// agent is at work; after a fallback at once. A failed mail is tried again.
type changeWarnings struct{ *WarningReconciler }

func (w changeWarnings) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var cr cellv1.ChangeRequest
	if err := w.Get(ctx, req.NamespacedName, &cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if cr.Labels[cellv1.LabelDeploy] != "" {
		// A deploy's change: its person hears it there (E-197).
		return ctrl.Result{}, nil
	}
	who := "The ops agent"
	switch cr.Status.FollowedBy {
	case followTask:
		if cr.Status.Told != cell.NewsID(news(&cr)) {
			return ctrl.Result{}, nil
		}
		who = "The agent that proposed the change"
	case followDiagnose:
	default:
		return ctrl.Result{}, nil
	}
	now := w.now()
	recent := func(at *metav1.Time) bool { return at != nil && now.Sub(at.Time) <= warnFor }
	seen := strings.Split(cr.Annotations[WarnedAnnotation], ",")
	keys, causes := seen, []string(nil)
	add := func(key, cause string) {
		if !slices.Contains(seen, key) {
			keys, causes = append(keys, key), append(causes, cause)
		}
	}
	if p := cr.Status.Phase; (p == cellv1.RunFailed || p == cellv1.RunRolledBack) && recent(cr.Status.FinishedAt) {
		add(warnEnd, fmt.Sprintf("change %s ended %s (%s)", cr.Name, p, cr.Status.Message))
	}
	for i, res := range cr.Status.Checks {
		at := res.At
		if at == nil {
			at = cr.Status.FinishedAt
		}
		if (res.State == checkFailed || res.State == checkInconclusive) && i < len(cr.Spec.Checks) && recent(at) {
			add(warnCheck(i), fmt.Sprintf("check %s of change %s %s: %s", describe(cr.Spec.Checks[i]), cr.Name, strings.ToLower(res.State), res.Message))
		}
	}
	if len(causes) == 0 {
		return ctrl.Result{}, nil
	}
	warned, err := w.mail(ctx, cr.Spec.App, strings.Join(causes, "; "), who, now)
	if err != nil || warned == "" {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, mark(ctx, w, &cr, strings.Trim(strings.Join(keys, ","), ","))
}

// The keys of a change's mark: its failed end and each check.
const warnEnd = "end"

func warnCheck(i int) string { return fmt.Sprintf("check-%d", i) }

// warnsItself is whether cr warns IT of its failures itself (E-109): a
// change a task proposed, once it ended with a follow-up. One that ended
// before the operator followed changes has none; its diagnose tasks warn.
func warnsItself(cr *cellv1.ChangeRequest) bool {
	return cr.Spec.Task != "" && cr.Status.FollowedBy != ""
}

// warnedFor is the mark of a diagnose task opened for a failure of cr when
// the change warns of it itself, so the task mails nobody; "" otherwise.
func warnedFor(cr *cellv1.ChangeRequest) string {
	if warnsItself(cr) {
		return "with change " + cr.Name
	}
	return ""
}

// mail warns the admins that app needs attention for cause, and says who
// looks into it. It returns what the mark records: when it went out, or
// that nobody has an address; "" when the cell has no mail server.
func (r *WarningReconciler) mail(ctx context.Context, app, cause, who string, now time.Time) (string, error) {
	cfg, err := cell.LoadConfig(ctx, r.Reader)
	if err != nil {
		return "", err
	}
	subject := fmt.Sprintf("%s needs attention (%s)", app, cfg.Domain)
	body := fmt.Sprintf("The app %s in the cell %s needs attention.\n\nCause: %s\n\n"+
		"%s is looking into it; what it proposes waits for your approval.\n\n"+
		"Open the app in the console: https://%s/apps/%s\n",
		app, cfg.Domain, cause, who, cfg.Host("console"), app)
	if app == "" {
		app = "the cell"
		subject = fmt.Sprintf("The cell needs attention (%s)", cfg.Domain)
		body = fmt.Sprintf("The cell %s needs attention.\n\nCause: %s\n\n"+
			"%s is looking into it and says in the console what it finds and what needs you.\n\n"+
			"Open the console: https://%s/\n",
			cfg.Domain, cause, who, cfg.Host("console"))
	}
	// Sent before it is marked: a mark that fails sends it again, a mail
	// that fails is tried again.
	warned, err := tell(ctx, r.Reader, r.Send, r.Recipients, subject, body, now)
	if err != nil {
		return "", fmt.Errorf("warning about %s: %w", app, err)
	}
	return warned, nil
}

// nobody is the mark of a warning that reached nobody.
const nobody = "nobody: no admin has a mail address"

// tell warns the admins: by mail when the cell has a mail server and an
// admin an address, and on each of the cell's channels (E-267). It returns
// what the mark records: when it went out, or that it reached nobody; ""
// when the cell has neither a mail server nor a channel. A channel that
// fails once the warning went out elsewhere is only logged: trying again
// would repeat it everywhere else.
func tell(ctx context.Context, rd client.Reader, send sendFunc, recipients func(context.Context) ([]string, error),
	subject, body string, now time.Time) (string, error) {
	m, err := cellMail(ctx, rd)
	if err != nil {
		return "", err
	}
	channels, err := notify.Read(ctx, rd)
	if err != nil {
		return "", err
	}
	if m == nil && len(channels) == 0 {
		return "", nil
	}
	mailed := false
	if m != nil {
		to, err := recipients(ctx)
		if err != nil {
			return "", err
		}
		if len(to) > 0 {
			if err := sender(send)(ctx, *m, to, subject, body); err != nil {
				return "", err
			}
			mailed = true
		}
	}
	sent, err := notify.All(ctx, channels, subject, body)
	switch {
	case err != nil && !mailed && sent == 0:
		return "", err
	case err != nil:
		logf.FromContext(ctx).Error(err, "warning not sent to every channel", "subject", subject)
	case !mailed && sent == 0:
		return nobody, nil
	}
	return now.UTC().Format(time.RFC3339), nil
}

// cellMail reads the cell's mail server; nil when none is set.
func cellMail(ctx context.Context, rd client.Reader) (*cell.Mail, error) {
	var s corev1.Secret
	err := rd.Get(ctx, system(cell.MailSettings), &s)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m, err := cell.ReadMail(s.Data)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

type sendFunc func(ctx context.Context, m cell.Mail, to []string, subject, body string) error

// sender is send, or cell.Mail.Send when nil.
func sender(send sendFunc) sendFunc {
	if send != nil {
		return send
	}
	return func(ctx context.Context, m cell.Mail, to []string, subject, body string) error {
		return m.Send(ctx, to, subject, body)
	}
}

// mark records on obj what IT was warned of.
func mark(ctx context.Context, c client.Client, obj client.Object, warned string) error {
	return annotate(ctx, c, obj, WarnedAnnotation, warned)
}

func annotate(ctx context.Context, c client.Client, obj client.Object, key, value string) error {
	return annotateAll(ctx, c, obj, map[string]string{key: value})
}

func annotateAll(ctx context.Context, c client.Client, obj client.Object, annotations map[string]string) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": annotations}})
	if err != nil {
		return err
	}
	return c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patch))
}
