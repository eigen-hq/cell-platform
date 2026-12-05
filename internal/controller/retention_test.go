package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// settings sets the cell's retention in days and keeps one copy however
// old, the newest completed (TestRetentionByCount keeps more).
func settings(days string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.BackupSettings},
		Data: map[string]string{cell.RetentionKey: days, cell.KeepCopiesKey: "1"}}
}

func backupNames(t *testing.T, c client.Client) []string {
	t.Helper()
	var list cellv1.BackupList
	if err := c.List(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range list.Items {
		names = append(names, b.Name)
	}
	slices.Sort(names)
	return names
}

// jobEnv is the environment of a Job's container.
func jobEnv(job *batchv1.Job) map[string]string {
	env := map[string]string{}
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	return env
}

// By the clock go failed backups and those with a database part, like
// their base backups; the app's newest completed one stays, as it may be
// all it has, and so does the newest one with a database part past the
// retention, as barman keeps its base backup to start its window.
// Completed volume backups wait for a backup to forget their snapshots
// (TestBackupPrunesRecords).
func TestBackupRetention(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	backup := func(name, app string, phase cellv1.RunPhase, age time.Duration, db bool) *cellv1.Backup {
		at := metav1.NewTime(now.Add(-age))
		b := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: at},
			Spec: cellv1.BackupSpec{App: app}, Status: cellv1.BackupStatus{Phase: phase, CompletedAt: &at}}
		if db {
			b.Status.Database = &cellv1.DatabaseBackup{ServerName: "s", BackupID: "id"}
		}
		return b
	}
	day := 24 * time.Hour
	c := fakeClient(k8s.Scheme(), settings("10"),
		backup("notes-old", "notes", cellv1.RunCompleted, 12*day, false),
		backup("notes-failed", "notes", cellv1.RunFailed, 12*day, false),
		backup("notes-db", "notes", cellv1.RunCompleted, 12*day, true),
		backup("notes-recent", "notes", cellv1.RunCompleted, 5*day, true),
		// Its only completed backup is past retention; the newer one failed.
		backup("wiki-only", "wiki", cellv1.RunCompleted, 12*day, true),
		backup("wiki-failed", "wiki", cellv1.RunFailed, day, false),
	)
	r := &AppReconciler{Client: c, Now: func() time.Time { return now }}
	for _, name := range []string{"notes", "wiki"} {
		if err := r.scheduleBackup(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: name}}, nil, true); err != nil {
			t.Fatal(err)
		}
	}
	if left, want := backupNames(t, c), []string{"notes-db", "notes-old", "notes-recent", "wiki-failed", "wiki-only"}; !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}

	// Daily backups 0 to 30 days old, kept 7 days: barman keeps the base
	// backups of its window and the 8-day one before it; so do the records.
	var daily []client.Object
	var want []string
	for age := 0; age <= 30; age++ {
		name := fmt.Sprintf("docs-%02d", age)
		daily = append(daily, backup(name, "docs", cellv1.RunCompleted, time.Duration(age)*day, true))
		if age <= 8 {
			want = append(want, name)
		}
	}
	c = fakeClient(k8s.Scheme(), append(daily, settings("7"))...)
	r.Client = c
	if err := r.scheduleBackup(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "docs"}}, nil, true); err != nil {
		t.Fatal(err)
	}
	if left := backupNames(t, c); !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}

	// The records follow barman's retention for the app: while its newest
	// completed backup is older than the cell's, that one's age and a day.
	c = fakeClient(k8s.Scheme(), targetSecret(), settings("7"),
		backup("logs-09", "logs", cellv1.RunCompleted, 9*day, true),
		backup("logs-10", "logs", cellv1.RunCompleted, 10*day, true),
		backup("logs-12", "logs", cellv1.RunCompleted, 12*day, true),
		backup("logs-13", "logs", cellv1.RunCompleted, 13*day, true))
	r.Client = c
	target, err := appTarget(ctx, c, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "logs"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.scheduleBackup(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "logs"}}, target, true); err != nil {
		t.Fatal(err)
	}
	if left, want := backupNames(t, c), []string{"logs-09", "logs-10", "logs-12"}; !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}

	// barman's window starts at its newest base backup before it, also one
	// whose volumes failed: the older completed record goes.
	c = fakeClient(k8s.Scheme(), settings("7"),
		backup("crm-01", "crm", cellv1.RunCompleted, day, true),
		backup("crm-08", "crm", cellv1.RunFailed, 8*day, true),
		backup("crm-10", "crm", cellv1.RunCompleted, 10*day, true))
	r.Client = c
	if err := r.scheduleBackup(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "crm"}}, nil, true); err != nil {
		t.Fatal(err)
	}
	if left, want := backupNames(t, c), []string{"crm-01", "crm-08"}; !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}

	// The anchor goes by when its backup started: barman's window starts
	// at the end of a base backup, which lies before the volumes finish.
	crossing := backup("erp-07", "erp", cellv1.RunCompleted, 7*day+time.Hour, true)
	crossing.Status.CompletedAt = ptr(metav1.NewTime(now.Add(-7*day + time.Hour)))
	c = fakeClient(k8s.Scheme(), settings("7"), crossing,
		backup("erp-01", "erp", cellv1.RunCompleted, day, true),
		backup("erp-10", "erp", cellv1.RunCompleted, 10*day, true))
	r.Client = c
	if err := r.scheduleBackup(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "erp"}}, nil, true); err != nil {
		t.Fatal(err)
	}
	if left, want := backupNames(t, c), []string{"erp-01", "erp-07"}; !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}

	// A restore still waiting for approval keeps the record it brings
	// back, past the retention and before the anchor.
	c = fakeClient(k8s.Scheme(), settings("7"),
		backup("pos-01", "pos", cellv1.RunCompleted, day, true),
		backup("pos-08", "pos", cellv1.RunCompleted, 8*day, true),
		backup("pos-20", "pos", cellv1.RunCompleted, 20*day, true),
		backup("pos-30", "pos", cellv1.RunCompleted, 30*day, true),
		&cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "pos-restore"},
			Spec:   cellv1.ChangeRequestSpec{App: "pos", Action: actionRestore, Backup: "pos-20"},
			Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunWaitingForApproval}})
	r.Client = c
	if err := r.scheduleBackup(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "pos"}}, nil, true); err != nil {
		t.Fatal(err)
	}
	if left, want := backupNames(t, c), []string{"pos-01", "pos-08", "pos-20"}; !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}

	// A value out of bounds prunes nothing.
	c = fakeClient(k8s.Scheme(), settings("3"), backup("notes-old", "notes", cellv1.RunFailed, 12*day, false))
	r.Client = c
	if err := r.scheduleBackup(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}}, nil, true); err == nil {
		t.Error("retention of 3 days accepted")
	}
}

