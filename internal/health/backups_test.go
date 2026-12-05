package health

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// Each app with a schedule and data warns when its last backup failed,
// when it has none an hour after its install, or when its newest copy is
// older than the schedule allows; a backup that runs holds (E-262).
func TestBackupWarnings(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) metav1.Time { return metav1.NewTime(now.Add(-d)) }
	app := func(name, schedule string, created time.Duration) *cellv1.App {
		a := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: ago(created)}}
		a.Spec.Backup.Schedule = schedule
		a.Spec.Needs.Bucket = true
		return a
	}
	backup := func(name, app string, phase cellv1.RunPhase, created, ended time.Duration) *cellv1.Backup {
		b := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: ago(created)}, Spec: cellv1.BackupSpec{App: app}}
		b.Status.Phase = phase
		if ended >= 0 {
			b.Status.CompletedAt = new(ago(ended))
		}
		if phase == cellv1.RunFailed {
			b.Status.Message = "restic: no answer"
		}
		return b
	}
	retry := func(b *cellv1.Backup) *cellv1.Backup {
		b.Spec.Reason = cellv1.BackupRetry
		return b
	}
	// Its last restore test failed (E-275); fine's passed.
	tested := app("tested", "daily", 48*time.Hour)
	tested.Status.RestoreTest = &cellv1.RestoreTest{At: ago(time.Hour), Backup: "tested-1", Message: "the restore failed: no snapshot"}
	nodata := app("nodata", "daily", 48*time.Hour)
	nodata.Spec.Needs.Bucket = false
	personal := app("personal", "daily", 48*time.Hour)
	personal.Spec.Owner = "lea"
	objs := []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.BackupTargetSecret},
			Data: map[string][]byte{"rclone.conf": []byte("[target]\ntype = s3"), "root": []byte("bkt/cell")}},
		app("fine", "daily", 48*time.Hour), backup("fine-1", "fine", cellv1.RunCompleted, 3*time.Hour, 3*time.Hour),
		tested, backup("tested-1", "tested", cellv1.RunCompleted, 3*time.Hour, 3*time.Hour),
		app("failed", "daily", 48*time.Hour), backup("failed-1", "failed", cellv1.RunCompleted, 26*time.Hour, 26*time.Hour),
		backup("failed-2", "failed", cellv1.RunFailed, 2*time.Hour, 2*time.Hour),
		app("late", "hourly", 48*time.Hour), backup("late-1", "late", cellv1.RunCompleted, 3*time.Hour, 3*time.Hour),
		app("none", "weekly", 2*time.Hour),
		app("fresh", "daily", 30*time.Minute),
		app("running", "daily", 48*time.Hour), backup("running-1", "running", cellv1.RunCompleted, 30*time.Hour, 30*time.Hour),
		backup("running-2", "running", cellv1.RunRunning, 20*time.Minute, -1),
		app("stuck", "hourly", 48*time.Hour), backup("stuck-1", "stuck", cellv1.RunRunning, 3*time.Hour, -1),
		app("unscheduled", "none", 48*time.Hour), nodata, personal,
		// Failed just now: the operator tries again first (E-265).
		app("justfailed", "daily", 48*time.Hour), backup("justfailed-1", "justfailed", cellv1.RunFailed, 6*time.Minute, 5*time.Minute),
		app("retried", "daily", 48*time.Hour), backup("retried-1", "retried", cellv1.RunFailed, 2*time.Hour, 2*time.Hour),
		retry(backup("retried-2", "retried", cellv1.RunFailed, time.Hour, time.Hour)),
	}
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := cellv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	got := map[string]Result{}
	for _, r := range checkBackups(context.Background(), c, now) {
		got[r.ID] = r
	}
	want := map[string]string{"failed": "the last backup failed: restic: no answer", "late": "the schedule is hourly",
		"none": "no backup yet", "running": "the schedule is daily", "stuck": "no backup yet",
		"justfailed": "the last backup failed: restic", "retried": "also when tried again: restic: no answer"}
	if r := got["restore-test/app-tested"]; r.Severity != Warn || !r.Notify || !strings.Contains(r.Detail, "restore test of backup tested-1 failed: the restore failed") {
		t.Errorf("restore test: %+v", r)
	}
	delete(got, "restore-test/app-tested")
	if len(got) != len(want) {
		t.Errorf("got %v", got)
	}
	for name, detail := range want {
		r := got["backup/app-"+name]
		if r.Layer != App || r.Component != name || r.Severity != Warn || !r.Notify || !strings.Contains(r.Detail, detail) {
			t.Errorf("%s: %+v", name, r)
		}
		if r.Hold != (name == "running" || name == "justfailed") {
			t.Errorf("%s holds: %v", name, r.Hold)
		}
	}

	// While a target is checked and switched, nothing opens: the apps'
	// first backups on it are still to come.
	raw, err := json.Marshal(cell.BackupTarget{Configured: true, Check: &cell.BackupCheck{State: cell.CheckRunning}})
	if err != nil {
		t.Fatal(err)
	}
	switching := fake.NewClientBuilder().WithScheme(s).WithObjects(append(objs, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.BackupTargetStatus},
		Data:       map[string]string{cell.BackupTargetStatusKey: string(raw)}})...).Build()
	if rs := checkBackups(context.Background(), switching, now); len(rs) != 1 || rs[0].Severity != OK || rs[0].Keep[0] != "backup/" {
		t.Errorf("while switching: %+v", rs)
	}

	// Without a target the backup-target check warns, not each app.
	none := fake.NewClientBuilder().WithScheme(s).WithObjects(objs[1:]...).Build()
	if rs := checkBackups(context.Background(), none, now); len(rs) != 0 {
		t.Errorf("without a target: %+v", rs)
	}
}

