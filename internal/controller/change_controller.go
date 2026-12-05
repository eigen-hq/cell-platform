package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// changeFinalizer keeps a running change until it ended.
var changeFinalizer = cellv1.GroupVersion.Group + "/change"

// ChangeReconciler executes ChangeRequests, one per app at a time: wait for
// approval, back up, apply the patch, wait for the health check and roll
// back to the backup (spec and data) if it does not pass in time.
type ChangeReconciler struct {
	client.Client
	// Reader reads the backup gateway's lock past the cache.
	Reader client.Reader
	Now    func() time.Time
	// Metrics is the metrics store the checks ask (cell.MetricsURL if
	// empty).
	Metrics string
	// Logs is the log store the logLineGone checks ask (cell.LogsURL if
	// empty, E-317).
	Logs string
	// Buckets reaches the object storage (Garage if nil).
	Buckets Buckets
	// ResticImage fetches a copy of the mail server's store (E-276).
	ResticImage string
	// passes holds each change's last pass over the store.
	passes sync.Map
}

func (r *ChangeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// A change waits for its backup, its app and its restore.
	byChange := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		name := o.GetLabels()[labelChange]
		if rs, ok := o.(*cellv1.Restore); ok {
			name = rs.Spec.Change
		}
		if name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
	})
	return ctrl.NewControllerManagedBy(mgr).For(&cellv1.ChangeRequest{}).
		Watches(&cellv1.Backup{}, byChange).
		Watches(&cellv1.Restore{}, byChange).
		Watches(&cellv1.App{}, handler.EnqueueRequestsFromMapFunc(r.changesOf)).
		Complete(r)
}

// changesOf maps an app to its running changes.
func (r *ChangeReconciler) changesOf(ctx context.Context, o client.Object) []reconcile.Request {
	var changes cellv1.ChangeRequestList
	if err := r.List(ctx, &changes); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for _, cr := range changes.Items {
		if cr.Spec.App == o.GetName() && !finished(cr.Status.Phase) {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Name: cr.Name}})
		}
	}
	return reqs
}

// patched is the app spec a change makes of spec, read as it applies it.
func patched(spec, patch []byte) (cellv1.AppSpec, error) {
	var out cellv1.AppSpec
	next, err := jsonpatch.MergePatch(spec, patch)
	if err != nil {
		return out, fmt.Errorf("patch: %w", err)
	}
	if err := json.Unmarshal(next, &out); err != nil {
		return out, fmt.Errorf("patched spec: %w", err)
	}
	return out, nil
}