// An app keeps its newest completed copies however old, as many as the
// cell says or more if the app says so, and longer when it sets more days:
// barman keeps their base backups and their records stay (E-268).
func TestRetentionByCount(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	backup := func(name string, phase cellv1.RunPhase, age time.Duration) *cellv1.Backup {
		at := metav1.NewTime(now.Add(-age))
		return &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: at}, Spec: cellv1.BackupSpec{App: "crm"},
			Status: cellv1.BackupStatus{Phase: phase, CompletedAt: &at, Database: &cellv1.DatabaseBackup{ServerName: "s", BackupID: name}}}
	}
	weekly := []client.Object{targetSecret(), settings("7"),
		backup("crm-1", cellv1.RunCompleted, 2*day), backup("crm-2", cellv1.RunFailed, 9*day), backup("crm-3", cellv1.RunCompleted, 16*day),
		backup("crm-4", cellv1.RunCompleted, 23*day), backup("crm-5", cellv1.RunCompleted, 30*day)}
	r := &AppReconciler{Now: func() time.Time { return now }}
	for _, tc := range []struct {
		policy cellv1.BackupPolicy
		days   int
		left   []string
	}{
		// The cell's 7 days and one copy. Past each window, the newest
		// stays too: its base backup starts barman's.
		{cellv1.BackupPolicy{}, 7, []string{"crm-1", "crm-2"}},
		// 3 copies: the third newest completed is 23 days old.
		{cellv1.BackupPolicy{KeepCopies: 3}, 24, []string{"crm-1", "crm-2", "crm-3", "crm-4", "crm-5"}},
		{cellv1.BackupPolicy{KeepDays: 10}, 10, []string{"crm-1", "crm-2", "crm-3"}},
	} {
		c := fakeClient(k8s.Scheme(), weekly...)
		r.Client = c
		app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "crm"}, Spec: cellv1.AppSpec{Backup: tc.policy}}
		target, err := appTarget(ctx, c, app, now)
		if err != nil {
			t.Fatal(err)
		}
		if target.KeepDays != tc.days {
			t.Errorf("%+v: barman keeps %d days, want %d", tc.policy, target.KeepDays, tc.days)
		}
		if err := r.scheduleBackup(ctx, app, target, true); err != nil {
			t.Fatal(err)
		}
		if left := backupNames(t, c); !slices.Equal(left, tc.left) {
			t.Errorf("%+v: left %v, want %v", tc.policy, left, tc.left)
		}
	}
	// An app keeps more than the cell, never less: the cell's retention is
	// an admin's, an app's changes a manager may approve.
	short := &cellv1.App{Spec: cellv1.AppSpec{Backup: cellv1.BackupPolicy{KeepDays: 7, KeepCopies: 1}}}
	if days, copies, err := retention(ctx, fakeClient(k8s.Scheme()), short); err != nil || days != 30 || copies != 3 {
		t.Errorf("shortened: %d days, %d copies, %v", days, copies, err)
	}
}

