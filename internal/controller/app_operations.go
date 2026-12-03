package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// Labels linking objects to the run that created them: Backups and
// Restores of a ChangeRequest, Jobs of a Backup or Restore.
var (
	labelChange  = cellv1.GroupVersion.Group + "/change"
	labelBackup  = cellv1.GroupVersion.Group + "/backup"
	labelRestore = cellv1.GroupVersion.Group + "/restore"
)

// Operations (changes, restores and backups) on one app run one at a time. The app
// carries the running operation in an annotation, written with optimistic
// locking, so taking it is atomic across controllers and restarts.
var lockKey = cellv1.GroupVersion.Group + "/operation"

// acquireApp makes holder ("ChangeRequest/<name>", "Restore/<name>" or
// "Backup/<name>") the app's running operation. If another operation holds
// the app, it returns false and names it. A holder that finished or no longer exists is taken
// over. A conflict (someone else wrote first) also returns false.
func acquireApp(ctx context.Context, c client.Client, app *cellv1.App, holder string) (bool, string, error) {
	current := app.Annotations[lockKey]
	if current == holder {
		return true, holder, nil
	}
	if current != "" {
		active, err := operationActive(ctx, c, current)
		if err != nil || active {
			return false, current, err
		}
	}
	return setLock(ctx, c, app, holder)
}

// releaseApp gives the app free if holder holds it.
func releaseApp(ctx context.Context, c client.Client, appName, holder string) error {
	var app cellv1.App
	if err := c.Get(ctx, client.ObjectKey{Name: appName}, &app); err != nil {
		return client.IgnoreNotFound(err)
	}
	if app.Annotations[lockKey] != holder {
		return nil
	}
	ok, _, err := setLock(ctx, c, &app, "")
	if err == nil && !ok {
		return fmt.Errorf("app %s changed while releasing it, retrying", appName)
	}
	return err
}

func setLock(ctx context.Context, c client.Client, app *cellv1.App, holder string) (bool, string, error) {
	base := app.DeepCopy()
	if app.Annotations == nil {
		app.Annotations = map[string]string{}
	}
	if holder == "" {
		delete(app.Annotations, lockKey)
	} else {
		app.Annotations[lockKey] = holder
	}
	err := c.Patch(ctx, app, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsConflict(err) {
		return false, "a concurrent write", nil
	}
	return err == nil, holder, err
}

func operationActive(ctx context.Context, c client.Client, holder string) (bool, error) {
	kind, name, _ := strings.Cut(holder, "/")
	var obj client.Object
	var phase func() cellv1.RunPhase
	switch kind {
	case "ChangeRequest":
		cr := &cellv1.ChangeRequest{}
		obj, phase = cr, func() cellv1.RunPhase { return cr.Status.Phase }
	case "Restore":
		rs := &cellv1.Restore{}
		obj, phase = rs, func() cellv1.RunPhase { return rs.Status.Phase }
	case "Backup":
		b := &cellv1.Backup{}
		obj, phase = b, func() cellv1.RunPhase { return b.Status.Phase }
	default:
		return false, nil
	}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return !finished(phase()), nil
}

// runLabels returns labels with key set to the run's name. Names longer
// than a label value allows are left out; those runs rely on requeues.
func runLabels(labels map[string]string, key, run string) map[string]string {
	out := map[string]string{}
	for k, v := range labels {
		out[k] = v
	}
	if len(run) <= 63 {
		out[key] = run
	}
	return out
}

// byRunLabel maps an object to the cluster-scoped run named in a label.
func byRunLabel(label string) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		if name := o.GetLabels()[label]; name != "" {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
		}
		return nil
	})
}

