package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The mail server's nightly copy goes into the backup target each day an
// hour after the server wrote it, and an hour after an upload that failed
// (E-276).
func TestMailBackup(t *testing.T) {
	ctx := context.Background()
	target := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.BackupTargetSecret},
		Data: map[string][]byte{"password": []byte("pw"), "gatewayKey": []byte("gk"), "rclone.conf": []byte("[target]\n")}}
	server := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.OwnMailApp}}
	c := fakeClient(k8s.Scheme(), target, server)
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	m := &MailBackup{Client: c, ResticImage: "restic", Now: func() time.Time { return now }}
	run := func() {
		t.Helper()
		if err := m.Run(ctx); err != nil {
			t.Fatal(err)
		}
	}
	jobs := func() []batchv1.Job {
		t.Helper()
		var list batchv1.JobList
		if err := c.List(ctx, &list, client.InNamespace(cell.SystemNamespace)); err != nil {
			t.Fatal(err)
		}
		return list.Items
	}
	status := func() cell.MailBackup {
		t.Helper()
		var cm corev1.ConfigMap
		if err := c.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailBackupStatus}, &cm); err != nil {
			t.Fatal(err)
		}
		return cell.ReadMailBackup(cm.Data)
	}
	end := func(job *batchv1.Job, ok bool, msg string) {
		t.Helper()
		cond, code := batchv1.JobComplete, int32(0)
		if !ok {
			cond, code = batchv1.JobFailed, 1
		}
		job.Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue}}
		if err := c.Status().Update(ctx, job); err != nil {
			t.Fatal(err)
		}
		// The fake client gives Jobs no UID: one pod at a time.
		if err := c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(cell.SystemNamespace)); err != nil {
			t.Fatal(err)
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: job.Name, Namespace: cell.SystemNamespace,
			Labels: map[string]string{"batch.kubernetes.io/controller-uid": string(job.UID)}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "upload",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: msg}}}}}}
		if err := c.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}

	// The first upload starts at once, finds no copy yet and waits for the
	// next day's.
	run()
	run()
	if js := jobs(); len(js) != 1 || js[0].Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "mail-store" {
		t.Fatalf("first: %+v", js)
	}
	var secret corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: mailBackupSecret}, &secret); err != nil ||
		string(secret.Data["AWS_SECRET_ACCESS_KEY"]) != (&backupTarget{GatewayKey: "gk"}).appSecret(mailBackupKey) {
		t.Fatalf("secret: %v %v", err, secret.Data)
	}
	end(&jobs()[0], true, "")
	run()
	if st := status(); st.Error != "" || !st.At.IsZero() || !st.Done.Equal(now) || len(jobs()) != 1 {
		t.Fatalf("no copy yet: %+v %d", st, len(jobs()))
	}

	// The next day after 03:30: the copy goes out.
	now = time.Date(2026, 12, 6, 3, 40, 0, 0, time.UTC)
	run()
	js := jobs()
	if len(js) != 2 {
		t.Fatalf("next day: %d jobs", len(js))
	}
	job := js[0]
	if job.Name == mailBackupJobName(time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)) {
		job = js[1]
	}
	// The message names the copy, then the copies the target holds.
	end(&job, true, "backup-20261206T023000Z\nbackup-20261206T023000Z\nbackup-20261205T023000Z\n")
	run()
	if st := status(); st.Copy != "backup-20261206T023000Z" || !st.At.Equal(now) || st.Error != "" ||
		!slices.Equal(st.Copies, []string{"backup-20261206T023000Z", "backup-20261205T023000Z"}) {
		t.Fatalf("uploaded: %+v", st)
	}
	now = now.Add(20 * time.Hour)
	run()
	if len(jobs()) != 2 {
		t.Fatal("twice in a day")
	}

	// A failed upload is tried again an hour later; the error stays until
	// one works.
	now = time.Date(2026, 12, 7, 3, 35, 0, 0, time.UTC)
	run()
	failed := mailBackupJobName(now)
	var j batchv1.Job
	if err := c.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: failed}, &j); err != nil {
		t.Fatal(err)
	}
	end(&j, false, "s3: unreachable")
	run()
	if st := status(); st.Error == "" || st.Copy != "backup-20261206T023000Z" || len(st.Copies) != 2 {
		t.Fatalf("failed: %+v", st)
	}
	now = now.Add(30 * time.Minute)
	run()
	if len(jobs()) != 3 {
		t.Fatal("tried again too soon")
	}
	now = now.Add(31 * time.Minute)
	run()
	if len(jobs()) != 4 {
		t.Fatal("not tried again")
	}
}