func targetSecret() *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: cell.BackupTargetSecret},
		Data: map[string][]byte{"password": []byte("pw"), "gatewayKey": []byte("gk"), "rclone.conf": []byte("[target]\ntype = local\n")}}
}

// An app's backups stay as long as the cell's retention says, and longer
// while its newest completed backup is older: barman then keeps the base
// backup that one needs until a newer one completes, also while later
// backups fail at the volumes but not at the database (E-174). Likewise
// while a restore of an older backup is not done: the backup it takes
// before is newer, but the restore still reads the older one.
func TestAppRetention(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	backup := func(name, app string, phase cellv1.RunPhase, age time.Duration) *cellv1.Backup {
		at := metav1.NewTime(now.Add(-age))
		return &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: at}, Spec: cellv1.BackupSpec{App: app},
			Status: cellv1.BackupStatus{Phase: phase, CompletedAt: ptr(metav1.NewTime(at.Add(time.Hour)))}}
	}
	restore := func(name, app, source string, phase cellv1.RunPhase) *cellv1.ChangeRequest {
		return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: cellv1.ChangeRequestSpec{App: app, Action: actionRestore, Backup: source}, Status: cellv1.ChangeRequestStatus{Phase: phase}}
	}
	c := fakeClient(k8s.Scheme(), targetSecret(), settings("14"),
		backup("notes-1", "notes", cellv1.RunCompleted, 20*day+12*time.Hour),
		backup("notes-2", "notes", cellv1.RunFailed, day),
		backup("wiki-0", "wiki", cellv1.RunCompleted, 30*day),
		backup("wiki-1", "wiki", cellv1.RunCompleted, 2*day),
		restore("wiki-restore", "wiki", "wiki-0", cellv1.RunSucceeded),
		backup("blog-0", "blog", cellv1.RunCompleted, 40*day),
		backup("blog-1", "blog", cellv1.RunCompleted, day),
		restore("blog-restore", "blog", "blog-0", cellv1.RunRunning),
		backup("shop-0", "shop", cellv1.RunCompleted, 50*day),
		backup("shop-1", "shop", cellv1.RunCompleted, day),
		restore("shop-restore", "shop", "shop-0", cellv1.RunWaitingForApproval))
	for app, want := range map[string]int{"notes": 22, "wiki": 14, "new": 14, "blog": 41, "shop": 51} {
		target, err := appTarget(ctx, c, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: app}}, now)
		if err != nil {
			t.Fatal(err)
		}
		if target.KeepDays != want {
			t.Errorf("%s keeps %d days, want %d", app, target.KeepDays, want)
		}
	}
	if target, err := appTarget(ctx, fakeClient(k8s.Scheme()), &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}}, now); target != nil || err != nil {
		t.Errorf("no target: %v %v", target, err)
	}
}