func (r *ChangeReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *ChangeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var cr cellv1.ChangeRequest
	if err := r.Get(ctx, req.NamespacedName, &cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	holder := "ChangeRequest/" + cr.Name
	// A change backs up before and may restore after: it holds the backup
	// gateway's target from start to end, rollback included.
	lockUser := "change/" + cr.Name
	release := func() error {
		if err := releaseApp(ctx, r, cr.Spec.App, holder); err != nil {
			return err
		}
		return releaseGateway(ctx, r, apiReader(r.Reader, r), lockUser)
	}
	// A started change (it holds the app) is not given up halfway: deleting
	// it waits until it ended. Waiting or ended changes go at once.
	if !cr.DeletionTimestamp.IsZero() && cr.Status.Phase != cellv1.RunRunning {
		if err := release(); err != nil {
			return ctrl.Result{}, err
		}
		if controllerutil.RemoveFinalizer(&cr, changeFinalizer) {
			return ctrl.Result{}, r.Update(ctx, &cr)
		}
		return ctrl.Result{}, nil
	}
	if cr.DeletionTimestamp.IsZero() && controllerutil.AddFinalizer(&cr, changeFinalizer) {
		return ctrl.Result{RequeueAfter: time.Second}, r.Update(ctx, &cr)
	}
	if finished(cr.Status.Phase) {
		if err := release(); err != nil {
			return ctrl.Result{}, err
		}
		var res ctrl.Result
		if cr.Status.Phase == cellv1.RunSucceeded && watching(&cr) != "" {
			var err error
			if res, err = r.watch(ctx, &cr); err != nil {
				return res, err
			}
		} else {
			r.passes.Delete(passKey(&cr))
		}
		// One set aside for another option of its answer: the task hears
		// of the approved one (E-247).
		if cr.Status.Phase == cellv1.RunRejected && cr.Spec.Task != "" && cr.Spec.Approval.By != cellv1.PolicyExclusive {
			return r.tellRejected(ctx, &cr)
		}
		if cr.Status.FollowedBy != followTask {
			return res, nil
		}
		follow, err := r.followUp(ctx, &cr)
		if err != nil || res.RequeueAfter == 0 || (follow.RequeueAfter > 0 && follow.RequeueAfter < res.RequeueAfter) {
			return follow, err
		}
		return res, nil
	}
	set := func(phase cellv1.RunPhase, msg string, after time.Duration) (ctrl.Result, error) {
		if cr.Status.Phase == phase && cr.Status.Message == msg {
			return ctrl.Result{RequeueAfter: after}, nil
		}
		cr.Status.Phase, cr.Status.Message = phase, msg
		return ctrl.Result{RequeueAfter: after}, r.Status().Update(ctx, &cr)
	}
	end := func(phase cellv1.RunPhase, msg string) (ctrl.Result, error) {
		// The change's backup runs under the change's hold on the app: it is
		// cancelled, its job stopped, before the change lets go of the app.
		if running, err := r.cancelBackup(ctx, &cr); err != nil || running {
			if err != nil {
				return ctrl.Result{}, err
			}
			return set(cr.Status.Phase, "stopping backup "+cr.Status.Backup+" before ending: "+msg, 2*time.Second)
		}
		cr.Status.Phase, cr.Status.Message, cr.Status.FinishedAt = phase, msg, ptr(metav1.NewTime(r.now()))
		// The task that proposed the change hears how it went (E-109); a
		// rejected one it hears once, with nothing to follow (E-178).
		switch {
		case cr.Spec.Task != "" && phase != cellv1.RunRejected:
			cr.Status.FollowedBy = followTask
		case cr.Labels[cellv1.LabelDeploy] != "" && (phase == cellv1.RunFailed || phase == cellv1.RunRolledBack):
			// A deploy's own change: its person hears it there (E-197).
			cr.Status.FollowedBy = followDeploy
		}
		if err := r.Status().Update(ctx, &cr); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, release()
	}
	wait := 5 * time.Second
	if cr.Spec.App == cell.MailBackupKey {
		return r.restoreMail(ctx, &cr, set, end)
	}

	action := cr.Spec.Action
	if action == "" {
		action = actionUpdate
	}
	var app cellv1.App
	err := r.Get(ctx, client.ObjectKey{Name: cr.Spec.App}, &app)
	gone := apierrors.IsNotFound(err)
	if err != nil && !gone {
		return ctrl.Result{}, err
	}
	// A removal that deleted the app goes on without it: its data is next.
	removed := action == actionRemove && cr.Status.AppliedAt != nil
	if gone && action != actionInstall && !removed {
		return end(cellv1.RunFailed, "app "+cr.Spec.App+" does not exist")
	}

	removing := !gone && !app.DeletionTimestamp.IsZero()
	if cr.Status.Phase != cellv1.RunRunning {
		switch {
		case removing:
			return end(cellv1.RunFailed, "app "+app.Name+" is being removed")
		case cr.Spec.Approval.Decision == "Rejected":
			return end(cellv1.RunRejected, "rejected by "+cr.Spec.Approval.By)
		case cr.Spec.Approval.Required && cr.Spec.Approval.Decision != "Approved":
			return set(cellv1.RunWaitingForApproval, "waiting for approval", 0)
		}
		if why := byPolicy(&cr, gone, &app, r.now()); why != "" {
			return end(cellv1.RunFailed, why)
		}
		if cr.Spec.Approval.By == cellv1.PolicyAutonomy && !gone {
			// The pods, and the templates a restart starts new ones from.
			var pods corev1.PodList
			var deploys appsv1.DeploymentList
			var sets appsv1.StatefulSetList
			var specs []corev1.PodSpec
			for _, l := range []client.ObjectList{&pods, &deploys, &sets} {
				if err := apiReader(r.Reader, r).List(ctx, l, client.InNamespace(Namespace(app.Name))); err != nil {
					return ctrl.Result{}, err
				}
			}
			for _, p := range pods.Items {
				specs = append(specs, p.Spec)
			}
			for _, d := range deploys.Items {
				specs = append(specs, d.Spec.Template.Spec)
			}
			for _, s := range sets.Items {
				specs = append(specs, s.Spec.Template.Spec)
			}
			if cellv1.RunsLatest(specs...) {
				return end(cellv1.RunFailed, "decided by "+cellv1.PolicyAutonomy+", but app "+app.Name+" runs an unpinned latest image: a person decides")
			}
		}
		if action == actionInstall {
			return r.install(ctx, &cr, gone, &app, holder, set, end)
		}
		// A restart neither backs up nor restores: it needs no target; nor
		// does a personal app, which has no backups (E-189).
		if action != actionRestart && app.Spec.Owner == "" {
			if why, err := acquireGateway(ctx, r, apiReader(r.Reader, r), lockUser); err != nil || why != "" {
				if err != nil {
					return ctrl.Result{}, err
				}
				return set(cellv1.RunPending, why, wait)
			}
		}
		ok, current, err := acquireApp(ctx, r, &app, holder)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ok {
			return set(cellv1.RunPending, "waiting for "+current, wait)
		}
		// A manager decides for an app of their departments. The app as it
		// is now, read past the cache, must be that app, and as it is and as
		// the change makes it, still one of them.
		if scope := cr.Spec.Approval.Scope; scope != nil {
			var now cellv1.App
			if err := apiReader(r.Reader, r).Get(ctx, client.ObjectKey{Name: app.Name}, &now); err != nil {
				return ctrl.Result{}, err
			}
			if string(now.UID) != cr.Spec.Approval.AppUID {
				return end(cellv1.RunFailed, "app "+app.Name+" was installed again after "+cr.Spec.Approval.By+" approved: propose the change again")
			}
			ok := cellv1.Within(scope, now.Spec.Access.Groups)
			if ok && cr.Spec.Patch != nil {
				cur, err := json.Marshal(now.Spec)
				if err != nil {
					return ctrl.Result{}, err
				}
				spec, err := patched(cur, cr.Spec.Patch.Raw)
				if err != nil {
					return end(cellv1.RunFailed, err.Error())
				}
				ok = cellv1.Within(scope, spec.Access.Groups)
				if ok && cellv1.OpensPorts(app.Name, now.Spec.Access, spec.Access) {
					return end(cellv1.RunFailed, "the change opens a port or a host of app "+app.Name+", which reaches past the departments of "+cr.Spec.Approval.By+", who approved: propose the change again for an admin")
				}
			}
			if !ok {
				return end(cellv1.RunFailed, "app "+app.Name+" is no longer open only to the departments of "+cr.Spec.Approval.By+", who approved: propose the change again for an admin")
			}
		}
		// A deploy's update changes the app the deploy pins, also after an
		// admin's approval, which pins nothing (E-195).
		if dep := cr.Labels[cellv1.LabelDeploy]; dep != "" {
			var d cellv1.Deploy
			if err := r.Get(ctx, client.ObjectKey{Name: dep}, &d); err != nil {
				if apierrors.IsNotFound(err) {
					return end(cellv1.RunFailed, "deploy "+dep+", whose change this is, is gone")
				}
				return ctrl.Result{}, err
			}
			if pin := d.Spec.Start; pin != nil && pin.AppUID != "" {
				var now cellv1.App
				if err := apiReader(r.Reader, r).Get(ctx, client.ObjectKey{Name: app.Name}, &now); err != nil {
					return ctrl.Result{}, err
				}
				if string(now.UID) != pin.AppUID {
					return end(cellv1.RunFailed, "app "+app.Name+" is not the one deploy "+dep+" updates: run the deploy again")
				}
			}
		}
		cr.Status.StartedAt, cr.Status.AppUID = ptr(metav1.NewTime(r.now())), string(app.UID)
		if action == actionRestart {
			return set(cellv1.RunRunning, "restarting the app", time.Second)
		}
		return set(cellv1.RunRunning, "backing up", time.Second)
	}
	if action == actionInstall && cr.Status.AppliedAt == nil {
		// Started; its app is not created yet, or not recorded.
		return r.install(ctx, &cr, gone, &app, holder, set, end)
	}
	if gone && action == actionInstall {
		// The cache may not show the app this change just created yet. A
		// deleted app keeps its finalizer until this change ends, so an app
		// that stays gone was forced out.
		if cr.Status.AppliedAt != nil && r.now().Sub(cr.Status.AppliedAt.Time) < time.Minute {
			return set(cellv1.RunRunning, "waiting for the health check", time.Second)
		}
		return end(cellv1.RunFailed, "app "+cr.Spec.App+" disappeared during the install")
	}
	if gone {
		return r.deleteData(ctx, &cr, set, end)
	}
	if cr.Status.AppUID != "" && cr.Status.AppUID != string(app.UID) {
		return end(cellv1.RunFailed, "app "+app.Name+" was removed and reinstalled while the change ran")
	}
	if removed && removing {
		// Removal waits for running operations: let go of the app.
		if err := releaseApp(ctx, r, app.Name, holder); err != nil {
			return ctrl.Result{}, err
		}
		return set(cellv1.RunRunning, "waiting for the app to be removed", wait)
	}
	// Removing the app ends the change; only a restore that is replacing
	// data runs to its end first.
	if removing && cr.Status.Restore == "" {
		return end(cellv1.RunFailed, "app "+app.Name+" was removed while the change ran")
	}
	if action == actionInstall {
		return r.installed(ctx, &cr, &app, set, end)
	}
	if action == actionRestart {
		return r.restart(ctx, &cr, &app, set, end)
	}

	// A change made for another state of the app ends before its backup,
	// and again right before its snapshot.
	if cr.Status.PreviousSpec == nil {
		if why := pinned(&cr, &app); why != "" {
			return end(cellv1.RunFailed, why)
		}
	}

	// 1. Rollback point.
	if cr.Status.Backup == "" {
		cr.Status.Backup = "none"
		if app.Backed() {
			cr.Status.Backup = cr.Name + "-pre"
		}
		return ctrl.Result{RequeueAfter: time.Second}, r.Status().Update(ctx, &cr)
	}
	if cr.Status.PreviousSpec == nil && cr.Status.Backup != "none" {
		// The backup can wait forever for a volume lost with a machine: the
		// app's move (E-229) goes first. Checked before the backup is made,
		// so ending (which cancels it) never makes it again, and only until
		// the change's restore starts (a restore change keeps no previous spec).
		if cr.Status.Restore == "" {
			if machine, err := moveWaiting(ctx, apiReader(r.Reader, r), app.Name); err != nil || machine != "" {
				if err != nil {
					return ctrl.Result{}, err
				}
				return end(cellv1.RunFailed, "app "+app.Name+" moves off "+machine+", which is gone; nothing changed")
			}
		}
		// Bound to this change's UID: a backup left by an earlier change of
		// the same name is replaced, never taken as this change's.
		b := &cellv1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: cr.Status.Backup, Labels: runLabels(map[string]string{cellv1.LabelApp: app.Name}, labelChange, cr.Name)},
			Spec:       cellv1.BackupSpec{App: app.Name, Reason: "pre-change"},
		}
		if ok, err := ensureChild(ctx, r, b, string(cr.UID)); err != nil || !ok {
			return ctrl.Result{RequeueAfter: wait}, err
		}
		switch b.Status.Phase {
		case cellv1.RunCompleted:
		case cellv1.RunFailed:
			return end(cellv1.RunFailed, "backup before the change failed, nothing changed: "+b.Status.Message)
		default:
			return set(cellv1.RunRunning, "backing up", wait)
		}
	}

	switch action {
	case actionRemove:
		return r.removeApp(ctx, &cr, &app, set, end)
	case actionRestore:
		return r.restore(ctx, &cr, &app, removing, set, end)
	}

	// 2. The change itself. The original spec is recorded before the app
	// is touched, so a restart in between resumes instead of losing it.
	if cr.Status.PreviousSpec == nil {
		if cr.Spec.Patch == nil {
			return end(cellv1.RunFailed, "no patch")
		}
		if why := pinned(&cr, &app); why != "" {
			return end(cellv1.RunFailed, why)
		}
		prev, err := json.Marshal(app.Spec)
		if err != nil {
			return ctrl.Result{}, err
		}
		cr.Status.PreviousSpec, cr.Status.BaseGeneration = &apiextensionsv1.JSON{Raw: prev}, app.Generation
		cr.Status.Message = "applying the change"
		return ctrl.Result{RequeueAfter: time.Second}, r.Status().Update(ctx, &cr)
	}
	if cr.Status.AppliedGeneration == 0 {
		var spec cellv1.AppSpec
		var err error
		if w := cr.Spec.Replace; w != nil {
			err = json.Unmarshal(w.Raw, &spec)
		} else {
			spec, err = patched(cr.Status.PreviousSpec.Raw, cr.Spec.Patch.Raw)
		}
		if err != nil {
			return end(cellv1.RunFailed, err.Error())
		}
		cur, err := json.Marshal(app.Spec)
		if err != nil {
			return ctrl.Result{}, err
		}
		if want, _ := json.Marshal(spec); !sameJSON(cur, want) {
			// The spec is made from the snapshot: an edit since would be
			// lost. The update below fails when one comes in meanwhile.
			if app.Generation != cr.Status.BaseGeneration {
				return end(cellv1.RunFailed, "app "+app.Name+" changed after this change was made for it: make it again")
			}
			app.Spec = spec
			metav1.SetMetaDataAnnotation(&app.ObjectMeta, cellv1.AnnotationChange, string(cr.UID))
			if err := r.Update(ctx, &app); err != nil {
				if apierrors.IsInvalid(err) {
					return end(cellv1.RunFailed, "patched spec rejected: "+err.Error())
				}
				return ctrl.Result{}, err
			}
		} else if app.Generation != cr.Status.BaseGeneration &&
			(app.Annotations[cellv1.AnnotationChange] != string(cr.UID) || app.Generation != cr.Status.BaseGeneration+1) {
			// The spec is as this change would make it, but another writer
			// made it so: not this change's to check or roll back.
			return end(cellv1.RunFailed, "app "+app.Name+" changed after this change was made for it: make it again")
		}
		if app.Generation == cr.Status.BaseGeneration {
			return end(cellv1.RunSucceeded, "nothing to change")
		}
		cr.Status.AppliedGeneration, cr.Status.AppliedAt = app.Generation, ptr(metav1.NewTime(r.now()))
		cr.Status.Message = "waiting for the health check"
		return ctrl.Result{RequeueAfter: wait}, r.Status().Update(ctx, &cr)
	}

	// 3. Health check and checks, or rollback once the app had its time.
	if cr.Status.Restore == "" {
		rollback := func(why string) (ctrl.Result, error) {
			// Record the decision first: a restart from here on resumes the
			// rollback instead of mistaking the reverted app for success.
			cr.Status.Restore = rollbackRestore(&cr)
			cr.Status.Message = why + ", rolling back"
			if cr.Status.Restore == "none" {
				// From here on the health window of the previous spec.
				cr.Status.HealthFrom = ptr(metav1.NewTime(r.now()))
				if cr.Status.Backup != "none" {
					cr.Status.Message += "; the data stays, backup " + cr.Status.Backup + " holds it from before"
				}
			}
			return ctrl.Result{RequeueAfter: time.Second}, r.Status().Update(ctx, &cr)
		}
		if cr.Status.CheckedFrom != nil || appReadyAt(&app, cr.Status.AppliedGeneration) {
			return r.verify(ctx, &cr, &app, cr.Status.AppliedGeneration, "app healthy with the change", rollback, set, end)
		}
		from, err := r.healthFrom(ctx, &cr, &app)
		if err != nil {
			return ctrl.Result{}, err
		}
		if from == nil {
			return set(cellv1.RunRunning, rollingOut, wait)
		}
		timeout := healthDeadline(&app, cr.Status.AppliedGeneration)
		if r.now().Sub(from.Time) < timeout {
			return set(cellv1.RunRunning, "waiting for the health check", wait)
		}
		reason := "no condition"
		if c := apimeta.FindStatusCondition(app.Status.Conditions, condReady); c != nil {
			reason = c.Message
		}
		return rollback(fmt.Sprintf("unhealthy after %s (%s)", timeout, reason))
	}

	// 4. Rollback: previous spec, then the data of the backup.
	var prev cellv1.AppSpec
	if err := json.Unmarshal(cr.Status.PreviousSpec.Raw, &prev); err != nil {
		return ctrl.Result{}, err
	}
	if cur, err := json.Marshal(app.Spec); err != nil {
		return ctrl.Result{}, err
	} else if !sameJSON(cur, cr.Status.PreviousSpec.Raw) {
		app.Spec = prev
		if err := r.Update(ctx, &app); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if cr.Status.Restore != "none" {
		rs := &cellv1.Restore{
			ObjectMeta: metav1.ObjectMeta{Name: cr.Status.Restore, Labels: runLabels(map[string]string{cellv1.LabelApp: app.Name}, labelChange, cr.Name)},
			Spec:       cellv1.RestoreSpec{App: app.Name, Backup: cr.Status.Backup, Change: cr.Name},
		}
		if ok, err := ensureChild(ctx, r, rs, string(cr.UID)); err != nil || !ok {
			return ctrl.Result{RequeueAfter: wait}, err
		}
		switch rs.Status.Phase {
		case cellv1.RunCompleted:
		case cellv1.RunFailed:
			return end(cellv1.RunFailed, "rollback failed: "+rs.Status.Message)
		default:
			return ctrl.Result{RequeueAfter: wait}, nil
		}
	}
	if removing {
		return end(cellv1.RunFailed, cr.Status.Message+"; app "+app.Name+" was removed")
	}
	if appReadyAt(&app, app.Generation) && app.Spec.Version == app.Status.Version {
		return end(cellv1.RunRolledBack, cr.Status.Message+"; back on "+app.Status.Version)
	}
	// A move of the app off a gone machine waits for its lock (E-229):
	// the rollback is done, the app's health comes with the move.
	if machine, err := moveWaiting(ctx, apiReader(r.Reader, r), app.Name); err != nil || machine != "" {
		if err != nil {
			return ctrl.Result{}, err
		}
		return end(cellv1.RunFailed, cr.Status.Message+"; app "+app.Name+" moves off "+machine+", which is gone")
	}
	// Without a restore the previous spec may not run on what the change
	// left: after Flux's grace and its window, as a change gets them
	// (healthFrom), the change ends, so a person can restore.
	if cr.Status.Restore == "none" && cr.Status.HealthFrom != nil && r.now().Sub(cr.Status.HealthFrom.Time) >= fluxGrace+healthDeadline(&app, app.Generation) {
		return end(cellv1.RunFailed, cr.Status.Message+"; the previous spec is not healthy either")
	}
	return ctrl.Result{RequeueAfter: wait}, nil
}

