package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// A retired archive goes once no record or unfinished restore names it and
// the app's retention passed since it retired; the one in use, one a record
// names, one retired lately and a name the platform never gives stay
// (E-269).
func TestPruneArchives(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	ago := func(days int) metav1.Time { return metav1.NewTime(now.Add(-time.Duration(days) * 24 * time.Hour)) }
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "crm", UID: "crm-1"},
		Spec: cellv1.AppSpec{Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "postgres"}}}}
	app.Status.Archives = []cellv1.Archive{
		{Name: "crypt-", Since: ago(90)},                // never purged: no name
		{Name: "crypt-20260901t000000", Since: ago(80)}, // retired 50 days ago, unnamed: goes
		{Name: "crypt-20261015t000000", Since: ago(50)}, // retired 40 days ago, a record names it
		{Name: "crypt-20261025t000000", Since: ago(40)}, // retired 20 days ago: within 30 days
		{Name: "crypt-20261115t000000", Since: ago(20)}, // in use
	}
	cluster := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"plugins": []any{archiverPlugin("crypt-20261115t000000")}}}}
	cluster.SetGroupVersionKind(gvkCluster)
	cluster.SetNamespace("app-crm")
	cluster.SetName(dbCluster)
	record := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "crm-old"}, Spec: cellv1.BackupSpec{App: "crm"},
		Status: cellv1.BackupStatus{Database: &cellv1.DatabaseBackup{ServerName: "crypt-20261015t000000", BackupID: "b"}}}
	c := fakeClient(k8s.Scheme(), cluster, record)
	r := &AppReconciler{Client: c, RcloneImage: "rclone:test", Now: func() time.Time { return now }}
	names := func() []string {
		var out []string
		for _, a := range app.Status.Archives {
			out = append(out, a.Name)
		}
		return out
	}
	prune := func() {
		t.Helper()
		if err := r.pruneArchives(ctx, app, &backupTarget{}, []cellv1.Backup{*record}); err != nil {
			t.Fatal(err)
		}
	}
	prune()
	var jobs batchv1.JobList
	if err := c.List(ctx, &jobs, client.InNamespace("app-crm")); err != nil || len(jobs.Items) != 1 ||
		!slices.Equal(jobs.Items[0].Spec.Template.Spec.Containers[0].Args, []string{"purge", "gateway:postgres/crypt-20260901t000000"}) {
		t.Fatalf("jobs: %v %+v", err, jobs.Items)
	}
	if len(app.Status.Archives) != 5 {
		t.Errorf("gone before its purge ended: %v", names())
	}

	// The purge ends: the archive leaves the list.
	job := &jobs.Items[0]
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(ctx, job); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "purge-1", Namespace: "app-crm", Labels: map[string]string{"batch.kubernetes.io/controller-uid": string(job.UID)}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "purge", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}}}}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	prune()
	if want := []string{"crypt-", "crypt-20261015t000000", "crypt-20261025t000000", "crypt-20261115t000000"}; !slices.Equal(names(), want) {
		t.Errorf("left %v, want %v", names(), want)
	}

	// A restore not yet resolved holds every purge; a new archive is noted.
	restore := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "r"}, Spec: cellv1.RestoreSpec{App: "crm"}}
	if err := c.Create(ctx, restore); err != nil {
		t.Fatal(err)
	}
	app.Status.Archives = append(app.Status.Archives[:1], cellv1.Archive{Name: "crypt-20260801t000000", Since: ago(85)},
		cellv1.Archive{Name: "crypt-20261115t000000", Since: ago(60)})
	prune()
	if err := c.List(ctx, &jobs, client.InNamespace("app-crm")); err != nil || len(jobs.Items) != 1 {
		t.Errorf("purged during a restore: %v %d", err, len(jobs.Items))
	}
	cluster.Object["spec"] = map[string]any{"plugins": []any{archiverPlugin("crypt-20261205t000000")}}
	if err := c.Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	prune()
	if n := len(app.Status.Archives); app.Status.Archives[n-1].Name != "crypt-20261205t000000" || !app.Status.Archives[n-1].Since.Time.Equal(now) {
		t.Errorf("new archive: %v", names())
	}
}
