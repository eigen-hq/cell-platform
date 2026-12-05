package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// An app with a MariaDB gets a server of its own; a backup dumps it into
// the restic snapshot, and a restore loads the dump while the app is
// stopped and the database keeps running.
func TestMySQLApp(t *testing.T) {
	ctx := context.Background()
	ns := "app-tally"
	app := &cellv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "tally"},
		Spec: cellv1.AppSpec{
			Version: "1", Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "example/tally",
				Env: []corev1.EnvVar{{Name: "DB_HOST", Value: "{{ .database.host }}:{{ .database.port }}"}, {Name: "DB_USER", Value: "{{ .database.user }}"}}}},
			Needs: cellv1.Needs{
				Database: &cellv1.Database{Engine: "mariadb", Size: resource.MustParse("2Gi")},
				Volumes:  []cellv1.Volume{{Name: "files", Size: resource.MustParse("1Gi"), MountPath: "/files"}},
			},
			Access: cellv1.Access{Subdomain: "tally", Port: 80, Auth: cellv1.Auth{Mode: "none"}},
			Backup: cellv1.BackupPolicy{Schedule: "none"},
		},
	}
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	defer removeApp(t, app)
	db := kubelet(t, ns, mysqlName)
	c := db.Spec.Template.Spec.Containers[0]
	if c.Image != "mariadb:test" || !slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == "MARIADB_ROOT_PASSWORD" }) ||
		!slices.Contains(c.Env, corev1.EnvVar{Name: "MARIADB_DATABASE", Value: "tally"}) {
		t.Errorf("database container %s %v", c.Image, c.Env)
	}
	if _, ok := db.Spec.Template.Labels[cellv1.LabelApp]; ok {
		t.Errorf("database pods carry the app label: the app's Service would select them")
	}
	var pvc corev1.PersistentVolumeClaim
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: mysqlName}, &pvc); err != nil || pvc.Labels[labelDatabase] != "tally" ||
		pvc.Annotations[annEngine] != "mariadb" || pvc.Spec.Resources.Requests.Storage().String() != "2Gi" {
		t.Fatalf("database volume %v %v: %v", pvc.Labels, pvc.Annotations, err)
	}
	if m := c.VolumeMounts[0]; m.MountPath != "/var/lib/mysql" || m.SubPath == "" {
		t.Errorf("data directory %+v: the volume's root may hold lost+found", m)
	}
	var cred, root corev1.Secret
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: mysqlName}, &cred); err != nil || string(cred.Data["username"]) != "tally" ||
		len(cred.Data["password"]) == 0 || len(cred.Data["rootPassword"]) != 0 {
		t.Fatalf("credentials %v: %v", cred.Data, err)
	}
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: mysqlRoot}, &root); err != nil || len(root.Data["rootPassword"]) == 0 {
		t.Fatalf("root password %v: %v", root.Data, err)
	}
	if _, err := get(ctx, gvkCluster, ns, dbCluster); !apierrors.IsNotFound(err) {
		t.Errorf("a MariaDB app got a Postgres: %v", err)
	}
	d := kubelet(t, ns, "tally")
	env := d.Spec.Template.Spec.Containers[0].Env
	if !slices.Contains(env, corev1.EnvVar{Name: "DB_HOST", Value: "cell-mysql.app-tally.svc.cluster.local:3306"}) || !slices.Contains(env, corev1.EnvVar{Name: "DB_USER", Value: "tally"}) {
		t.Errorf("app env %v", env)
	}
	healthy.Store("tally", true)
	issued(t, "tally", "tally.cell.localhost")
	phase(t, "tally", cellv1.PhaseReady)

	// Backup: the dump first, then restic with the volumes, not the
	// database's volume.
	if err := k8s.Create(ctx, &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "tally-b1"}, Spec: cellv1.BackupSpec{App: "tally"}}); err != nil {
		t.Fatal(err)
	}
	var job batchv1.Job
	eventually(t, func() error {
		return k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: jobName("backup", "tally-b1")}, &job)
	})
	init := job.Spec.Template.Spec.InitContainers
	if len(init) != 1 || init[0].Image != "mariadb:test" || !slices.Contains(init[0].Env, corev1.EnvVar{Name: "DUMPER", Value: "mariadb-dump"}) {
		t.Fatalf("backup init containers %+v", init)
	}
	restic := job.Spec.Template.Spec.Containers[0]
	if !slices.Contains(restic.Env, corev1.EnvVar{Name: "CLAIMS", Value: "files"}) || !slices.Contains(restic.Env, corev1.EnvVar{Name: "DUMP", Value: "mariadb"}) {
		t.Errorf("restic env %v", restic.Env)
	}
	raw, _ := json.Marshal([]map[string]any{{"id": "snap-t", "tags": []string{"backup=tally-b1", "claims=recorded", "claim=files", "dump=mariadb"}}})
	completeJob(t, ns, jobName("backup", "tally-b1"), string(raw))
	var b cellv1.Backup
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Name: "tally-b1"}, &b); err != nil {
			return err
		}
		if b.Status.Phase != cellv1.RunCompleted {
			return fmt.Errorf("backup %s %s", b.Status.Phase, b.Status.Message)
		}
		return nil
	})
	if b.Status.Dump != "mariadb" || b.Status.Database != nil || !strings.Contains(b.Status.Message, "database") {
		t.Errorf("backup status %+v", b.Status)
	}

	// Restore: the app stops, the database runs on and gets the dump.
	if err := k8s.Create(ctx, &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "tally-r1"}, Spec: cellv1.RestoreSpec{App: "tally", Backup: "tally-b1"}}); err != nil {
		t.Fatal(err)
	}
	snapshotFound(t, ns, "tally-r1")
	eventually(t, func() error {
		return k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: jobName("restore", "tally-r1")}, &job)
	})
	if n := replicasOf(t, ns, "tally"); n != 0 {
		t.Errorf("app replicas %d during the restore", n)
	}
	if n := replicasOf(t, ns, mysqlName); n != 1 {
		t.Errorf("database replicas %d during the restore: the dump has nowhere to go", n)
	}
	spec := job.Spec.Template.Spec
	if len(spec.InitContainers) != 1 || spec.InitContainers[0].Name != "restic" || len(spec.Containers) != 1 ||
		spec.Containers[0].Name != "database" || !strings.Contains(spec.Containers[0].Command[2], `< "$STAGE/dump.sql"`) {
		t.Fatalf("restore job init %+v, containers %+v", spec.InitContainers, spec.Containers)
	}
	completeJob(t, ns, jobName("restore", "tally-r1"), "")
	restorePhase(t, "tally-r1", cellv1.RunCompleted)
	eventually(t, func() error {
		if n := replicasOf(t, ns, "tally"); n != 1 {
			return fmt.Errorf("app replicas %d after the restore", n)
		}
		return nil
	})

	// A backup without the dump (from before the database) is refused
	// before the app stops.
	if err := k8s.Create(ctx, &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "tally-r2"}, Spec: cellv1.RestoreSpec{App: "tally", Backup: "latest"}}); err != nil {
		t.Fatal(err)
	}
	completeJob(t, ns, jobName("lookup", "tally-r2"), `[{"id":"snap-old","tags":["backup=old","claims=recorded","claim=files"]}]`)
	if r2 := restorePhase(t, "tally-r2", cellv1.RunFailed); !strings.Contains(r2.Status.Message, "no dump of a mariadb database") {
		t.Errorf("restore without the dump: %s", r2.Status.Message)
	}
	if n := replicasOf(t, ns, "tally"); n != 1 {
		t.Errorf("app replicas %d: the refused restore stopped the app", n)
	}
}

