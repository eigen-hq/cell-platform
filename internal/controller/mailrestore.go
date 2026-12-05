package controller

import (
	"context"
	"slices"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// mailHealthWait is how long the mail server has to become ready on the
// restored store before the change rolls back: it starts closed to mail
// apps until the API revoked the passwords again, and its liveness probe
// opens it minutes later (E-215).
const mailHealthWait = 15 * time.Minute

// restoreMail brings the cell's own mail server back to a copy of its
// store (E-276), as a change of "app" cell.MailBackupKey: stop the server,
// fetch the copy with restic, keep the store as db-pre beside it, let
// Stalwart restore the copy, and start the server again. The restore notes
// in Secret cell.MailRevoke that the API must revoke again the mail
// passwords the copy brings back of people who are not active; the server
// starts closed to mail apps until it did. A server that does not become
// ready gets db-pre back. Status.AppliedAt is when the store was restored,
// Status.Restore the rollback Job once one is needed.
func (r *ChangeReconciler) restoreMail(ctx context.Context, cr *cellv1.ChangeRequest, set setFunc, end endFunc) (ctrl.Result, error) {
	copyName := cr.Spec.Backup
	if cr.Status.Phase != cellv1.RunRunning {
		switch {
		case cr.Spec.Approval.Decision == "Rejected":
			return end(cellv1.RunRejected, "rejected by "+cr.Spec.Approval.By)
		case cr.Spec.Approval.Required && cr.Spec.Approval.Decision != "Approved":
			return set(cellv1.RunWaitingForApproval, "waiting for approval", 0)
		case cr.Spec.Action != actionRestore:
			return end(cellv1.RunFailed, "the mail server takes only a restore")
		}
		if _, ok := cell.MailCopyTime(copyName); !ok {
			return end(cellv1.RunFailed, copyName+" is no copy of the mail server")
		}
		var changes cellv1.ChangeRequestList
		if err := r.List(ctx, &changes); err != nil {
			return ctrl.Result{}, err
		}
		for _, o := range changes.Items {
			if o.Spec.App == cr.Spec.App && o.Name != cr.Name && o.Status.Phase == cellv1.RunRunning {
				return set(cellv1.RunPending, "waiting for "+o.Name, 10*time.Second)
			}
		}
		if why, err := acquireGateway(ctx, r, apiReader(r.Reader, r), "change/"+cr.Name); err != nil || why != "" {
			if err != nil {
				return ctrl.Result{}, err
			}
			return set(cellv1.RunPending, why, 5*time.Second)
		}
		cr.Status.StartedAt = ptr(metav1.NewTime(r.now()))
		return set(cellv1.RunRunning, "stopping the mail server", time.Second)
	}

	var server appsv1.Deployment
	if err := r.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.OwnMailApp}, &server); err != nil {
		if apierrors.IsNotFound(err) {
			return end(cellv1.RunFailed, "the cell has no own mail server")
		}
		return ctrl.Result{}, err
	}
	// stopped stops the server and tells whether its pods are gone.
	stopped := func() (bool, error) {
		if err := r.scaleMail(ctx, &server, 0); err != nil {
			return false, err
		}
		var pods corev1.PodList
		if err := r.List(ctx, &pods, client.InNamespace(cell.SystemNamespace), client.MatchingLabels{"app.kubernetes.io/name": cell.OwnMailApp}); err != nil {
			return false, err
		}
		// An evicted or ended pod lingers without its server.
		return !slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool {
			return p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed
		}), nil
	}
	// ran is a Job's result once it ended (done, worked, its message); a
	// missing one is created unless only read.
	ran := func(job *batchv1.Job, read bool) (bool, bool, string, error) {
		err := r.Get(ctx, client.ObjectKeyFromObject(job), job)
		if apierrors.IsNotFound(err) && !read {
			return false, false, "", r.Create(ctx, job)
		}
		if err != nil {
			return false, false, "", err
		}
		done, msg, err := jobResult(ctx, r, job)
		if done && err != nil {
			return true, false, msg, nil
		}
		return done, done, msg, err
	}
	restore := mailStoreJob(&server, cr.Name, mailRestoreScript, r.ResticImage, copyName)

	if cr.Status.Restore != "" {
		// The rollback: the store from before the restore comes back.
		if ok, err := stopped(); err != nil || !ok {
			if err != nil {
				return ctrl.Result{}, err
			}
			return set(cellv1.RunRunning, "stopping the mail server to roll back", 5*time.Second)
		}
		done, worked, msg, err := ran(mailStoreJob(&server, cr.Status.Restore, mailRollbackScript, "", ""), false)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			return set(cellv1.RunRunning, "putting the store from before the restore back", 10*time.Second)
		}
		if err := r.scaleMail(ctx, &server, 1); err != nil {
			return ctrl.Result{}, err
		}
		switch {
		case !worked:
			return end(cellv1.RunFailed, "rolling back failed, the mail server starts on what its volume holds: "+msg)
		case cr.Status.AppliedAt == nil:
			_, _, why, _ := ran(restore, true)
			return end(cellv1.RunFailed, "restoring "+copyName+" failed, the mail server runs on its store as before: "+why)
		}
		return end(cellv1.RunRolledBack, "the mail server did not become ready on "+copyName+" within "+mailHealthWait.String()+"; it runs on its store from before the restore")
	}

	if cr.Status.AppliedAt == nil {
		if ok, err := stopped(); err != nil || !ok {
			if err != nil {
				return ctrl.Result{}, err
			}
			return set(cellv1.RunRunning, "stopping the mail server", 5*time.Second)
		}
		// Before the server starts on the copy: it starts closed to mail
		// apps until the API revoked what the copy brings back.
		if err := noteMailCheck(ctx, r, cr.Name); err != nil {
			return ctrl.Result{}, err
		}
		done, worked, _, err := ran(restore, false)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			return set(cellv1.RunRunning, "restoring "+copyName, 10*time.Second)
		}
		if !worked {
			// The script put the store back unless it was stopped halfway.
			cr.Status.Restore = cr.Name + "-rollback"
			return ctrl.Result{RequeueAfter: time.Second}, r.Status().Update(ctx, cr)
		}
		if err := r.scaleMail(ctx, &server, 1); err != nil {
			return ctrl.Result{}, err
		}
		cr.Status.AppliedAt = ptr(metav1.NewTime(r.now()))
		cr.Status.Message = "starting the mail server on " + copyName
		return ctrl.Result{RequeueAfter: 10 * time.Second}, r.Status().Update(ctx, cr)
	}

	// The health check: the server is ready on the restored store.
	if server.Status.ObservedGeneration >= server.Generation && server.Status.ReadyReplicas > 0 {
		// db-pre and the fetched copy go in the background; a Job that
		// fails leaves them for the next restore, which removes them first.
		cleanup := mailStoreJob(&server, cr.Name+"-cleanup", mailCleanupScript, "", "")
		if err := r.Create(ctx, cleanup); client.IgnoreAlreadyExists(err) != nil {
			return ctrl.Result{}, err
		}
		return end(cellv1.RunSucceeded, "the mail server runs on "+copyName+"; it opens to mail apps once the platform revoked again the mail passwords of people who are not active")
	}
	if r.now().Sub(cr.Status.AppliedAt.Time) < mailHealthWait {
		return set(cellv1.RunRunning, "waiting for the mail server to become ready on "+copyName, 10*time.Second)
	}
	cr.Status.Restore = cr.Name + "-rollback"
	return ctrl.Result{RequeueAfter: time.Second}, r.Status().Update(ctx, cr)
}