// rollbackRestore names the restore a rollback runs. A change that applied
// itself leaves the data to a person (E-205): its backup may predate writes
// the old version kept taking while the update waited.
func rollbackRestore(cr *cellv1.ChangeRequest) string {
	if cr.Status.Backup == "none" || cr.Spec.Approval.By == cellv1.PolicyAutonomy {
		return "none"
	}
	return cr.Name + "-rollback"
}

// sameJSON compares two JSON documents by value, numbers as written: a
// float would make two large integers one.
func sameJSON(a, b []byte) bool {
	var x, y any
	read := func(raw []byte, v *any) error {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		return dec.Decode(v)
	}
	if read(a, &x) != nil || read(b, &y) != nil {
		return false
	}
	return equality.Semantic.DeepEqual(x, y)
}

// fluxGrace is how long a change waits for Flux to be done with its spec
// before the health window starts anyway: a Helm action waits up to five
// minutes by default, and Flux may first finish other apps' actions.
const (
	fluxGrace  = 10 * time.Minute
	rollingOut = "waiting for the change to roll out"
)

// healthFrom is when the health window of the applied spec started, nil
// while the operator or Flux is not done with that spec yet: a slow Flux
// does not count against the app. It waits at most fluxGrace.
func (r *ChangeReconciler) healthFrom(ctx context.Context, cr *cellv1.ChangeRequest, app *cellv1.App) (*metav1.Time, error) {
	if cr.Status.HealthFrom != nil {
		return cr.Status.HealthFrom, nil
	}
	gen := cr.Status.AppliedGeneration
	w := apimeta.FindStatusCondition(app.Status.Conditions, condWorkload)
	busy := app.Status.ObservedGeneration < gen || w != nil && w.Reason == reasonFluxPending && w.ObservedGeneration >= gen
	if busy && r.now().Sub(cr.Status.AppliedAt.Time) < fluxGrace {
		return nil, nil
	}
	cr.Status.HealthFrom = ptr(metav1.NewTime(r.now()))
	return cr.Status.HealthFrom, r.Status().Update(ctx, cr)
}