// The backup forgets the app's snapshots past its retention, but not the
// app's newest completed backup nor the one a restore brings back after it.
// It forgets before its copy, so that keep list is seconds old, at most 23
// snapshots a run (later runs forget the rest), and reports their IDs right
// away: a copy that fails after it reports them too, then its error, and
// exits with restic's code. It prunes only when its forget removed a
// snapshot. A failed prune leaves the job done, its error after the
// snapshot: the data is safe.
func TestBackupScriptRetention(t *testing.T) {
	id := func(c string) string { return strings.Repeat(c, 64) }
	// Shaped like restic's: the kept snapshots and the reasons carry IDs too.
	forgot := func(remove ...string) string {
		list := "null"
		if len(remove) > 0 {
			var snaps []string
			for _, r := range remove {
				snaps = append(snaps, `{"id":"`+r+`","short_id":"`+r[:8]+`","tree":"`+id("d")+`","paths":["/data"]}`)
			}
			list = "[" + strings.Join(snaps, ",") + "]"
		}
		return `[{"tags":null,"host":"notes","paths":["/data"],"keep":[{"id":"` + id("a") + `","short_id":"aaaaaaaa","parent":"` + id("c") +
			`","paths":["/data"]}],"remove":` + list + `,"reasons":[{"snapshot":{"id":"` + id("a") + `"},"matches":["within 10d"]}]}]`
	}
	many := make([]string, 30)
	for i := range many {
		many[i] = fmt.Sprintf("%064x", i+1)
	}
	dry := "forget --dry-run --json --host notes --keep-within 10d"
	backup := "backup --host notes --tag backup=notes-3 --tag db-server= --tag db-backup= --tag claims=recorded /data"
	report := "snapshots --json --host notes --tag backup=notes-3 --latest 1"
	calls := func(lines ...string) string {
		return strings.Join(append([]string{"cat config"}, lines...), "\n") + "\n"
	}
	for _, c := range []struct {
		keep, forgot, backup, prune string // backup and prune: how restic's command ends
		calls                       string
		removed                     []string
		failed                      string // the copy's error, after the removed line
		pruneErr                    string
	}{
		// A new repository: forget prints nothing.
		{"", "", "", "", calls(dry, backup, report), nil, "", ""},
		{"", forgot(), "", "", calls(dry, backup, report), nil, "", ""},
		{"notes-1 notes-0", forgot(id("b")), "", "",
			calls(dry+" --keep-tag backup=notes-1 --keep-tag backup=notes-0", "forget "+id("b"), backup, report, "prune"), []string{id("b")}, "", ""},
		{"", forgot(id("b"), id("e")), "", "{ echo 'Fatal: repository is locked' >&2; exit 1; }",
			calls(dry, "forget "+id("b")+" "+id("e"), backup, report, "prune"), []string{id("b"), id("e")}, "", "exit 1: Fatal: repository is locked"},
		{"", forgot(id("b")), "", "exit 3", calls(dry, "forget "+id("b"), backup, report, "prune"), []string{id("b")}, "", "exit 3"},
		// More than fit the termination message: 23 now, the rest later.
		{"", forgot(many...), "", "", calls(dry, "forget "+strings.Join(many[:23], " "), backup, report, "prune"), many[:23], "", ""},
		// The copy fails after the forget, as on a full bucket: what it
		// removed is reported all the same, with restic's error and exit
		// code, and the prune still frees its data.
		{"", forgot(id("b")), "{ echo 'Fatal: unable to create lock' >&2; exit 11; }", "",
			calls(dry, "forget "+id("b"), backup, "prune"), []string{id("b")}, "backup failed: exit 11: Fatal: unable to create lock", ""},
		// A failed copy makes no snapshot that moves the window on, so
		// nothing new expires: it prunes all the same, so a prune that
		// failed before is tried again.
		{"", forgot(), "{ echo 'Fatal: unable to create lock' >&2; exit 11; }", "",
			calls(dry, backup, "prune"), nil, "backup failed: exit 11: Fatal: unable to create lock", ""},
	} {
		dir := t.TempDir()
		stub := "#!/bin/sh\necho \"$@\" >> \"$LOG\"\n[ \"$1 $2\" != 'forget --dry-run' ] || echo \"$FORGOT\"\n" +
			"[ \"$1\" != snapshots ] || echo '[{\"id\":\"s3\"}]'\n"
		if c.backup != "" {
			stub += "[ \"$1\" != backup ] || " + c.backup + "\n"
		}
		if c.prune != "" {
			stub += "[ \"$1\" != prune ] || " + c.prune + "\n"
		}
		if err := os.WriteFile(filepath.Join(dir, "restic"), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
		// The job's scratch files stay out of /data, which the copy archives.
		cell, scratch := filepath.Join(dir, "cell"), filepath.Join(dir, "tmp")
		for _, d := range []string{cell, scratch} {
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		script := strings.NewReplacer("/data/.cell/", cell+"/", "/tmp/", scratch+"/", "/dev/termination-log", filepath.Join(dir, "out")).Replace(backupScript)
		cmd := exec.Command("sh", "-c", resticPrelude+script)
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "LOG=" + filepath.Join(dir, "log"), "APP=notes", "BACKUP=notes-3",
			"DB_SERVER=", "DB_BACKUP=", "CLAIMS=", "KEEP_DAYS=10", "KEEP_BACKUPS=" + c.keep, "FORGOT=" + c.forgot}
		if run, err := cmd.CombinedOutput(); (err != nil) != (c.failed != "") || (c.failed != "" && cmd.ProcessState.ExitCode() != 11) {
			t.Fatalf("%v: %s", err, run)
		}
		if files, err := os.ReadDir(cell); err != nil || len(files) != 1 || files[0].Name() != "backup.json" {
			t.Errorf("files in /data/.cell: %v, %v", files, err)
		}
		if log, err := os.ReadFile(filepath.Join(dir, "log")); err != nil || string(log) != c.calls {
			t.Errorf("keep %q: restic calls:\n%s\nwant:\n%s%v", c.keep, log, c.calls, err)
		}
		out, err := os.ReadFile(filepath.Join(dir, "out"))
		if err != nil {
			t.Fatal(err)
		}
		if len(out) > 4096 {
			t.Errorf("report of %d bytes, past the termination message's limit", len(out))
		}
		removed, rest := removedLine(string(out))
		if !slices.Equal(removed, c.removed) {
			t.Errorf("report %q: removed %v", out, removed)
		}
		if c.failed != "" {
			if strings.TrimSpace(rest) != c.failed {
				t.Errorf("report %q: after the removed line %q", out, rest)
			}
			continue
		}
		snap, pruneErr, err := backupResult(string(out))
		if err != nil || snap.ID != "s3" || (pruneErr != "") != (c.pruneErr != "") || !strings.Contains(pruneErr, c.pruneErr) {
			t.Errorf("result %q: %+v %q, %v", out, snap, pruneErr, err)
		}
	}
}

// The backup Job gets the app's own days and keeps its newest completed
// copies by name, as many as it says (E-268).
func TestBackupJobKeepsCopies(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "quill"}, Spec: cellv1.AppSpec{Backup: cellv1.BackupPolicy{KeepDays: 21, KeepCopies: 2}}}
	record := func(name string, phase cellv1.RunPhase, age time.Duration) *cellv1.Backup {
		at := metav1.NewTime(now.Add(-age))
		return &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: at}, Spec: cellv1.BackupSpec{App: "quill"},
			Status: cellv1.BackupStatus{Phase: phase, CompletedAt: &at}}
	}
	b := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "quill-4", Finalizers: []string{backupFinalizer}}, Spec: cellv1.BackupSpec{App: "quill"}}
	c := fake.NewClientBuilder().WithScheme(k8s.Scheme()).WithObjects(targetSecret(), settings("14"), app, b,
		record("quill-1", cellv1.RunCompleted, 90*24*time.Hour), record("quill-2", cellv1.RunCompleted, 60*24*time.Hour),
		record("quill-3", cellv1.RunFailed, time.Hour)).WithStatusSubresource(&cellv1.Backup{}).Build()
	r := &BackupReconciler{Client: c, Reader: c, ResticImage: "restic:test", Now: func() time.Time { return now }}
	var job batchv1.Job
	for range 5 {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)}); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, client.ObjectKey{Namespace: "app-quill", Name: jobName("backup", b.Name)}, &job); err == nil {
			break
		}
	}
	if env := jobEnv(&job); env["KEEP_DAYS"] != "21" || env["KEEP_BACKUPS"] != "quill-2 quill-1" {
		t.Errorf("job env %v", env)
	}
}