// scaleMail sets the mail server's replicas.
func (r *ChangeReconciler) scaleMail(ctx context.Context, server *appsv1.Deployment, n int32) error {
	if server.Spec.Replicas != nil && *server.Spec.Replicas == n {
		return nil
	}
	patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":`+strconv.Itoa(int(n))+`}}`))
	return r.Patch(ctx, server, patch)
}

// noteMailCheck sets key cell.MailRevokeCheck of Secret cell.MailRevoke, a
// patch of that key alone: the API writes the names beside it.
func noteMailCheck(ctx context.Context, c client.Client, change string) error {
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailRevoke}}
	err := c.Get(ctx, client.ObjectKeyFromObject(sec), sec)
	if apierrors.IsNotFound(err) {
		sec.Type, sec.Data = corev1.SecretTypeOpaque, map[string][]byte{cell.MailRevokeCheck: []byte(change)}
		return c.Create(ctx, sec)
	}
	if err != nil || sec.Data[cell.MailRevokeCheck] != nil {
		return err
	}
	base := sec.DeepCopy()
	if sec.Data == nil {
		sec.Data = map[string][]byte{}
	}
	sec.Data[cell.MailRevokeCheck] = []byte(change)
	return c.Patch(ctx, sec, client.MergeFrom(base))
}

// mailRestoreScript restores the copy restic fetched to restore/ while the
// server is stopped, with the store kept as db-pre: a restore that fails
// puts it back. db-pre exists only once the store's copy is whole, as the
// rollback puts back whatever db-pre holds. Its message is why it failed.
//
// ponytail: db-pre doubles the store's room while the restore runs; a
// volume snapshot once stores outgrow their volume.
const mailRestoreScript = `set -eu
cd /var/lib/stalwart
from="restore/$COPY"
[ -d "$from" ] || { echo "the snapshot holds no $COPY" > /dev/termination-log; exit 1; }
need=$(du -sk db | cut -f1)
free=$(df -Pk . | tail -n 1 | tr -s ' ' | cut -d' ' -f4)
[ "$free" -gt "$need" ] || { echo "nothing changed: the store needs $need KiB beside it while it is restored, the volume has $free KiB free" > /dev/termination-log; exit 1; }
cp -a db db-pre.part
mv db-pre.part db-pre
if ! /usr/local/bin/stalwart --config /etc/stalwart/config.json --restore-backup "$from" --force > /tmp/restore.log 2>&1; then
  rm -rf db && mv db-pre db
  { echo "Stalwart could not restore $COPY, the store is as before:"; tail -c 900 /tmp/restore.log; } > /dev/termination-log
  exit 1
fi`