// appReadyAt reports whether the app passed its health check for the given
// spec generation (or a newer one).
func appReadyAt(app *cellv1.App, generation int64) bool {
	c := apimeta.FindStatusCondition(app.Status.Conditions, condReady)
	return app.Status.ObservedGeneration >= generation && c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration >= generation
}

// cancelBackup deletes the change's backup while it runs (deleting cancels
// it) and reports whether it still exists unfinished.
func (r *ChangeReconciler) cancelBackup(ctx context.Context, cr *cellv1.ChangeRequest) (bool, error) {
	if cr.Status.Backup == "" || cr.Status.Backup == "none" {
		return false, nil
	}
	var b cellv1.Backup
	if err := r.Get(ctx, client.ObjectKey{Name: cr.Status.Backup}, &b); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if b.Labels[labelRun] != string(cr.UID) || finished(b.Status.Phase) {
		return false, nil
	}
	if b.DeletionTimestamp.IsZero() {
		if err := r.Delete(ctx, &b); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	return true, nil
}

// Actions of a ChangeRequest.
const (
	actionUpdate  = "update"
	actionInstall = "install"
	actionRemove  = "remove"
	actionRestore = "restore"
	actionRestart = "restart"
)

type (
	setFunc func(phase cellv1.RunPhase, msg string, after time.Duration) (ctrl.Result, error)
	endFunc func(phase cellv1.RunPhase, msg string) (ctrl.Result, error)
)

// install creates the app with the change's spec, already held by the
// change, so nothing else starts on it before its first health check.
func (r *ChangeReconciler) install(ctx context.Context, cr *cellv1.ChangeRequest, gone bool, app *cellv1.App, holder string, set setFunc, end endFunc) (ctrl.Result, error) {
	if !gone && app.Annotations[lockKey] != holder {
		return end(cellv1.RunFailed, "app "+cr.Spec.App+" is already installed")
	}
	if gone {
		// A removal outlives its app (deleting the data comes last); a new
		// install of the name waits for it instead of adopting the data.
		var changes cellv1.ChangeRequestList
		if err := r.List(ctx, &changes); err != nil {
			return ctrl.Result{}, err
		}
		for _, other := range changes.Items {
			if other.Spec.App == cr.Spec.App && other.Spec.Action == actionRemove && other.Status.Phase == cellv1.RunRunning {
				return set(cellv1.RunPending, "waiting for ChangeRequest/"+other.Name+" to finish removing the app", 5*time.Second)
			}
		}
		if cr.Spec.Patch == nil {
			return end(cellv1.RunFailed, "no spec to install")
		}
		var spec cellv1.AppSpec
		if err := json.Unmarshal(cr.Spec.Patch.Raw, &spec); err != nil {
			return end(cellv1.RunFailed, "spec: "+err.Error())
		}
		// Started before its app exists: deleting the change as it was
		// read while it waited then fails, so no app stays behind it.
		if cr.Status.Phase != cellv1.RunRunning {
			cr.Status.StartedAt = ptr(metav1.NewTime(r.now()))
			return set(cellv1.RunRunning, "installing the app", time.Second)
		}
		*app = cellv1.App{
			ObjectMeta: metav1.ObjectMeta{Name: cr.Spec.App, Annotations: map[string]string{lockKey: holder}},
			Spec:       spec,
		}
		if err := r.Create(ctx, app); err != nil {
			if apierrors.IsInvalid(err) {
				return end(cellv1.RunFailed, "spec rejected: "+err.Error())
			}
			return ctrl.Result{}, err
		}
	}
	now := ptr(metav1.NewTime(r.now()))
	cr.Status.StartedAt, cr.Status.AppUID, cr.Status.Backup = now, string(app.UID), "none"
	cr.Status.AppliedGeneration, cr.Status.AppliedAt = app.Generation, now
	return set(cellv1.RunRunning, "waiting for the health check", 5*time.Second)
}

// installed ends an install with the app's first health check. An app that
// does not become healthy stays installed for diagnosis.
func (r *ChangeReconciler) installed(ctx context.Context, cr *cellv1.ChangeRequest, app *cellv1.App, set setFunc, end endFunc) (ctrl.Result, error) {
	if cr.Status.CheckedFrom != nil || appReadyAt(app, cr.Status.AppliedGeneration) {
		return r.verify(ctx, cr, app, cr.Status.AppliedGeneration, "app installed and healthy", func(why string) (ctrl.Result, error) {
			return end(cellv1.RunFailed, why+"; the app stays installed for diagnosis")
		}, set, end)
	}
	from, err := r.healthFrom(ctx, cr, app)
	if err != nil {
		return ctrl.Result{}, err
	}
	if from == nil {
		return set(cellv1.RunRunning, rollingOut, 5*time.Second)
	}
	timeout := healthDeadline(app, cr.Status.AppliedGeneration)
	if r.now().Sub(from.Time) < timeout {
		return set(cellv1.RunRunning, "waiting for the health check", 5*time.Second)
	}
	reason := "no condition"
	if c := apimeta.FindStatusCondition(app.Status.Conditions, condReady); c != nil {
		reason = c.Message
	}
	return end(cellv1.RunFailed, fmt.Sprintf("unhealthy after %s (%s); the app stays installed for diagnosis", timeout, reason))
}

// removeApp deletes the app once its backup is done. The change then lets
// go of the app (see Reconcile); nothing new starts on an app that is being
// removed.
func (r *ChangeReconciler) removeApp(ctx context.Context, cr *cellv1.ChangeRequest, app *cellv1.App, set setFunc, end endFunc) (ctrl.Result, error) {
	if cr.Status.AppliedAt == nil {
		// The spec it removes: deleteData reads whose app it was.
		prev, err := json.Marshal(app.Spec)
		if err != nil {
			return ctrl.Result{}, err
		}
		cr.Status.PreviousSpec = &apiextensionsv1.JSON{Raw: prev}
		cr.Status.AppliedAt = ptr(metav1.NewTime(r.now()))
		return set(cellv1.RunRunning, "removing the app", time.Second)
	}
	// An expiry resumed after an outage may meet an app opened since: the
	// next look at the sign-ins decides again.
	if a := cr.Spec.Approval; a.By == cellv1.PolicyExpiry && app.DeletionTimestamp.IsZero() &&
		(a.At == nil || r.now().Sub(a.At.Time) > expiryFresh) {
		return end(cellv1.RunFailed, a.By+" decided too long ago, the app stays; the operator looks again")
	}
	if err := r.Delete(ctx, app, client.Preconditions{UID: &app.UID}); client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// deleteData ends a removal: with DeleteData, the namespace the removed app
// left behind goes too (volumes, database, secrets).
func (r *ChangeReconciler) deleteData(ctx context.Context, cr *cellv1.ChangeRequest, set setFunc, end endFunc) (ctrl.Result, error) {
	if !cr.Spec.DeleteData {
		return end(cellv1.RunSucceeded, "app removed; its data stays in the cell")
	}
	var ns corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: Namespace(cr.Spec.App)}, &ns); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		// The bucket lives in the object storage, not in the namespace.
		done, err := dropBuckets(ctx, apiReader(r.Reader, r), orGarage(r.Buckets), Namespace(cr.Spec.App))
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			return set(cellv1.RunRunning, "deleting the objects of the app's bucket", time.Second)
		}
		return end(cellv1.RunSucceeded, "app and its data removed; its backups stay")
	}
	if !ns.DeletionTimestamp.IsZero() {
		return set(cellv1.RunRunning, "deleting the app's data", 5*time.Second)
	}
	// A personal app leaves only once its own namespace is gone (E-189):
	// one here holds what another app left.
	var prev cellv1.AppSpec
	if cr.Status.PreviousSpec != nil {
		if err := json.Unmarshal(cr.Status.PreviousSpec.Raw, &prev); err != nil {
			return end(cellv1.RunFailed, "app removed, but its spec does not read: "+err.Error())
		}
	}
	if prev.Owner != "" {
		return end(cellv1.RunSucceeded, "personal app and its data removed; namespace "+ns.Name+" holds another app's data and stays")
	}
	if ns.Labels[cellv1.LabelRetained] != "true" {
		return end(cellv1.RunFailed, "app removed, but namespace "+ns.Name+" is not marked as retained data; it was kept")
	}
	// A reinstall by any path adopts the namespace by applying it without
	// the retained label, which changes its resourceVersion: the delete
	// then conflicts and the next pass finds the app back and keeps the data.
	if err := r.Delete(ctx, &ns, client.Preconditions{UID: &ns.UID, ResourceVersion: &ns.ResourceVersion}); client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	return set(cellv1.RunRunning, "deleting the app's data", 5*time.Second)
}