// The backup Job gets the cell's retention and keeps the app's newest
// completed backup, which may be all it has while newer ones fail after
// their snapshot. Once it is done, the records of the snapshots its forget
// removed go, by the IDs it reported and no others.
func TestBackupPrunesRecords(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "quill"}}
	snapID := func(name string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(name))) }
	record := func(name, app string, phase cellv1.RunPhase, age time.Duration) *cellv1.Backup {
		at := metav1.NewTime(now.Add(-age))
		return &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: at}, Spec: cellv1.BackupSpec{App: app},
			Status: cellv1.BackupStatus{Phase: phase, CompletedAt: ptr(metav1.NewTime(at.Add(time.Minute))), VolumesSnapshot: snapID(name)}}
	}
	// What the job reports first, right after its forget.
	report := func(ids ...string) string { return fmt.Sprintf("removed %d: %s\n", len(ids), strings.Join(ids, " ")) }
	b := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "quill-3", Finalizers: []string{backupFinalizer}}, Spec: cellv1.BackupSpec{App: "quill"}}
	c := fake.NewClientBuilder().WithScheme(k8s.Scheme()).WithObjects(targetSecret(), settings("14"), app, b,
		record("quill-old", "quill", cellv1.RunCompleted, 25*day),
		// The newest completed one before, 20 days old: it stays until a
		// backup after this one, which then is the newest completed.
		record("quill-last", "quill", cellv1.RunCompleted, 20*day),
		record("quill-failed", "quill", cellv1.RunFailed, 30*day),
		record("other-1", "other", cellv1.RunCompleted, 40*day)).WithStatusSubresource(&cellv1.Backup{}).Build()
	r := &BackupReconciler{Client: c, Reader: c, ResticImage: "restic:test", Now: func() time.Time { return now }}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)}); err != nil {
			t.Fatal(err)
		}
	}
	var job batchv1.Job
	for i := 0; i < 5; i++ {
		reconcile()
		if err := c.Get(ctx, client.ObjectKey{Namespace: "app-quill", Name: jobName("backup", b.Name)}, &job); err == nil {
			break
		}
	}
	if env := jobEnv(&job); env["KEEP_DAYS"] != "14" || env["KEEP_BACKUPS"] != "quill-last" {
		t.Errorf("job env %v", env)
	}

	// The job is done, the first on a new target: its forget removed
	// nothing, so no record goes, however old.
	snap, _ := json.Marshal([]map[string]any{{"id": "s3", "tags": []string{"backup=quill-3", "claims=recorded"}}})
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(ctx, &job); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app-quill", Name: "backup",
		Labels: map[string]string{"batch.kubernetes.io/controller-uid": string(job.UID)}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: report() + string(snap)}}}}}}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := c.Get(ctx, client.ObjectKeyFromObject(b), b); err != nil || b.Status.Phase != cellv1.RunCompleted || b.Status.VolumesSnapshot != "s3" {
		t.Fatalf("backup %v: %v", b.Status, err)
	}
	if left, want := backupNames(t, c), []string{"other-1", "quill-3", "quill-failed", "quill-last", "quill-old"}; !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}

	// Every backup keeps the backups that the app's unfinished restores
	// bring back, however old, also one still waiting for approval: they
	// read them later. A finished one keeps nothing.
	change := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "quill-restore-x"},
		Spec: cellv1.ChangeRequestSpec{App: "quill", Action: actionRestore, Backup: "quill-source"}}
	waiting := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "quill-restore-y"},
		Spec:   cellv1.ChangeRequestSpec{App: "quill", Action: actionRestore, Backup: "quill-waiting"},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunWaitingForApproval}}
	done := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "quill-restore-z"},
		Spec:   cellv1.ChangeRequestSpec{App: "quill", Action: actionRestore, Backup: "quill-gone"},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded}}
	pre := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "quill-restore-x-pre", Finalizers: []string{backupFinalizer},
		Labels: map[string]string{labelChange: change.Name}}, Spec: cellv1.BackupSpec{App: "quill"}}
	c = fake.NewClientBuilder().WithScheme(k8s.Scheme()).WithObjects(targetSecret(), settings("14"), &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "quill"}},
		change, waiting, done, pre, record("quill-source", "quill", cellv1.RunCompleted, 40*day), record("quill-newest", "quill", cellv1.RunCompleted, 25*day),
		record("quill-waiting", "quill", cellv1.RunCompleted, 50*day), record("quill-gone", "quill", cellv1.RunCompleted, 45*day)).
		WithStatusSubresource(&cellv1.Backup{}).Build()
	r = &BackupReconciler{Client: c, Reader: c, ResticImage: "restic:test", Now: func() time.Time { return now }}
	job = batchv1.Job{}
	for i := 0; i < 5; i++ {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pre)}); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, client.ObjectKey{Namespace: "app-quill", Name: jobName("backup", pre.Name)}, &job); err == nil {
			break
		}
	}
	if env := jobEnv(&job); env["KEEP_BACKUPS"] != "quill-newest quill-source quill-waiting" {
		t.Errorf("job env %v", env)
	}

	// The record of a snapshot forget removed goes, also when the prune
	// after it failed (its error follows the snapshot) or was stopped (the
	// job failed): the backup completes and says so, never with the
	// snapshot as its error. It goes also when the copy failed after the
	// forget, and when a retry's pod reports none: each pod's report
	// counts. Only a removed line that came through whole deletes:
	// malformed (cut in the count or inside an ID) or missing (a job from
	// before), it deletes no record.
	gone, last := snapID("quill-gone"), snapID("quill-last")
	all, pruned := []string{"quill-4", "quill-gone", "quill-last"}, []string{"quill-4", "quill-last"}
	copyErr := "backup failed: exit 11: Fatal: unable to create lock\n"
	for _, c := range []struct {
		first  string // the message of an earlier pod of the job, which failed
		failed bool
		out    string
		phase  cellv1.RunPhase
		want   string
		left   []string
	}{
		{"", false, report(gone) + string(snap) + "\nprune failed: exit 1: Fatal: repository is locked\n", cellv1.RunCompleted,
			"0 volumes; prune failed: exit 1: Fatal: repository is locked", pruned},
		{"", true, report(gone) + string(snap), cellv1.RunCompleted, "0 volumes; the prune did not finish (job " + jobName("backup", "quill-4") + " failed)", pruned},
		{"", false, report() + string(snap), cellv1.RunCompleted, "0 volumes", all},
		{"", true, report(gone) + copyErr, cellv1.RunFailed,
			"volume backup: job " + jobName("backup", "quill-4") + " failed: backup failed: exit 11: Fatal: unable to create lock", pruned},
		{report(gone) + copyErr, false, report() + string(snap), cellv1.RunCompleted, "0 volumes", pruned},
		{"", false, "removed 1\n" + string(snap), cellv1.RunCompleted, "0 volumes", all},
		{"", false, "removed 2: " + gone + " " + last[:20] + "\n" + string(snap), cellv1.RunCompleted, "0 volumes", all},
		{"", false, string(snap), cellv1.RunCompleted, "0 volumes", all},
	} {
		four := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "quill-4", Finalizers: []string{backupFinalizer}}, Spec: cellv1.BackupSpec{App: "quill"}}
		k := fake.NewClientBuilder().WithScheme(k8s.Scheme()).WithObjects(targetSecret(), settings("14"), &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "quill"}},
			four, record("quill-last", "quill", cellv1.RunCompleted, 10*day), record("quill-gone", "quill", cellv1.RunCompleted, 25*day)).
			WithStatusSubresource(&cellv1.Backup{}).Build()
		r = &BackupReconciler{Client: k, Reader: k, ResticImage: "restic:test", Now: func() time.Time { return now }}
		job = batchv1.Job{}
		for i := 0; i < 5; i++ {
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(four)}); err != nil {
				t.Fatal(err)
			}
			if err := k.Get(ctx, client.ObjectKey{Namespace: "app-quill", Name: jobName("backup", four.Name)}, &job); err == nil {
				break
			}
		}
		end, code := batchv1.JobComplete, int32(0)
		if c.failed {
			end, code = batchv1.JobFailed, 11
		}
		job.Status.Conditions = []batchv1.JobCondition{{Type: end, Status: corev1.ConditionTrue}}
		if err := k.Status().Update(ctx, &job); err != nil {
			t.Fatal(err)
		}
		pod := func(name, message string, code int32) {
			t.Helper()
			if err := k.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app-quill", Name: name,
				Labels: map[string]string{"batch.kubernetes.io/controller-uid": string(job.UID)}},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: message}}}}}}); err != nil {
				t.Fatal(err)
			}
		}
		if c.first != "" {
			pod("backup-0", c.first, 11)
		}
		pod("backup-1", c.out, code)
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(four)}); err != nil {
			t.Fatal(err)
		}
		if err := k.Get(ctx, client.ObjectKeyFromObject(four), four); err != nil || four.Status.Phase != c.phase ||
			(c.phase == cellv1.RunCompleted && four.Status.VolumesSnapshot != "s3") || four.Status.Message != c.want {
			t.Errorf("report %q: backup %+v: %v", c.out, four.Status, err)
		}
		if left := backupNames(t, k); !slices.Equal(left, c.left) {
			t.Errorf("report %q: left %v, want %v", c.out, left, c.left)
		}
	}
}