// activity is what Restores and ChangeRequests currently do to an app.
type activity struct {
	phase     cellv1.Phase // set while a change or restore runs
	paused    bool         // a restore owns the app's workloads and data
	pausedBy  string       // the running restore, if any
	restoring bool         // a restore waits for the app to be configured again
	reason    string       // why the app is paused
	// The change whose restore broke the app's data: its task follows it,
	// or it has not ended yet (E-109); else the change warns IT itself.
	brokenFollowed bool
	brokenWarned   string
	failedChange   string // set if the newest finished change failed
	followed       bool   // the task that proposed that change follows it (E-109)
	failedWarned   string // the change warns IT of that failure itself
	restarted      string // UID of the running restart whose new pods rolled out
	// The newest change that ran, if it failed and warns IT itself (E-109),
	// also a restart: health that failed already when it ended is its.
	failedTask *cellv1.ChangeRequest
}

func finished(p cellv1.RunPhase) bool {
	switch p {
	case cellv1.RunCompleted, cellv1.RunFailed, cellv1.RunSucceeded, cellv1.RunRolledBack, cellv1.RunRejected:
		return true
	}
	return false
}

func (r *AppReconciler) activity(ctx context.Context, app *cellv1.App) (activity, error) {
	var a activity
	var changes cellv1.ChangeRequestList
	if err := r.List(ctx, &changes); err != nil {
		return a, err
	}
	// Restores asked for by a change are rollbacks, unless the change's
	// action is to restore.
	restoreChange := map[string]bool{}
	for _, cr := range changes.Items {
		restoreChange[cr.Name] = cr.Spec.Action == "restore"
	}
	var restores cellv1.RestoreList
	if err := r.List(ctx, &restores); err != nil {
		return a, err
	}
	for i := range restores.Items {
		rs := &restores.Items[i]
		// Only a started restore holds the app; a new or waiting one does not.
		if rs.Spec.App != app.Name || rs.CreationTimestamp.Before(&app.CreationTimestamp) || rs.Status.Phase != cellv1.RunRunning {
			continue
		}
		a.phase = cellv1.PhaseRestoring
		if rs.Spec.Change != "" && !restoreChange[rs.Spec.Change] {
			a.phase = cellv1.PhaseRollingBack
		}
		// Once the data is back, the app is configured for its current spec
		// again before the restore lets its workloads run.
		// A move that leaves a failed restore's hold hands nothing back:
		// that hold keeps the app stopped.
		if rs.Status.Step == stepStart {
			a.restoring = rs.Spec.Machine == "" || heldAfter(restores.Items, rs, app, r.now()) == nil
			continue
		}
		a.paused, a.reason, a.pausedBy = true, "restore "+rs.Name+" is replacing the app's data", rs.Name
	}
	var holding []string
	var brokenBy *cellv1.Restore
	for _, rs := range brokenRestores(restores.Items, app) {
		holding, brokenBy = append(holding, rs.Name), rs
	}
	if rs := brokenBy; !a.paused && !a.restoring && rs != nil {
		a.paused, a.phase = true, cellv1.PhaseNeedsAttention
		deleted := holding[0] + " is"
		if len(holding) > 1 {
			deleted = strings.Join(holding[:len(holding)-1], ", ") + " and " + holding[len(holding)-1] + " are"
		}
		a.reason = fmt.Sprintf("restore %s failed while replacing data (%s); the app stays stopped until a restore succeeds or %s deleted",
			rs.Name, rs.Status.Message, deleted)
		for i := range changes.Items {
			cr := &changes.Items[i]
			if rs.Spec.Change == "" || cr.Name != rs.Spec.Change {
				continue
			}
			// A change that has not ended still handles its restore: it
			// rolls back (E-185) or ends, and is asked about then.
			a.brokenFollowed = cr.Status.FinishedAt == nil
			if cr.Spec.Task != "" {
				a.brokenFollowed = a.brokenFollowed || followed(cr)
				a.brokenWarned = warnedFor(cr)
			}
		}
	}
	var latest, newest *cellv1.ChangeRequest
	for i := range changes.Items {
		cr := &changes.Items[i]
		// Changes to an earlier installation of the same name are history.
		// A change that started on this one is its own, also the install
		// that created it.
		mine := cr.Status.AppUID == string(app.UID) || (cr.Status.AppUID == "" && !cr.CreationTimestamp.Before(&app.CreationTimestamp))
		if cr.Spec.App != app.Name || !mine {
			continue
		}
		if cr.Status.Phase != cellv1.RunRejected && finished(cr.Status.Phase) && cr.Status.FinishedAt != nil &&
			(newest == nil || cr.Status.FinishedAt.After(newest.Status.FinishedAt.Time)) {
			newest = cr
		}
		switch {
		case cr.Status.Phase == cellv1.RunRunning && a.phase == "":
			if cr.Spec.Action == "restart" && cr.Status.RolledOutAt != nil {
				a.restarted = string(cr.UID)
			}
			switch {
			case cr.Spec.Action == "restore":
				a.phase = cellv1.PhaseRestoring
			case cr.Spec.Action == actionInstall:
				a.phase = cellv1.PhaseInstalling
			case cr.Status.Restore != "":
				a.phase = cellv1.PhaseRollingBack
			default:
				a.phase = cellv1.PhaseUpdating
			}
		// Changes that touched the app: applied a spec or restored data.
		case finished(cr.Status.Phase) && cr.Status.FinishedAt != nil && (cr.Status.AppliedGeneration > 0 || cr.Status.Restore != ""):
			if latest == nil || cr.Status.FinishedAt.After(latest.Status.FinishedAt.Time) {
				latest = cr
			}
		}
	}
	if latest != nil && latest.Status.Phase != cellv1.RunSucceeded {
		a.failedChange = fmt.Sprintf("change %s: %s (%s)", latest.Name, latest.Status.Phase, latest.Status.Message)
		a.followed = followed(latest)
		a.failedWarned = warnedFor(latest)
	}
	if newest != nil && newest.Status.Phase != cellv1.RunSucceeded && (warnsItself(newest) || followed(newest)) {
		a.failedTask = newest
	}
	return a, nil
}