// A chart's Service of the name stays when the app has no MariaDB or MySQL.
func TestMySQLDropKeepsCharts(t *testing.T) {
	ctx := context.Background()
	chart := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "app-chart", Name: mysqlName}}
	c := fakeClient(k8s.Scheme(), chart)
	r := &AppReconciler{Client: c}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "chart"}}
	if _, _, err := r.ensureMySQL(ctx, app); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(chart), &corev1.Service{}); err != nil {
		t.Errorf("the chart's Service went: %v", err)
	}
}

// A volume another engine's server left is not reused, and the server's
// own schemas are no app's.
func TestMySQLKeepsAnotherEnginesVolume(t *testing.T) {
	sys := &AppReconciler{Client: fakeClient(k8s.Scheme())}
	mysql := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "mysql"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "mariadb"}}}}
	if _, wait, err := sys.ensureMySQL(context.Background(), mysql); err != nil || !strings.Contains(wait, "schema of that name") {
		t.Errorf("app mysql: wait %q, err %v", wait, err)
	}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "mix"}, Spec: cellv1.AppSpec{Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "mysql"}}}}
	left := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "app-mix", Name: mysqlName, Annotations: map[string]string{annEngine: "mariadb"}}}
	r := &AppReconciler{Client: fakeClient(k8s.Scheme(), left)}
	if _, wait, err := r.ensureMySQL(context.Background(), app); err != nil || !strings.Contains(wait, "holds a mariadb database") {
		t.Errorf("wait %q, err %v", wait, err)
	}
}