// Records go by the clock also while the app is unhealthy: barman keeps
// pruning their base backups then (E-174).
func TestUnhealthyAppPrunesRecords(t *testing.T) {
	ctx := context.Background()
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "sick"}, Spec: cellv1.AppSpec{Version: "1",
		Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "example/sick"}},
		Access: cellv1.Access{Subdomain: "sick", Port: 80, Auth: cellv1.Auth{Mode: "none"}},
		Health: cellv1.Health{TimeoutSeconds: 60}}}
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = k8s.Delete(ctx, app) }()
	phase(t, "sick", cellv1.PhaseInstalling)
	old := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "sick-old"}, Spec: cellv1.BackupSpec{App: "sick"}}
	if err := k8s.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(old), old); err != nil {
			return err
		}
		old.Status.Phase, old.Status.CompletedAt = cellv1.RunFailed, ptr(metav1.NewTime(time.Now().Add(-40*24*time.Hour)))
		return k8s.Status().Update(ctx, old)
	})
	gone(t, old)
}

// The base backup check reaches the archive like the plugin's store does:
// same bucket, endpoint and credentials.
func TestBaseBackupJobMatchesStore(t *testing.T) {
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "postgres"}}}}
	stores := map[string]map[string]any{}
	for _, o := range backupResources(app, &backupTarget{KeepDays: 30}) {
		if u, ok := o.(*unstructured.Unstructured); ok {
			stores[u.GetName()], _, _ = unstructured.NestedMap(u.Object, "spec", "configuration")
		}
	}
	for _, sn := range []string{cryptArchive + "20261202t000000"} {
		conf := stores[cryptStore]
		c := baseBackupJob(app, "barman:test", "check", &cellv1.DatabaseBackup{ServerName: sn, BackupID: "b1"}).Spec.Template.Spec.Containers[0]
		creds := conf["s3Credentials"].(map[string]any)
		key := func(i int) any { return c.Env[i].ValueFrom.SecretKeyRef.Key }
		if !slices.Contains(c.Args, conf["destinationPath"].(string)) || !slices.Contains(c.Args, conf["endpointURL"].(string)) ||
			key(0) != creds["accessKeyId"].(map[string]any)["key"] || key(1) != creds["secretAccessKey"].(map[string]any)["key"] ||
			key(2) != creds["region"].(map[string]any)["key"] {
			t.Errorf("%s: job %v %v, store %v", sn, c.Args, c.Env, conf)
		}
	}
}