// restore brings back a backup's data under the change's hold, after the
// change's own backup of the current state. A restore that fails while
// replacing data is rolled back onto that backup, once (E-185).
func (r *ChangeReconciler) restore(ctx context.Context, cr *cellv1.ChangeRequest, app *cellv1.App, removing bool, set setFunc, end endFunc) (ctrl.Result, error) {
	if cr.Status.Restore == "" {
		cr.Status.Restore = cr.Name + "-restore"
		return set(cellv1.RunRunning, "restoring backup "+cr.Spec.Backup, time.Second)
	}
	// While rolling back, the message keeps why; the change ends Failed.
	rollback := cr.Status.Restore == cr.Name+"-rollback"
	backup, done, restored := cr.Spec.Backup, cellv1.RunSucceeded, "backup "+cr.Spec.Backup+" restored"
	if rollback {
		backup, done, restored = cr.Status.Backup, cellv1.RunFailed, cr.Status.Message+"; backup "+cr.Status.Backup+" restored"
	}
	rs := &cellv1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: cr.Status.Restore, Labels: runLabels(map[string]string{cellv1.LabelApp: app.Name}, labelChange, cr.Name)},
		Spec:       cellv1.RestoreSpec{App: app.Name, Backup: backup, Change: cr.Name},
	}
	if ok, err := ensureChild(ctx, r, rs, string(cr.UID)); err != nil || !ok {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}
	switch rs.Status.Phase {
	case cellv1.RunCompleted:
	case cellv1.RunFailed:
		if rollback {
			return end(cellv1.RunFailed, cr.Status.Message+"; rollback failed: "+rs.Status.Message)
		}
		if (rs.Status.Step == stepVolumes || rs.Status.Step == stepDatabase) && cr.Status.Backup != "none" {
			cr.Status.Restore = cr.Name + "-rollback"
			return set(cellv1.RunRunning, fmt.Sprintf("restore failed at step %s (%s), rolling back to backup %s", rs.Status.Step, rs.Status.Message, cr.Status.Backup), time.Second)
		}
		return end(cellv1.RunFailed, "restore failed: "+rs.Status.Message)
	default:
		if rollback {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return set(cellv1.RunRunning, "restoring backup "+cr.Spec.Backup, 5*time.Second)
	}
	if removing {
		return end(cellv1.RunFailed, restored+", but app "+app.Name+" was removed")
	}
	if appReadyAt(app, app.Generation) {
		return end(done, restored+", app healthy")
	}
	timeout := healthDeadline(app, app.Generation)
	if rs.Status.CompletedAt != nil && r.now().Sub(rs.Status.CompletedAt.Time) > timeout {
		reason := "no condition"
		if c := apimeta.FindStatusCondition(app.Status.Conditions, condReady); c != nil {
			reason = c.Message
		}
		return end(cellv1.RunFailed, fmt.Sprintf("%s, but the app is not healthy after %s (%s); backup %s holds the state before the restore", restored, timeout, reason, cr.Status.Backup))
	}
	if rollback {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	return set(cellv1.RunRunning, "backup restored, waiting for the health check", 5*time.Second)
}

// restartedAt is the pod template annotation `kubectl rollout restart`
// sets: a new value makes Deployments and StatefulSets roll out new pods.
// Neither the operator nor a chart applies it, so it stays.
const restartedAt = "kubectl.kubernetes.io/restartedAt"

// restartFieldManager owns the annotation a restart sets.
const restartFieldManager = "cell-restart"

// restart rolls out new pods of every workload in the app's namespace, then
// waits until they all run the new template and the app is healthy. Spec
// and data stay as they are, so there is neither backup nor rollback.
func (r *ChangeReconciler) restart(ctx context.Context, cr *cellv1.ChangeRequest, app *cellv1.App, set setFunc, end endFunc) (ctrl.Result, error) {
	if cr.Status.AppliedAt == nil {
		cr.Status.Backup, cr.Status.AppliedAt = "none", ptr(metav1.NewTime(r.now()))
		return ctrl.Result{RequeueAfter: time.Second}, r.Status().Update(ctx, cr)
	}
	// A restart that failed a check changed neither spec nor data, so the
	// app is not marked as needing attention for it: the agent is asked
	// here, unless the task that proposed it follows it (E-109). The task
	// opens before the status that ends the change is written, so its
	// cause names no measured value or health message: a pass that retries
	// opens no second task.
	verify := func() (ctrl.Result, error) {
		return r.verify(ctx, cr, app, app.Generation, "app restarted and healthy", func(why string) (ctrl.Result, error) {
			if cr.Spec.Task == "" {
				var err error
				if i := slices.IndexFunc(cr.Status.Checks, func(res cellv1.CheckResult) bool { return res.State == checkFailed }); i >= 0 {
					err = r.diagnoseCheck(ctx, cr, i)
				} else {
					err = openDiagnose(ctx, r, app.Name, "change "+cr.Name+": unhealthy again while checked", why+"\n\nThe change: "+cr.Spec.Reason, "")
				}
				if err != nil {
					return ctrl.Result{}, err
				}
			}
			return end(cellv1.RunFailed, why+"; spec and data are unchanged, nothing to roll back")
		}, set, end)
	}
	if cr.Status.CheckedFrom != nil {
		return verify()
	}
	// The recorded time and the change's name mark the restart: a pass after
	// an operator restart patches nothing twice and finds its own rollout,
	// and two restarts in the same second still differ.
	stamp := cr.Status.AppliedAt.UTC().Format(time.RFC3339) + " " + cr.Name
	ns := Namespace(app.Name)
	// Past the cache: a workload read before the patch must not count as
	// rolled out.
	rd := apiReader(r.Reader, r)
	var deploys appsv1.DeploymentList
	if err := rd.List(ctx, &deploys, client.InNamespace(ns)); err != nil {
		return ctrl.Result{}, err
	}
	var sets appsv1.StatefulSetList
	if err := rd.List(ctx, &sets, client.InNamespace(ns)); err != nil {
		return ctrl.Result{}, err
	}
	if len(deploys.Items)+len(sets.Items) == 0 {
		return end(cellv1.RunFailed, "app "+app.Name+" has no workloads to restart")
	}
	patch := client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"spec":{"template":{"metadata":{"annotations":{%q:%q}}}}}`, restartedAt, stamp))
	done := true
	bump := func(obj client.Object, template map[string]string, rolledOut bool) error {
		if template[restartedAt] != stamp {
			done = false
			return client.IgnoreNotFound(r.Patch(ctx, obj, patch, client.FieldOwner(restartFieldManager)))
		}
		done = done && rolledOut
		return nil
	}
	for i := range deploys.Items {
		d := &deploys.Items[i]
		// The cache keeps its data only in memory (queued jobs, sessions):
		// a restart that applied itself leaves it running (E-205).
		if d.Name == cacheName && cr.Spec.Approval.By == cellv1.PolicyAutonomy {
			continue
		}
		want, st := replicas(d.Spec.Replicas), d.Status
		if err := bump(d, d.Spec.Template.Annotations, st.ObservedGeneration >= d.Generation &&
			st.Replicas == want && st.UpdatedReplicas == want && st.AvailableReplicas == want); err != nil {
			return ctrl.Result{}, err
		}
	}
	for i := range sets.Items {
		s := &sets.Items[i]
		want, st := replicas(s.Spec.Replicas), s.Status
		if err := bump(s, s.Spec.Template.Annotations, st.ObservedGeneration >= s.Generation &&
			st.UpdatedReplicas == want && st.ReadyReplicas == want && st.CurrentRevision == st.UpdateRevision); err != nil {
			return ctrl.Result{}, err
		}
	}
	// A Ready condition from before the rollout says nothing about the new
	// pods: the app has to pass a health check that started after it.
	if done && cr.Status.RolledOutAt == nil {
		cr.Status.RolledOutAt = ptr(metav1.NewTime(r.now()))
		return ctrl.Result{RequeueAfter: time.Second}, r.Status().Update(ctx, cr)
	}
	if done && app.Status.RestartChecked == string(cr.UID) && appReadyAt(app, app.Generation) {
		return verify()
	}
	timeout := time.Duration(app.Spec.Health.TimeoutSeconds) * time.Second
	if timeout == 0 {
		timeout = 300 * time.Second
	}
	if r.now().Sub(cr.Status.AppliedAt.Time) < timeout {
		return set(cellv1.RunRunning, "waiting for the new pods and the health check", 5*time.Second)
	}
	reason := "new pods not ready"
	if done {
		reason = "no health check passed after the rollout"
		if c := apimeta.FindStatusCondition(app.Status.Conditions, condReady); c != nil && c.Status == metav1.ConditionFalse {
			reason = c.Message
		}
	}
	return end(cellv1.RunFailed, fmt.Sprintf("unhealthy %s after the restart (%s); spec and data are unchanged, nothing to roll back", timeout, reason))
}

// byPolicy says why a change decided by rule must not run, or "" (E-190,
// E-192, E-205). Admission lets only the API and the operator record one;
// this checks the app it is about. A personal decision runs only on a
// personal app, and a person's only on their own; an expiry only removes
// one; an agent's change only if it applies itself, and on a personal app,
// which has no backups, only a restart.
// installed is app, or nil while it is not installed.
func installed(app *cellv1.App, gone bool) *cellv1.App {
	if gone {
		return nil
	}
	return app
}

func byPolicy(cr *cellv1.ChangeRequest, gone bool, app *cellv1.App, now time.Time) string {
	by := cr.Spec.Approval.By
	if by == cellv1.PolicyAutonomy {
		switch {
		case cr.Spec.Requester.Kind != "Agent" || cr.Labels[cellv1.LabelDeploy] != "" || !cr.Spec.AppliesItselfOn(installed(app, gone)):
			return "decided by " + by + ", but the change does not apply itself: a person decides"
		case !gone && app.Spec.Owner != "" && cr.Spec.Action != actionRestart:
			return "decided by " + by + ", but app " + cr.Spec.App + " is personal and has no backups: a person decides"
		case !gone && cr.Spec.Action != actionInstall && app.NeedsPerson(cr.Spec.Patch):
			return "decided by " + by + ", but app " + cr.Spec.App + " may then be where no rollback brings it back (an unpinned latest tag, a chart, a templated repository, a new version on its data), its configuration reads the version or it changes a setting it does not name safe: a person decides"
		}
		return ""
	}
	if by != cellv1.PolicyPersonal && by != cellv1.PolicyExpiry {
		return ""
	}
	owner := ""
	switch {
	case cr.Spec.Action == actionInstall:
		// The install's own app exists while it runs: it holds the app.
		if !gone && app.Annotations[lockKey] != "ChangeRequest/"+cr.Name {
			return "app " + cr.Spec.App + " exists already"
		}
		var spec cellv1.AppSpec
		if cr.Spec.Patch != nil && json.Unmarshal(cr.Spec.Patch.Raw, &spec) == nil {
			owner = spec.Owner
		}
	case !gone:
		owner = app.Spec.Owner
	}
	switch {
	case owner == "":
		return "decided by " + by + ", but app " + cr.Spec.App + " is not personal: an admin decides"
	case by == cellv1.PolicyExpiry && cr.Spec.Action != actionRemove:
		return by + " only removes an app"
	case !gone && cr.Spec.Approval.AppUID != string(app.UID) && (by == cellv1.PolicyExpiry || cr.Spec.Approval.AppUID != ""):
		// A deploy run again names the app it updates (E-195).
		return "app " + cr.Spec.App + " was installed again after " + by + " decided"
	case by == cellv1.PolicyExpiry && (cr.Spec.Approval.At == nil || now.Sub(cr.Spec.Approval.At.Time) > expiryFresh):
		// Its owner may have opened it since: the next pass looks again.
		return by + " decided too long ago; the operator looks again"
	case cr.Spec.Requester.Kind == "Human" && cr.Spec.Requester.Name != owner:
		return "app " + cr.Spec.App + " belongs to " + owner + ", not to " + cr.Spec.Requester.Name + ": an admin decides"
	}
	return ""
}

// pinned says why change cr, made for another state of app, may not run on
// it; "" when it may.
func pinned(cr *cellv1.ChangeRequest, app *cellv1.App) string {
	if g := cr.Annotations[cellv1.AnnotationAppGeneration]; g != "" && g != strconv.FormatInt(app.Generation, 10) {
		return "app " + app.Name + " changed after this change was made for it: make it again"
	}
	if u := cr.Annotations[cellv1.AnnotationAppUID]; u != "" && u != string(app.UID) {
		return "app " + app.Name + " is not the one this change was made for: make it again"
	}
	return ""
}