// MySQL takes its own image, variables and tools, and the engine of an
// app's database cannot change.
func TestMySQLEngine(t *testing.T) {
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a", 40)},
		Spec: cellv1.AppSpec{Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "mysql"}}}}
	var d *appsv1.Deployment
	for _, o := range mysqlWorkload(app) {
		if dep, ok := o.(*appsv1.Deployment); ok {
			d = dep
		}
	}
	c := d.Spec.Template.Spec.Containers[0]
	if c.Image != "mysql:test" || c.Env[0].Name != "MYSQL_ROOT_PASSWORD" || !slices.Contains(c.Args, "--skip-log-bin") {
		t.Errorf("container %s %v", c.Image, c.Env)
	}
	if r := c.Resources; r.Requests.Memory().String() != "256Mi" || r.Limits.Memory().String() != "1Gi" {
		t.Errorf("default memory %v", r)
	}
	m := resource.MustParse("2Gi")
	app.Spec.Needs.Database.Memory = &m
	for _, o := range mysqlWorkload(app) {
		if dep, ok := o.(*appsv1.Deployment); ok {
			if r := dep.Spec.Template.Spec.Containers[0].Resources; r.Requests.Memory().String() != "2Gi" || r.Limits.Memory().String() != "2Gi" {
				t.Errorf("memory 2Gi gave %v", r)
			}
		}
	}
	if u := mysqlUser(app); len(u) != 32 {
		t.Errorf("user %q: MySQL takes at most 32 characters", u)
	}
	if u := mysqlUser(&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "root"}}); u != "app_root" {
		t.Errorf("app root logs in as %q", u)
	}
	// A move reports the database restored only when its dump was loaded.
	rs := &cellv1.Restore{Spec: cellv1.RestoreSpec{Machine: "m1"}, Status: cellv1.RestoreStatus{
		Lost:     []cellv1.LostClaim{{Name: mysqlName, Labels: map[string]string{labelDatabase: app.Name}}},
		Resolved: &cellv1.ResolvedBackup{Backup: "b1", ClaimsRecorded: true, Dump: "mysql"}}}
	if msg := movedMessage(rs, app); !strings.Contains(msg, "restored the database from b1") || strings.Contains(msg, "empty") {
		t.Errorf("move with the dump: %s", msg)
	}
	dropped := &cellv1.App{ObjectMeta: app.ObjectMeta}
	if msg := movedMessage(rs, dropped); strings.Contains(msg, "restored") || !strings.Contains(msg, "no longer has") {
		t.Errorf("move of a dropped database: %s", msg)
	}
	job := &batchv1.Job{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "restic"}}}}}}
	withDump(job, app, true)
	withBucket(job, "rclone:test", true)
	spec := job.Spec.Template.Spec
	if len(spec.InitContainers) != 1 || len(spec.Containers) != 2 || !slices.Contains(spec.Containers[0].Env, corev1.EnvVar{Name: "CLIENT", Value: "mysql"}) ||
		len(spec.InitContainers[0].VolumeMounts) != 2 {
		t.Errorf("restore of a database and a bucket: init %+v, containers %+v", spec.InitContainers, spec.Containers)
	}

	ctx := context.Background()
	a := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "switch"}, Spec: cellv1.AppSpec{Version: "1",
		Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "x"}}, Needs: cellv1.Needs{Database: &cellv1.Database{Engine: "mysql"}},
		Access: cellv1.Access{Subdomain: "switch", Port: 80, Auth: cellv1.Auth{Mode: "none"}}, Backup: cellv1.BackupPolicy{Schedule: "none"}}}
	if err := k8s.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	defer removeApp(t, a)
	a.Spec.Needs.Database.Engine = "postgres"
	if err := k8s.Update(ctx, a); err == nil || !strings.Contains(err.Error(), "engine") {
		t.Errorf("the engine changed: %v", err)
	}
	// The dump runs beside the server unless volumes pin the job.
	restic := func() *batchv1.Job {
		j := &batchv1.Job{}
		j.Spec.Template.Spec.Containers = []corev1.Container{{Name: "restic"}}
		return j
	}
	dumpJob := restic()
	withDump(dumpJob, app, false)
	if a := dumpJob.Spec.Template.Spec.Affinity; a == nil || a.PodAffinity == nil ||
		a.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].LabelSelector.MatchLabels[labelDatabase] != app.Name {
		t.Errorf("affinity %+v", a)
	}
	pinned := restic()
	onNode(&pinned.Spec.Template.Spec, "m1")
	withDump(pinned, app, false)
	if pinnedNode(&pinned.Spec.Template.Spec) != "m1" || pinned.Spec.Template.Spec.Affinity.PodAffinity != nil {
		t.Errorf("pinned affinity %+v", pinned.Spec.Template.Spec.Affinity)
	}
}