// Before a restore stops the app, it finds both parts of the backup: a
// snapshot or base backup that is listed but gone fails the restore, and
// the app stays as it is. The live archive decides on the base backup, not
// the recovery window in the store's status: that may be behind (barman
// deletes before it publishes) or stale (another target's, a database that
// is down).
func TestRestoreChecksBackupBeforeStop(t *testing.T) {
	ctx := context.Background()
	app := readyDataApp(t, "husk")
	defer removeApp(t, app)
	if err := k8s.Create(ctx, &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "husk-b"}, Spec: cellv1.BackupSpec{App: "husk", Reason: "manual"}}); err != nil {
		t.Fatal(err)
	}
	b := completeBackup(t, "app-husk", "husk-b", "id-h", "snap-h")
	restore := func(name, backup string) {
		t.Helper()
		if err := k8s.Create(ctx, &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cellv1.RestoreSpec{App: "husk", Backup: backup}}); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(name, step, part string) {
		t.Helper()
		rs := restorePhase(t, name, cellv1.RunFailed)
		if rs.Status.Step != step || !strings.Contains(rs.Status.Message, part) {
			t.Errorf("%s failed in step %s: %q, want %s: %q", name, rs.Status.Step, rs.Status.Message, step, part)
		}
		if n := replicasOf(t, "app-husk", "husk"); n != 1 {
			t.Errorf("%s stopped the app: %d replicas", name, n)
		}
	}

	// The snapshot is gone from the bucket.
	restore("husk-r1", "husk-b")
	completeJob(t, "app-husk", jobName("lookup", "husk-r1"), "[]")
	refused("husk-r1", stepLookup, "volume snapshot")

	// The base backup is gone from the live archive, which the restore asks
	// with the archive's own store credentials.
	sn := b.Status.Database.ServerName
	restore("husk-r2", "husk-b")
	snapshotFound(t, "app-husk", "husk-r2")
	var check batchv1.Job
	eventually(t, func() error {
		return k8s.Get(ctx, client.ObjectKey{Namespace: "app-husk", Name: jobName("check", "husk-r2")}, &check)
	})
	c := check.Spec.Template.Spec.Containers[0]
	if c.Image != "barman:test" || !slices.Equal(c.Args[len(c.Args)-3:], []string{"s3://postgres", sn, "id-h"}) || !slices.Contains(c.Args, gatewayURL) {
		t.Errorf("check runs %s %v", c.Image, c.Args)
	}
	for _, e := range c.Env {
		if e.Name == "AWS_ACCESS_KEY_ID" && e.ValueFrom.SecretKeyRef.Key != "CRYPT_ACCESS_KEY_ID" {
			t.Errorf("check reads the encrypted archive with key %s", e.ValueFrom.SecretKeyRef.Key)
		}
	}
	failJob(t, "app-husk", jobName("check", "husk-r2"), "Backup id-h for server "+sn+" does not exist")
	refused("husk-r2", stepCheck, "id-h for server "+sn+" does not exist")

	// A window that says the base backup is gone does not refuse one the
	// live archive holds.
	later := time.Now().Add(time.Hour)
	window(t, "app-husk", sn, &later)
	restore("husk-r3", "husk-b")
	lookedUp(t, "app-husk", "husk-r3")
	eventually(t, func() error {
		if n := replicasOf(t, "app-husk", "husk"); n != 0 {
			return fmt.Errorf("replicas %d", n)
		}
		return nil
	})
}

