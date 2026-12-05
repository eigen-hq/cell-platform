package controller

import (
	"context"
	"regexp"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// archiveName is the name newServerName gives an archive; nothing else is
// ever purged, an empty name least of all: under the bucket it would be
// every archive of the app.
var archiveName = regexp.MustCompile(`^` + cryptArchive + `[0-9]{8}t[0-9]{6}$`)

// pruneArchives records the WAL archive the app's database writes to and
// deletes an earlier one once nothing needs it (E-269): barman prunes only
// the archive in use, so a restore, which starts a fresh one, left the
// earlier one's base backups and WAL in the bucket for good. An earlier
// archive goes when no backup record and no unfinished restore names it,
// and the app's retention has passed since it retired: by then restic
// forgot the snapshots that name it too, other than those it keeps by
// name, whose records stay. While the app is paused (a restore) nothing
// runs; app.Status.Archives is saved by the caller.
func (r *AppReconciler) pruneArchives(ctx context.Context, app *cellv1.App, target *backupTarget, backups []cellv1.Backup) error {
	if target == nil || !app.Postgres() || !app.Backed() || app.Status.PausedBy != "" {
		return nil
	}
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(gvkCluster)
	if err := r.Get(ctx, client.ObjectKey{Namespace: Namespace(app.Name), Name: dbCluster}, cluster); err != nil {
		return client.IgnoreNotFound(err)
	}
	current := serverName(cluster)
	if current == "" {
		return nil
	}
	now := r.now()
	archives := app.Status.Archives
	if n := len(archives); n == 0 || archives[n-1].Name != current {
		app.Status.Archives = append(archives, cellv1.Archive{Name: current, Since: metav1.NewTime(now)})
		return nil
	}
	days, _, err := retention(ctx, r, app)
	if err != nil {
		return err
	}
	var restores cellv1.RestoreList
	if err := r.List(ctx, &restores); err != nil {
		return err
	}
	needed := func(name string) bool {
		for i := range backups {
			if b := &backups[i]; b.Spec.App == app.Name && b.Status.Database != nil && b.Status.Database.ServerName == name {
				return true
			}
		}
		// Any app's: a copy restores its original's archive (E-318).
		for _, rs := range restores.Items {
			if d := rs.Status.Resolved; !finished(rs.Status.Phase) && (d == nil || d.Database != nil && d.Database.ServerName == name) {
				return true
			}
		}
		return false
	}
	keep := []cellv1.Archive{}
	for i, a := range archives {
		retired := i+1 < len(archives)
		if !retired || a.Name == current || !archiveName.MatchString(a.Name) || needed(a.Name) ||
			now.Sub(archives[i+1].Since.Time) < time.Duration(days+1)*24*time.Hour {
			keep = append(keep, a)
			continue
		}
		job := purgeJob(app, r.RcloneImage, a.Name)
		ok, err := ensureChild(ctx, r, job, string(app.UID))
		if err != nil {
			return err
		}
		done := false
		if ok {
			var msg string
			if done, msg, err = jobResult(ctx, r, job); err != nil {
				// A Job that failed is made again once its TTL removed it.
				logf.FromContext(ctx).Error(err, "purging a retired archive", "app", app.Name, "archive", a.Name, "message", msg)
			}
		}
		if !done {
			keep = append(keep, a)
		}
	}
	app.Status.Archives = keep
	return nil
}

// purgeJob deletes a retired archive of the app through the gateway, with
// the app's key for its archives.
func purgeJob(app *cellv1.App, image, archive string) *batchv1.Job {
	secret := func(env, key string) corev1.EnvVar {
		return corev1.EnvVar{Name: env, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: backupSecret}, Key: key}}}
	}
	l := labels(app)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: jobName("purge", archive), Namespace: Namespace(app.Name), Labels: l},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(int32(2)),
			TTLSecondsAfterFinished: ptr(int32(24 * 3600)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: runLabels(l, componentLabel, backupClient)},
				Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{
					Name:    "purge",
					Image:   image,
					Command: []string{"rclone"},
					Args:    []string{"purge", "gateway:postgres/" + archive},
					Env: []corev1.EnvVar{
						{Name: "RCLONE_CONFIG_GATEWAY_TYPE", Value: "s3"},
						{Name: "RCLONE_CONFIG_GATEWAY_PROVIDER", Value: "Other"},
						{Name: "RCLONE_CONFIG_GATEWAY_ENDPOINT", Value: gatewayURL},
						{Name: "RCLONE_CONFIG_GATEWAY_REGION", Value: gatewayRegion},
						{Name: "RCLONE_CONFIG_GATEWAY_FORCE_PATH_STYLE", Value: "true"},
						{Name: "RCLONE_CONFIG_GATEWAY_NO_CHECK_BUCKET", Value: "true"},
						secret("RCLONE_CONFIG_GATEWAY_ACCESS_KEY_ID", "CRYPT_ACCESS_KEY_ID"),
						secret("RCLONE_CONFIG_GATEWAY_SECRET_ACCESS_KEY", "CRYPT_ACCESS_SECRET_KEY"),
					},
					TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				}}},
			},
		},
	}
}
