package controller

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

const (
	// mailBackupKey is the mail server's key at the backup gateway: its
	// copies live at <root>/apps/cell-mail of the target (E-276).
	mailBackupKey = cell.MailBackupKey
	// mailBackupSecret holds what the upload needs: the restic password
	// and the gateway key.
	mailBackupSecret = "mail-backup"
	// mailBackupAt is when the upload starts each day (UTC): an hour after
	// the server writes its copy (internal/stalwart).
	mailBackupAt = 3*time.Hour + 30*time.Minute
)

// MailBackup puts the copy the cell's mail server writes of its store each
// night (Stalwart's own backup, consistent while the server runs) into the
// cell's backup target with restic, an hour later, and keeps there what the
// cell's retention says (E-276). The result is in ConfigMap
// cell.MailBackupStatus, which the health check reads.
type MailBackup struct {
	Client      client.Client
	ResticImage string
	Now         func() time.Time
}

func (m *MailBackup) Start(ctx context.Context) error {
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	for {
		if err := m.Run(ctx); err != nil {
			ctrl.Log.Error(err, "mail backup")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// Run records the result of the upload that ran and starts the next once
// it is due: each day after the server wrote its copy, and an hour after
// one that failed.
func (m *MailBackup) Run(ctx context.Context) error {
	now := time.Now()
	if m.Now != nil {
		now = m.Now()
	}
	target, err := loadTarget(ctx, m.Client)
	if target == nil || err != nil {
		return err
	}
	var server appsv1.Deployment
	if err := m.Client.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.OwnMailApp}, &server); err != nil {
		return client.IgnoreNotFound(err)
	}
	var status corev1.ConfigMap
	err = m.Client.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailBackupStatus}, &status)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	st := cell.ReadMailBackup(status.Data)
	if !st.Tried.IsZero() && st.Done.Before(st.Tried) {
		return m.follow(ctx, &status, st)
	}
	day := now.UTC().Truncate(24 * time.Hour).Add(mailBackupAt)
	if day.After(now) {
		day = day.Add(-24 * time.Hour)
	}
	if !st.Tried.Before(day) && (st.Error == "" || now.Sub(st.Tried) < time.Hour) {
		return nil
	}
	if err := m.ensureSecret(ctx, target); err != nil {
		return err
	}
	days, err := cell.RetentionDays(ctx, m.Client)
	if err != nil {
		return err
	}
	copies, err := cell.KeepCopies(ctx, m.Client)
	if err != nil {
		return err
	}
	// Noted first: a Job made twice has the same name.
	st.Tried = now
	if err := m.saveStatus(ctx, &status, st); err != nil {
		return err
	}
	return client.IgnoreAlreadyExists(m.Client.Create(ctx, mailBackupJob(m.ResticImage, now, days, copies)))
}

// follow records the result of the upload that started last, once it
// ended. An upload that found no copy yet is no error: the server writes
// its first in the night after it started.
func (m *MailBackup) follow(ctx context.Context, status *corev1.ConfigMap, st cell.MailBackup) error {
	var job batchv1.Job
	err := m.Client.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: mailBackupJobName(st.Tried)}, &job)
	done, msg := false, ""
	switch {
	case apierrors.IsNotFound(err):
		err = errors.New("the upload's Job is gone")
	case err != nil:
		return err
	default:
		if done, msg, err = jobResult(ctx, m.Client, &job); !done && err == nil {
			return nil
		}
	}
	st.Done, st.Error = st.Tried, ""
	// The copy it took, then the copies the target holds.
	lines := strings.Fields(msg)
	lines = append(lines, "")
	copied, parsed := cell.MailCopyTime(lines[0])
	switch {
	case err != nil:
		st.Error = err.Error()
	case !parsed:
	case st.Tried.Sub(copied) > 26*time.Hour:
		st.Error = "the mail server wrote no copy of its store since " + copied.Format(time.RFC3339)
	default:
		st.At, st.Copy = st.Tried, lines[0]
		if held := lines[1 : len(lines)-1]; len(held) > 0 {
			st.Copies = held
		}
	}
	return m.saveStatus(ctx, status, st)
}

func (m *MailBackup) saveStatus(ctx context.Context, cm *corev1.ConfigMap, st cell.MailBackup) error {
	data := st.Data()
	if cm.ResourceVersion == "" {
		cm.ObjectMeta = metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailBackupStatus}
		cm.Data = data
		return m.Client.Create(ctx, cm)
	}
	cm.Data = data
	return m.Client.Update(ctx, cm)
}