// window plays barman setting the start of archive sn's recovery window
// (the end of the oldest base backup it holds); nil removes the window.
func window(t *testing.T, ns, sn string, first *time.Time) {
	t.Helper()
	eventually(t, func() error {
		store, err := get(context.Background(), gvkObjectStore, ns, cryptStore)
		if err != nil {
			return err
		}
		if first == nil {
			unstructured.RemoveNestedField(store.Object, "status", "serverRecoveryWindow", sn)
		} else {
			_ = unstructured.SetNestedField(store.Object, first.UTC().Format(time.RFC3339), "status", "serverRecoveryWindow", sn, "firstRecoverabilityPoint")
		}
		return k8s.Status().Update(context.Background(), store)
	})
}

// A failed backup is tried again once, 10 minutes after it ended; a retry
// that fails waits for the schedule (E-265).
func TestBackupRetry(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	failed := func(name, reason string, ended time.Duration) *cellv1.Backup {
		at := metav1.NewTime(now.Add(-ended))
		return &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(at.Add(-time.Minute))},
			Spec: cellv1.BackupSpec{App: "notes", Reason: reason}, Status: cellv1.BackupStatus{Phase: cellv1.RunFailed, CompletedAt: &at}}
	}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}}
	app.Spec.Needs.Bucket = true
	for _, tc := range []struct {
		b      *cellv1.Backup
		reason string // of the backup it starts; "" for none
	}{
		{failed("notes-1", "scheduled", 11*time.Minute), cellv1.BackupRetry},
		{failed("notes-1", "scheduled", 5*time.Minute), ""},
		{failed("notes-1", cellv1.BackupRetry, 11*time.Minute), ""},
		{failed("notes-1", "manual, by ann", time.Hour), cellv1.BackupRetry},
	} {
		c := fakeClient(k8s.Scheme(), settings("30"), tc.b)
		r := &AppReconciler{Client: c, Now: func() time.Time { return now }}
		if err := r.scheduleBackup(ctx, app.DeepCopy(), &backupTarget{KeepDays: 30}, true); err != nil {
			t.Fatal(err)
		}
		var list cellv1.BackupList
		if err := c.List(ctx, &list); err != nil {
			t.Fatal(err)
		}
		started := ""
		for _, b := range list.Items {
			if b.Name != "notes-1" {
				started = b.Spec.Reason
			}
		}
		if started != tc.reason {
			t.Errorf("after %s %q: started %q, want %q", tc.b.Status.CompletedAt.Sub(now), tc.b.Spec.Reason, started, tc.reason)
		}
	}
}