// The mailboxes warn once no upload of the server's copy worked for more
// than a day, counted from the first upload (E-276).
func TestMailBackupWarning(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	server := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.OwnMailApp}}
	check := func(since time.Duration, st cell.MailBackup) []Result {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MailBackupStatus,
			CreationTimestamp: metav1.NewTime(now.Add(-since))}, Data: st.Data()}
		return checkMailBackup(context.Background(), fake.NewClientBuilder().WithObjects(server, cm).Build(), now)
	}
	if rs := check(10*time.Hour, cell.MailBackup{}); len(rs) != 0 {
		t.Errorf("first day: %+v", rs)
	}
	if rs := check(30*time.Hour, cell.MailBackup{}); len(rs) != 1 || rs[0].ID != "backup/mail" {
		t.Errorf("never uploaded: %+v", rs)
	}
	if rs := check(90*time.Hour, cell.MailBackup{At: now.Add(-20 * time.Hour), Error: "s3: unreachable"}); len(rs) != 0 {
		t.Errorf("one failed upload: %+v", rs)
	}
	rs := check(90*time.Hour, cell.MailBackup{At: now.Add(-30 * time.Hour), Error: "s3: unreachable"})
	if len(rs) != 1 || !strings.Contains(rs[0].Detail, "s3: unreachable") || !rs[0].Notify {
		t.Errorf("failed for a day: %+v", rs)
	}
	if rs := checkMailBackup(context.Background(), fake.NewClientBuilder().WithObjects(server).Build(), now); len(rs) != 0 {
		t.Errorf("no target: %+v", rs)
	}
}

// A failed hourly check of the target in use warns IT, once it failed
// again; one of a target the cell moved away from does not (E-262).
func TestBackupTargetRecheckWarning(t *testing.T) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.BackupTargetSecret},
		Data: map[string][]byte{"rclone.conf": []byte("[target]\ntype = s3"), "root": []byte("bkt/cell")}}
	where := cell.DescribeBackupTarget(secret.Data).Where
	status := func(target string) *corev1.ConfigMap {
		raw, err := json.Marshal(cell.BackupTarget{Configured: true, Recheck: &cell.BackupCheck{State: cell.CheckFailed, Message: "AccessDenied", Target: target}})
		if err != nil {
			t.Fatal(err)
		}
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.BackupTargetStatus},
			Data: map[string]string{cell.BackupTargetStatusKey: string(raw)}}
	}
	r := CheckBackupTarget(context.Background(), fake.NewClientBuilder().WithObjects(secret, status(where)).Build())
	if r.Severity != Warn || !r.Notify || r.Grace != 15*time.Minute || !strings.Contains(r.Detail, "AccessDenied") {
		t.Errorf("failed recheck: %+v", r)
	}
	if r := CheckBackupTarget(context.Background(), fake.NewClientBuilder().WithObjects(secret, status("elsewhere")).Build()); r.Severity != OK {
		t.Errorf("recheck of another target: %+v", r)
	}
}