// ForgetLogin makes the next reconcile write the app's login client again,
// e.g. after a restore brought credentials from a backup.
func (r *AppReconciler) ForgetLogin(app string) { r.loginSynced.Delete(app) }

func backupInterval(schedule string) time.Duration {
	switch schedule {
	case "hourly":
		return time.Hour
	case "weekly":
		return 7 * 24 * time.Hour
	case "none":
		return 0
	}
	return 24 * time.Hour // daily, the default
}

// scheduleBackup records the newest completed backup, removes backups past
// the app's retention (E-174), and starts a backup when the app is healthy
// and the schedule says one is due (the first one right after installation).
func (r *AppReconciler) scheduleBackup(ctx context.Context, app *cellv1.App, target *backupTarget, healthy bool) error {
	days, err := cell.RetentionDays(ctx, r)
	if err != nil {
		return err
	}
	// Records with a database part follow barman, which keeps the app's
	// retention (appTarget).
	if target != nil {
		days = target.KeepDays
	}
	var backups cellv1.BackupList
	if err := r.List(ctx, &backups); err != nil {
		return err
	}
	// An unfinished restore still reads its source.
	sources, err := restoreSources(ctx, r, app.Name)
	if err != nil {
		return err
	}
	now := r.now()
	retention := time.Duration(days) * 24 * time.Hour
	var newest *cellv1.Backup
	lastDone := cellv1.NewestCompleted(backups.Items, app.Name)
	// barman keeps the base backups of its window and the newest one
	// before it, which starts the window, also one whose volumes failed
	// after it; so does its record. The gap
	// that remains is intended: a shortened retention means the older
	// copies go, their base backups with barman's next retention pass,
	// their snapshots with the app's next backup.
	var anchor *cellv1.Backup
	for i := range backups.Items {
		b := &backups.Items[i]
		// By its start, which comes before barman's end of the base backup:
		// the anchor is never older than barman's.
		if b.Spec.App == app.Name && b.Status.Database != nil && b.Status.Database.BackupID != "" &&
			now.Sub(b.CreationTimestamp.Time) > retention && (anchor == nil || b.CreationTimestamp.After(anchor.CreationTimestamp.Time)) {
			anchor = b
		}
	}
	// A database still archived plain (before E-67) is backed up at once:
	// that backup moves it to an encrypted archive. Only while every backup
	// is a completed plain one, so once: the backup it starts is none.
	plain := false
	for i := range backups.Items {
		b := &backups.Items[i]
		if b.Spec.App != app.Name {
			continue
		}
		// By the clock go failed ones and those with a database part, like
		// their base backups; completed volume backups go with their
		// snapshots (pruneRecords). The newest completed one stays: it may
		// be all the app has while newer ones fail, and so do the sources
		// of unfinished restores.
		if b.Status.CompletedAt != nil && (b.Status.Phase != cellv1.RunCompleted || b.Status.Database != nil) &&
			now.Sub(b.Status.CompletedAt.Time) > retention && b != lastDone && b != anchor && !slices.Contains(sources, b.Name) {
			if err := r.Delete(ctx, b); client.IgnoreNotFound(err) != nil {
				return err
			}
			continue
		}
		inPlain := b.Status.Phase == cellv1.RunCompleted && b.Status.Database != nil &&
			!strings.HasPrefix(b.Status.Database.ServerName, cryptArchive)
		plain = inPlain && (newest == nil || plain)
		if newest == nil || b.CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = b
		}
	}
	if lastDone != nil {
		app.Status.LastBackup = &cellv1.LastBackup{Name: lastDone.Name, At: *lastDone.Status.CompletedAt}
	}
	interval := backupInterval(app.Spec.Backup.Schedule)
	if !healthy || target == nil || !app.HasData() || interval == 0 {
		return nil
	}
	if newest != nil && now.Sub(newest.CreationTimestamp.Time) < interval && !plain {
		return nil
	}
	return createOnce(ctx, r, &cellv1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Name:   app.Name + "-" + now.UTC().Format("20060102-150405"),
			Labels: map[string]string{cellv1.LabelApp: app.Name},
		},
		Spec: cellv1.BackupSpec{App: app.Name, Reason: "scheduled"},
	})
}