// mailFetchScript fetches the copy from the backup target to restore/ of
// the server's volume. It runs first, so it also clears what an earlier
// restore left: a db-pre from before it must never be rolled back to.
const mailFetchScript = `set -eu
rm -rf /data/restore /data/db-pre /data/db-pre.part
id=$(restic snapshots --host cell-mail --path "/data/backup/$COPY" --latest 1 --json | grep -o '"id":"[0-9a-f]*"' | head -n 1 | cut -d'"' -f4)
[ -n "$id" ] || { echo "the backup target holds no $COPY" > /dev/termination-log; exit 1; }
restic restore "$id:/data/backup/$COPY" --target "/data/restore/$COPY" > /dev/null 2> /tmp/restore.err ||
  { tail -c 1000 /tmp/restore.err > /dev/termination-log; exit 1; }`

// mailRollbackScript puts the store from before the restore back, if it
// is there: a restore that failed may have done so already.
const mailRollbackScript = `set -eu
cd /var/lib/stalwart
if [ -d db-pre ]; then rm -rf db && mv db-pre db; fi
rm -rf restore db-pre.part`

const mailCleanupScript = `rm -rf /var/lib/stalwart/db-pre /var/lib/stalwart/db-pre.part /var/lib/stalwart/restore`

// mailStoreJob runs script in the mail server's own container (its image,
// user, capability and mounts), on its volume. With a restic image, an init
// container first fetches copy from the backup target. A Job that runs
// while the server runs goes to its pod; one while it is stopped to where
// it runs.
func mailStoreJob(server *appsv1.Deployment, name, script, restic, copyName string) *batchv1.Job {
	tpl := server.Spec.Template.Spec
	var c corev1.Container
	for _, x := range tpl.Containers {
		if x.Name == "stalwart" || c.Name == "" {
			c = x
		}
	}
	c.Name, c.Command, c.Args = "store", []string{"sh", "-c", script}, nil
	c.Ports, c.ReadinessProbe, c.LivenessProbe, c.StartupProbe = nil, nil, nil, nil
	c.Env = append(slices.Clone(c.Env), corev1.EnvVar{Name: "COPY", Value: copyName})
	c.TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
	labels := map[string]string{"app.kubernetes.io/name": "mail-store-job"}
	pod := corev1.PodSpec{
		RestartPolicy:                corev1.RestartPolicyNever,
		AutomountServiceAccountToken: ptr(false),
		NodeSelector:                 tpl.NodeSelector,
		Tolerations:                  tpl.Tolerations,
		SecurityContext:              tpl.SecurityContext,
		Containers:                   []corev1.Container{c},
		Volumes:                      append(slices.Clone(tpl.Volumes), corev1.Volume{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}),
	}
	if script == mailCleanupScript {
		// The server's volume is attached where the server runs.
		pod.Affinity = &corev1.Affinity{PodAffinity: &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": cell.OwnMailApp}},
			TopologyKey:   "kubernetes.io/hostname",
		}}}}
	}
	if restic != "" {
		secret := func(key string) corev1.EnvVar {
			return corev1.EnvVar{Name: key, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: mailBackupSecret}, Key: key}}}
		}
		data := "data"
		for _, m := range c.VolumeMounts {
			if m.MountPath == "/var/lib/stalwart" {
				data = m.Name
			}
		}
		pod.InitContainers = []corev1.Container{{
			Name:    "fetch",
			Image:   restic,
			Command: []string{"sh", "-c", mailFetchScript},
			Env: []corev1.EnvVar{
				{Name: "COPY", Value: copyName},
				{Name: "RESTIC_REPOSITORY", Value: resticRepository},
				{Name: "RESTIC_CACHE_DIR", Value: "/tmp/cache"},
				{Name: "HOME", Value: "/tmp"},
				secret("RESTIC_PASSWORD"), secret("AWS_ACCESS_KEY_ID"), secret("AWS_SECRET_ACCESS_KEY"), secret("AWS_DEFAULT_REGION"),
			},
			VolumeMounts: []corev1.VolumeMount{{Name: data, MountPath: "/data"}, {Name: "tmp", MountPath: "/tmp"}},
			SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr(false),
				Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		}}
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cell.SystemNamespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(int32(0)),
			TTLSecondsAfterFinished: ptr(int32(3 * 24 * 3600)),
			// The server is down meanwhile: a Job that cannot start or
			// fetch ends, and the store goes back.
			ActiveDeadlineSeconds: ptr(int64(2 * 3600)),
			Template:              corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: pod},
		},
	}
}