// ensureSecret writes the upload's credentials: the target's restic
// password and the mail server's key at the gateway.
func (m *MailBackup) ensureSecret(ctx context.Context, t *backupTarget) error {
	want := map[string][]byte{"RESTIC_PASSWORD": []byte(t.Password), "AWS_ACCESS_KEY_ID": []byte(mailBackupKey),
		"AWS_SECRET_ACCESS_KEY": []byte(t.appSecret(mailBackupKey)), "AWS_DEFAULT_REGION": []byte(gatewayRegion)}
	var s corev1.Secret
	err := m.Client.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: mailBackupSecret}, &s)
	if apierrors.IsNotFound(err) {
		return m.Client.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: mailBackupSecret},
			Type: corev1.SecretTypeOpaque, Data: want})
	}
	if err != nil {
		return err
	}
	for k, v := range want {
		if string(s.Data[k]) != string(v) {
			s.Data = want
			return m.Client.Update(ctx, &s)
		}
	}
	return nil
}

func mailBackupJobName(run time.Time) string {
	return "mail-backup-" + strconv.FormatInt(run.Unix(), 10)
}

// mailBackupScript uploads the newest copy the server wrote, forgets what
// the retention lets go, and keeps only that copy on the server's volume.
// Its message is the copy's name, none while the server wrote none, then
// the copies the target holds, newest first, for a restore to pick from
// (at most 100: 2.5 KB of the message's 4096 bytes).
const mailBackupScript = `set -eu
[ -d /data/backup ] || exit 0
cd /data/backup
newest=$(ls -d backup-* 2>/dev/null | sort | tail -n 1)
[ -n "$newest" ] || exit 0
# Listed before the upload: a copy the server starts meanwhile stays.
older=$(ls -d backup-* | grep -vx "$newest" || true)
restic cat config >/dev/null 2>&1 || restic init >/dev/null
# Each copy has its own folder name: grouped by host, not paths.
restic backup --host cell-mail --tag mail --group-by host "$newest" >/dev/null 2> /tmp/backup.err ||
  { tail -c 1000 /tmp/backup.err > /dev/termination-log; exit 1; }
restic forget --host cell-mail --group-by host --keep-within "${KEEP_DAYS}d" --keep-last "$KEEP_COPIES" --prune >/dev/null 2> /tmp/forget.err ||
  { tail -c 1000 /tmp/forget.err > /dev/termination-log; exit 1; }
for d in $older; do rm -rf "$d"; done
{ echo "$newest"; restic snapshots --host cell-mail --json | grep -oE 'backup-[0-9]{8}T[0-9]{6}Z' | sort -ru | head -n 100; } > /dev/termination-log`

// mailBackupJob runs the upload next to the mail server, on its volume.
func mailBackupJob(image string, run time.Time, days, copies int) *batchv1.Job {
	secret := func(key string) corev1.EnvVar {
		return corev1.EnvVar{Name: key, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: mailBackupSecret}, Key: key}}}
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: mailBackupJobName(run), Namespace: cell.SystemNamespace,
			Labels: map[string]string{"app.kubernetes.io/name": "mail-backup"}},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(int32(1)),
			TTLSecondsAfterFinished: ptr(int32(3 * 24 * 3600)),
			ActiveDeadlineSeconds:   ptr(int64(6 * 3600)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app.kubernetes.io/name": "mail-backup"}},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					// The server's volume is attached where the server runs.
					Affinity: &corev1.Affinity{PodAffinity: &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
						LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": cell.OwnMailApp}},
						TopologyKey:   "kubernetes.io/hostname",
					}}}},
					SecurityContext: &corev1.PodSecurityContext{RunAsUser: ptr(int64(2000)), RunAsGroup: ptr(int64(2000)),
						RunAsNonRoot: ptr(true), FSGroup: ptr(int64(2000)),
						// The store's files are the server's already: no walk through them each night.
						FSGroupChangePolicy: ptr(corev1.FSGroupChangeOnRootMismatch)},
					Containers: []corev1.Container{{
						Name:    "upload",
						Image:   image,
						Command: []string{"sh", "-c", mailBackupScript},
						Env: []corev1.EnvVar{
							{Name: "RESTIC_REPOSITORY", Value: resticRepository},
							{Name: "RESTIC_CACHE_DIR", Value: "/tmp/cache"},
							{Name: "HOME", Value: "/tmp"},
							{Name: "KEEP_DAYS", Value: strconv.Itoa(days)},
							{Name: "KEEP_COPIES", Value: strconv.Itoa(copies)},
							secret("RESTIC_PASSWORD"), secret("AWS_ACCESS_KEY_ID"), secret("AWS_SECRET_ACCESS_KEY"), secret("AWS_DEFAULT_REGION"),
						},
						VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}, {Name: "tmp", MountPath: "/tmp"}},
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr(false),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
					}},
					Volumes: []corev1.Volume{
						{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "mail-store"}}},
						{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
				},
			},
		},
	}
}