// brokenRestores are the app's restores that failed while replacing data
// and that no restore repaired since, oldest first. They leave volumes and
// database in between: the app stays stopped until a restore succeeds or
// someone deletes every failed one since the last that succeeded. A move
// repairs only what its machine took (E-216): it ends the hold of a move
// off that machine, not of a restore that failed halfway.
func brokenRestores(restores []cellv1.Restore, app *cellv1.App) []*cellv1.Restore {
	var broken []*cellv1.Restore
	var lastGood *cellv1.Restore
	moved := map[string]*cellv1.Restore{}
	later := func(a, b *cellv1.Restore) *cellv1.Restore {
		if a == nil || b.Status.CompletedAt.After(a.Status.CompletedAt.Time) {
			return b
		}
		return a
	}
	for i := range restores {
		rs := &restores[i]
		if rs.Spec.App != app.Name || rs.CreationTimestamp.Before(&app.CreationTimestamp) || rs.Status.CompletedAt == nil {
			continue
		}
		// Order by when restores ended, not when they were asked for.
		destructive := rs.Status.Step == stepVolumes || rs.Status.Step == stepDatabase
		switch {
		case rs.Status.Phase == cellv1.RunFailed && destructive:
			broken = append(broken, rs)
		case rs.Status.Phase != cellv1.RunCompleted:
		case rs.Spec.Machine == "":
			lastGood = later(lastGood, rs)
		case len(rs.Status.Lost) > 0 || rs.Status.LostDatabase:
			moved[rs.Spec.Machine] = later(moved[rs.Spec.Machine], rs)
		}
	}
	// Completion times have whole seconds: the name breaks a tie.
	slices.SortFunc(broken, func(x, y *cellv1.Restore) int {
		return cmp.Or(x.Status.CompletedAt.Compare(y.Status.CompletedAt.Time), strings.Compare(x.Name, y.Name))
	})
	var holding []*cellv1.Restore
	for _, rs := range broken {
		good := lastGood
		if m := moved[rs.Spec.Machine]; rs.Spec.Machine != "" && m != nil {
			good = later(good, m)
		}
		if good == nil || !good.Status.CompletedAt.After(rs.Status.CompletedAt.Time) {
			holding = append(holding, rs)
		}
	}
	return holding
}
