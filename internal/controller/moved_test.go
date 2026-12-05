package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

func replica(volume, node, failedAt string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"volumeName": volume, "nodeID": node, "healthyAt": "2026-12-01T00:00:00Z", "failedAt": failedAt}}}
	u.SetGroupVersionKind(gvkReplicaList.GroupVersion().WithKind("Replica"))
	u.SetNamespace("longhorn-system")
	u.SetName(volume + "-" + node)
	return u
}

func claim(ns, name, volume string, labels map[string]string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(name + "-uid"), Labels: labels,
			Annotations: map[string]string{"pv.kubernetes.io/bind-completed": "yes", "volume.kubernetes.io/selected-node": "m2",
				"volume.beta.kubernetes.io/storage-provisioner": "driver.longhorn.io", "helm.sh/resource-policy": "keep"}},
		Spec: corev1.PersistentVolumeClaimSpec{VolumeName: volume, StorageClassName: ptr("longhorn"),
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}},
	}
}

// declared lists machine as declared gone at since.
func declared(machine, since string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MachinesGone},
		Data: map[string]string{machine: since + " alice"}}
}

// longhornCell is the cell's config with Longhorn storage.
func longhornCell() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: "cell-config"},
		Data: map[string]string{"domain": "example.com", "storage": "longhorn"}}
}

// withTarget writes a backup target and the app's credentials for it.
func withTarget(t *testing.T, c client.Client, app *cellv1.App) {
	t.Helper()
	ctx := context.Background()
	targetSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "backup-target"},
		Data: map[string][]byte{"password": []byte("pw"), "gatewayKey": []byte("gk"), "prefix": []byte("p"), "rclone.conf": []byte("[target]\ntype = local\n")}}
	if err := c.Create(ctx, targetSecret); err != nil {
		t.Fatal(err)
	}
	target, err := loadTarget(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	creds := backupResources(app, target)[0].(*corev1.Secret)
	creds.Data = map[string][]byte{}
	for k, v := range creds.StringData {
		creds.Data[k] = []byte(v)
	}
	creds.StringData = nil
	if err := c.Create(ctx, creds); err != nil {
		t.Fatal(err)
	}
}

// A volume is lost when its only good copies were on gone machines; one
// with a good copy elsewhere is not.
func TestLostVolumes(t *testing.T) {
	c := fakeClient(healthScheme(),
		replica("pv-a", "m2", ""), replica("pv-b", "m1", ""), replica("pv-c", "m2", ""), replica("pv-c", "m1", ""),
		replica("pv-d", "m2", ""), replica("pv-d", "m1", "2026-12-03T09:00:00Z"))
	lost, err := lostVolumes(context.Background(), c, []string{"m2"})
	if err != nil {
		t.Fatal(err)
	}
	if len(lost) != 2 || lost["pv-a"] != "m2" || lost["pv-d"] != "m2" {
		t.Errorf("lost: %v", lost)
	}
}

// The checker marks a machine declared gone out of service and restores
// the apps that lost a volume with it, and retries a move that failed
// after it made the lost volumes again; once the machine is back it takes
// the mark and the declaration away, as for a machine whose Node is gone.
func TestHealthCheckerMovesAppsOff(t *testing.T) {
	ctx := context.Background()
	node := func(name string, ready corev1.ConditionStatus) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}}}
	}
	gone := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MachinesGone},
		Data: map[string]string{"m2": "1764752400 alice", "m3": "1764752500 alice"}}
	c := fakeClient(healthScheme(), node("m1", corev1.ConditionTrue), node("m2", corev1.ConditionUnknown), gone,
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes"}}, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wiki", UID: "wiki-uid"}},
		&cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "pad", UID: "pad-new"}},
		claim("app-notes", "files", "pv-a", nil), claim("app-wiki", "files", "pv-b", nil),
		replica("pv-a", "m2", ""), replica("pv-b", "m1", ""),
		&cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-wiki-1764000000"}, Spec: cellv1.RestoreSpec{App: "wiki", Machine: "m2"},
			Status: cellv1.RestoreStatus{Phase: cellv1.RunFailed, AppUID: "wiki-uid", Lost: []cellv1.LostClaim{{Name: "files", UID: "old"}}}},
		// A failed move of an earlier installation of the same name is history.
		&cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-pad-1764000000"}, Spec: cellv1.RestoreSpec{App: "pad", Machine: "m2"},
			Status: cellv1.RestoreStatus{Phase: cellv1.RunFailed, AppUID: "pad-old", Lost: []cellv1.LostClaim{{Name: "files", UID: "old"}}}})
	h := &HealthChecker{Client: c, Reader: c}
	cfg := cell.Config{Storage: "longhorn"}
	for range 2 {
		if err := h.moveOff(ctx, cfg); err != nil {
			t.Fatal(err)
		}
	}
	var n corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: "m2"}, &n); err != nil || len(n.Spec.Taints) != 1 || !n.Spec.Taints[0].MatchTaint(&outOfService) {
		t.Fatalf("taints of m2: %v %v", n.Spec.Taints, err)
	}
	var restores cellv1.RestoreList
	if err := c.List(ctx, &restores); err != nil {
		t.Fatal(err)
	}
	specs := map[string]cellv1.RestoreSpec{}
	for _, rs := range restores.Items {
		specs[rs.Name] = rs.Spec
	}
	if len(specs) != 4 || specs["moved-notes-1764752400"] != (cellv1.RestoreSpec{App: "notes", Backup: "latest", Machine: "m2"}) ||
		specs["moved-wiki-1764752400"] != (cellv1.RestoreSpec{App: "wiki", Backup: "latest", Machine: "m2"}) {
		t.Fatalf("restores: %+v", specs)
	}
	var cm corev1.ConfigMap
	if err := c.Get(ctx, system(cell.MachinesGone), &cm); err != nil || len(cm.Data) != 1 {
		t.Fatalf("a machine without a Node stays declared gone: %v %v", cm.Data, err)
	}

	n.Status.Conditions[0].Status = corev1.ConditionTrue
	if err := c.Status().Update(ctx, &n); err != nil {
		t.Fatal(err)
	}
	if err := h.moveOff(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "m2"}, &n); err != nil || len(n.Spec.Taints) != 0 {
		t.Errorf("taints of m2 once back: %v %v", n.Spec.Taints, err)
	}
	if err := c.Get(ctx, system(cell.MachinesGone), &cm); err != nil || len(cm.Data) != 0 {
		t.Errorf("declared gone once back: %v %v", cm.Data, err)
	}
}

// A move restores the volumes the app lost with the machine from its last
// backup, makes those the backup lacks again empty, leaves the others as
// they are. It cancels the app's backup that holds it and deletes the jobs
// that mount a lost volume, finished ones too.
func TestRestoreMovesAppOff(t *testing.T) {
	ctx := context.Background()
	ns := "app-keel"
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "keel", Annotations: map[string]string{lockKey: "Backup/keel-nightly"}},
		Spec:   cellv1.AppSpec{Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "files"}, {Name: "cache"}, {Name: "uploads"}}}},
		Status: cellv1.AppStatus{Conditions: []metav1.Condition{{Type: condWorkload, Status: metav1.ConditionTrue}}}}
	owner := []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "keel", UID: "sts-uid", Controller: ptr(true), BlockOwnerDeletion: ptr(true)}}
	files := claim(ns, "files", "pv-files", map[string]string{"app": "keel"})
	files.OwnerReferences = owner
	stuck := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "import"}, Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "d", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "files"}}}}}}}}
	finished := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "backup-old", Labels: map[string]string{labelRun: "old"}},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "d", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "uploads"}}}}}}},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}}
	// A job that mounts a volume lost with a machine declared gone after
	// the move recorded goes too.
	warm := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "warm"}, Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "d", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "cache"}}}}}}}}
	running := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "keel-nightly"}, Spec: cellv1.BackupSpec{App: "keel"},
		Status: cellv1.BackupStatus{Phase: cellv1.RunRunning}}
	// The newest backup that completed, not a newer one that failed.
	weekly := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "keel-weekly"}, Spec: cellv1.BackupSpec{App: "keel"},
		Status: cellv1.BackupStatus{Phase: cellv1.RunCompleted, CompletedAt: ptr(metav1.Unix(100, 0)), VolumesSnapshot: "snap1",
			Claims: []string{"files", "cache"}, ClaimsRecorded: true}}
	broken := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "keel-broken"}, Spec: cellv1.BackupSpec{App: "keel"},
		Status: cellv1.BackupStatus{Phase: cellv1.RunFailed, CompletedAt: ptr(metav1.Unix(200, 0)), VolumesSnapshot: "snap2"}}
	rs := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-keel-1", Finalizers: []string{restoreFinalizer}},
		Spec: cellv1.RestoreSpec{App: "keel", Backup: "latest", Machine: "m2"}}
	gone := declared("m2", "1")
	c := fakeClient(k8s.Scheme(), app, rs, gone, longhornCell(), stuck, finished, warm, running, weekly, broken, files, claim(ns, "cache", "pv-cache", nil), claim(ns, "uploads", "pv-uploads", nil),
		replica("pv-files", "m2", ""), replica("pv-uploads", "m2", ""), replica("pv-cache", "m1", ""))
	withTarget(t, c, app)
	r := &RestoreReconciler{Client: c}
	step := func() *cellv1.Restore {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}); err != nil {
			t.Fatal(err)
		}
		var got cellv1.Restore
		if err := c.Get(ctx, client.ObjectKeyFromObject(rs), &got); err != nil {
			t.Fatal(err)
		}
		return &got
	}
	// complete finishes the restore's Job named prefix-* with message.
	complete := func(prefix, message string) {
		t.Helper()
		var jobs batchv1.JobList
		if err := c.List(ctx, &jobs, client.InNamespace(ns)); err != nil {
			t.Fatal(err)
		}
		for _, j := range jobs.Items {
			if j.Name == jobName(prefix, rs.Name) {
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: j.Name + "-x",
					Labels: map[string]string{"batch.kubernetes.io/controller-uid": string(j.UID)}},
					Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{Name: "restic",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}}}}}}
				j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
				if err := c.Create(ctx, pod); err != nil {
					t.Fatal(err)
				}
				if err := c.Status().Update(ctx, &j); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
		t.Fatalf("no job %s", prefix)
	}
	for got := step(); got.Status.Step != stepLookup || len(got.Status.Lost) == 0; got = step() {
		if got.Status.Phase == cellv1.RunFailed {
			t.Fatalf("failed: %q", got.Status.Message)
		}
		// The App reconciler hands the app over once the restore holds it.
		if got.Status.Phase == cellv1.RunRunning {
			var a cellv1.App
			if err := c.Get(ctx, client.ObjectKey{Name: "keel"}, &a); err != nil {
				t.Fatal(err)
			}
			a.Status.PausedBy = rs.Name
			if err := c.Status().Update(ctx, &a); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(running), &cellv1.Backup{}); !apierrors.IsNotFound(err) {
		t.Errorf("the backup holding the app stays: %v", err)
	}
	got := step()
	var names []string
	for _, l := range got.Status.Lost {
		names = append(names, l.Name)
	}
	if slices.Sort(names); !slices.Equal(names, []string{"files", "uploads"}) {
		t.Fatalf("lost: %v", names)
	}
	setGone := func(data map[string]string) {
		t.Helper()
		if err := c.Get(ctx, client.ObjectKeyFromObject(gone), gone); err != nil {
			t.Fatal(err)
		}
		gone.Data = data
		if err := c.Update(ctx, gone); err != nil {
			t.Fatal(err)
		}
	}
	setGone(map[string]string{"m2": "1 alice", "m1": "5 bob"})
	var lookup batchv1.Job
	for i := 0; c.Get(ctx, client.ObjectKey{Namespace: ns, Name: jobName("lookup", rs.Name)}, &lookup) != nil; i++ {
		if i == 5 {
			t.Fatal("no lookup job")
		}
		step()
	}
	if env := lookup.Spec.Template.Spec.Containers[0].Env; !slices.Contains(env, corev1.EnvVar{Name: "SNAPSHOT", Value: "snap1"}) {
		t.Errorf("lookup env: %v", env)
	}
	complete("lookup", `[{"id":"snap1","tags":["backup=keel-weekly","claims=recorded","claim=files","claim=cache"]}]`)
	for i := 0; got.Status.Step != stepVolumes; i++ {
		if got = step(); got.Status.Phase != cellv1.RunRunning || i == 20 {
			t.Fatalf("before the volumes: %s %q", got.Status.Phase, got.Status.Message)
		}
	}
	for _, j := range []*batchv1.Job{stuck, finished, warm} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(j), &batchv1.Job{}); !apierrors.IsNotFound(err) {
			t.Errorf("job %s mounting a lost volume stays: %v", j.Name, err)
		}
	}
	setGone(map[string]string{"m2": "1 alice"})
	var job batchv1.Job
	for i := 0; c.Get(ctx, client.ObjectKey{Namespace: ns, Name: jobName("restore", rs.Name)}, &job) != nil; i++ {
		if i == 5 {
			t.Fatalf("no restore job: %q", got.Status.Message)
		}
		got = step()
	}
	var made corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "files"}, &made); err != nil {
		t.Fatal(err)
	}
	if made.UID == files.UID || made.Spec.VolumeName != "" || made.Labels["app"] != "keel" || len(made.OwnerReferences) != 1 || made.OwnerReferences[0].UID != "sts-uid" || made.OwnerReferences[0].BlockOwnerDeletion != nil ||
		len(made.Annotations) != 1 || made.Annotations["helm.sh/resource-policy"] != "keep" {
		t.Errorf("made again: %+v", made.ObjectMeta)
	}
	var cache corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "cache"}, &cache); err != nil || cache.UID != "cache-uid" {
		t.Errorf("a volume that was not lost was replaced: %v", err)
	}
	if env := job.Spec.Template.Spec.Containers[0].Env; !slices.Contains(env, corev1.EnvVar{Name: "CLAIMS", Value: "files"}) {
		t.Errorf("restore job env: %v", env)
	}
	complete("restore", "[]")
	for got = step(); got.Status.Step != stepStart; got = step() {
	}
	var a cellv1.App
	if err := c.Get(ctx, client.ObjectKey{Name: "keel"}, &a); err != nil {
		t.Fatal(err)
	}
	a.Status.PausedBy = ""
	if err := c.Status().Update(ctx, &a); err != nil {
		t.Fatal(err)
	}
	got = step()
	if want := "moved off m2: restored files from keel-weekly; uploads had no backup and started empty"; got.Status.Phase != cellv1.RunCompleted || got.Status.Message != want {
		t.Errorf("done: %s %q", got.Status.Phase, got.Status.Message)
	}
}

// An app that lost nothing with the machine has nothing to restore.
func TestRestoreMoveWithNothingLost(t *testing.T) {
	rs := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-keel-1"}, Spec: cellv1.RestoreSpec{App: "keel", Machine: "m2"}}
	recorded := func(objs ...client.Object) bool {
		t.Helper()
		r := &RestoreReconciler{Client: fakeClient(k8s.Scheme(), append(objs, claim("app-keel", "files", "pv-files", nil))...)}
		lost, err := r.recordLost(context.Background(), rs.DeepCopy(), "app-keel")
		if err != nil {
			t.Fatal(err)
		}
		return lost
	}
	if recorded(declared("m2", "1"), replica("pv-files", "m1", "")) {
		t.Error("lost a volume on another machine")
	}
	// A machine back before the move lost nothing, though its copy is its only one.
	back := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "m2"},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	if recorded(declared("m2", "1"), replica("pv-files", "m2", ""), back) {
		t.Error("lost a volume on a machine back")
	}
	// A queued move whose declaration was taken back, or replaced by a
	// later one, records nothing: the machine may be down for a reboot.
	if recorded(replica("pv-files", "m2", "")) || recorded(declared("m2", "2"), replica("pv-files", "m2", "")) {
		t.Error("a move recorded losses without its declaration")
	}
	if !recorded(declared("m2", "1"), replica("pv-files", "m2", "")) {
		t.Error("the declared machine's volume was not recorded")
	}
}

// An app that lost its files and its database with two machines declared
// gone one after the other: the move off the first restores the files and,
// at the start, hands over to the move off the second, which takes over
// what the first recorded and adds the database.
func TestRestoreMoveHandsOverAcrossMachines(t *testing.T) {
	ctx := context.Background()
	ns := "app-keel"
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "keel", UID: "keel-uid", Generation: 2},
		Spec:   cellv1.AppSpec{Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "files"}}}},
		Status: cellv1.AppStatus{WorkloadGeneration: 1, Conditions: []metav1.Condition{{Type: condWorkload, Status: metav1.ConditionTrue}}}}
	first := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-keel-1", Finalizers: []string{restoreFinalizer}},
		Spec: cellv1.RestoreSpec{App: "keel", Backup: "latest", Machine: "m2"},
		Status: cellv1.RestoreStatus{Phase: cellv1.RunRunning, Step: stepStart, AppUID: "keel-uid",
			Lost:     []cellv1.LostClaim{{Name: "files", UID: "files-uid"}},
			Resolved: &cellv1.ResolvedBackup{Backup: "keel-weekly", VolumesSnapshot: "snap1", Claims: []string{"files"}, ClaimsRecorded: true},
			Replicas: map[string]int32{"Deployment/keel": 2}}}
	both := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MachinesGone},
		Data: map[string]string{"m2": "1 alice", "m3": "3 alice"}}
	c := fakeClient(k8s.Scheme(), app, first, both, claim(ns, "files", "pv-new", nil), replica("pv-new", "m1", ""),
		claim(ns, "keel-db-1", "pv-db", map[string]string{"cnpg.io/cluster": "keel-db"}), replica("pv-db", "m3", ""),
		longhornCell())
	withTarget(t, c, app)
	r := &RestoreReconciler{Client: c}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(first)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(first), first); err != nil {
		t.Fatal(err)
	}
	if want := "the app also lost keel-db-1 with m3, which is declared gone: the move off it goes on from here"; first.Status.Phase != cellv1.RunFailed ||
		!strings.HasSuffix(first.Status.Message, want) {
		t.Fatalf("first: %s %q", first.Status.Phase, first.Status.Message)
	}
	next := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-keel-3"}, Spec: cellv1.RestoreSpec{App: "keel", Machine: "m3"},
		Status: cellv1.RestoreStatus{AppUID: "keel-uid"}}
	lost, err := r.recordLost(ctx, next, ns)
	if err != nil || !lost {
		t.Fatalf("lost %v: %v", lost, err)
	}
	if len(next.Status.Lost) != 1 || next.Status.Lost[0].Name != "files" || !next.Status.LostDatabase ||
		next.Status.Resolved != nil || next.Status.Replicas["Deployment/keel"] != 2 {
		t.Errorf("not taken over: %+v", next.Status)
	}
}

// Without a backup target a move runs no job: the lost volumes start empty.
// A lost database without a backup fails before the app is touched.
func TestRestoreMoveWithoutBackup(t *testing.T) {
	ctx := context.Background()
	ns := "app-keel"
	objects := func(lost *corev1.PersistentVolumeClaim) (*cellv1.Restore, client.Client) {
		app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "keel"},
			Spec:   cellv1.AppSpec{Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "files"}}}},
			Status: cellv1.AppStatus{Conditions: []metav1.Condition{{Type: condWorkload, Status: metav1.ConditionTrue}}}}
		rs := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-keel-1", Finalizers: []string{restoreFinalizer}},
			Spec: cellv1.RestoreSpec{App: "keel", Backup: "latest", Machine: "m2"}}
		return rs, fakeClient(k8s.Scheme(), app, rs, declared("m2", "1"), longhornCell(), lost, replica(lost.Spec.VolumeName, "m2", ""))
	}
	run := func(rs *cellv1.Restore, c client.Client) *cellv1.Restore {
		t.Helper()
		r := &RestoreReconciler{Client: c}
		for range 30 {
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}); err != nil {
				t.Fatal(err)
			}
			var got cellv1.Restore
			if err := c.Get(ctx, client.ObjectKeyFromObject(rs), &got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase == cellv1.RunCompleted || got.Status.Phase == cellv1.RunFailed {
				return &got
			}
			// The App reconciler hands the app over and takes it back.
			var a cellv1.App
			if err := c.Get(ctx, client.ObjectKey{Name: "keel"}, &a); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]string{true: rs.Name}[got.Status.Phase == cellv1.RunRunning && got.Status.Step != stepStart]; a.Status.PausedBy != want {
				a.Status.PausedBy = want
				if err := c.Status().Update(ctx, &a); err != nil {
					t.Fatal(err)
				}
			}
		}
		t.Fatal("the move did not end")
		return nil
	}
	rs, c := objects(claim(ns, "files", "pv-files", nil))
	got := run(rs, c)
	if want := "moved off m2; files had no backup and started empty"; got.Status.Phase != cellv1.RunCompleted || got.Status.Message != want {
		t.Errorf("done: %s %q", got.Status.Phase, got.Status.Message)
	}
	var jobs batchv1.JobList
	if err := c.List(ctx, &jobs, client.InNamespace(ns)); err != nil || len(jobs.Items) != 0 {
		t.Errorf("jobs: %d %v", len(jobs.Items), err)
	}
	var made corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "files"}, &made); err != nil || made.UID == "files-uid" {
		t.Errorf("files not made again: %v", err)
	}

	// A backup of an earlier installation of the same name is not this
	// app's data: the lost volume starts empty all the same.
	born := metav1.Unix(1764000000, 0)
	reborn := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "keel", CreationTimestamp: born},
		Spec:   cellv1.AppSpec{Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "files"}}}},
		Status: cellv1.AppStatus{Conditions: []metav1.Condition{{Type: condWorkload, Status: metav1.ConditionTrue}}}}
	old := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "keel-old", CreationTimestamp: metav1.Unix(1763000000, 0)},
		Spec: cellv1.BackupSpec{App: "keel"}, Status: cellv1.BackupStatus{Phase: cellv1.RunCompleted, CompletedAt: ptr(metav1.Unix(1763000100, 0))}}
	rs = &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-keel-2", CreationTimestamp: metav1.Unix(1764000100, 0), Finalizers: []string{restoreFinalizer}},
		Spec: cellv1.RestoreSpec{App: "keel", Backup: "latest", Machine: "m2"}}
	c = fakeClient(k8s.Scheme(), reborn, rs, declared("m2", "2"), longhornCell(), old, claim(ns, "files", "pv-files", nil), replica("pv-files", "m2", ""))
	withTarget(t, c, reborn)
	got = run(rs, c)
	if want := "moved off m2; files had no backup and started empty"; got.Status.Phase != cellv1.RunCompleted || got.Status.Message != want {
		t.Errorf("earlier installation's backup: %s %q", got.Status.Phase, got.Status.Message)
	}

	rs, c = objects(claim(ns, "keel-db-1", "pv-db", map[string]string{"cnpg.io/cluster": "keel-db"}))
	got = run(rs, c)
	if want := "the database was lost with m2 and no backup has it"; got.Status.Phase != cellv1.RunFailed || got.Status.Message != want {
		t.Errorf("lost database: %s %q", got.Status.Phase, got.Status.Message)
	}
	var db corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "keel-db-1"}, &db); err != nil || db.UID != "keel-db-1-uid" {
		t.Errorf("the database's claim was touched: %v", err)
	}
}

// Declared gone again, a move goes on from what the failed one recorded:
// its backup, the volumes it made again (kept as they are) and the app's
// workloads as they were before it stopped them.
func TestRestoreRetriesFailedMove(t *testing.T) {
	ctx := context.Background()
	ns := "app-keel"
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "keel", UID: "keel-uid"},
		Spec:   cellv1.AppSpec{Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "files"}}}},
		Status: cellv1.AppStatus{Conditions: []metav1.Condition{{Type: condWorkload, Status: metav1.ConditionTrue}}}}
	failed := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-keel-1"}, Spec: cellv1.RestoreSpec{App: "keel", Machine: "m2"},
		Status: cellv1.RestoreStatus{Phase: cellv1.RunFailed, AppUID: "keel-uid", Lost: []cellv1.LostClaim{{Name: "files", UID: "files-uid"}},
			Resolved: &cellv1.ResolvedBackup{Backup: "keel-weekly", VolumesSnapshot: "snap1", Claims: []string{"files"}, ClaimsRecorded: true},
			Replicas: map[string]int32{"Deployment/keel": 2}}}
	rs := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-keel-2", Finalizers: []string{restoreFinalizer}},
		Spec: cellv1.RestoreSpec{App: "keel", Backup: "latest", Machine: "m2"}}
	made := claim(ns, "files", "pv-new", nil)
	made.UID = "files-new"
	// The database's claim is still on the machine: the failed move did
	// not get to it. The retry takes over what that one recorded all the same.
	failed.Status.LostDatabase = true
	failed.Status.Resolved.Database = &cellv1.DatabaseBackup{ServerName: "keel-db", BackupID: "b1"}
	// An unfinished job of the app may wait for the lost database: it goes.
	migrate := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "migrate"}}
	c := fakeClient(k8s.Scheme(), app, failed, rs, declared("m2", "2"), longhornCell(), made, migrate, replica("pv-new", "m1", ""),
		claim(ns, "keel-db-1", "pv-db", map[string]string{"cnpg.io/cluster": "keel-db"}), replica("pv-db", "m2", ""))
	withTarget(t, c, app)
	r := &RestoreReconciler{Client: c}
	var job batchv1.Job
	for i := 0; c.Get(ctx, client.ObjectKey{Namespace: ns, Name: jobName("restore", rs.Name)}, &job) != nil; i++ {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}); err != nil {
			t.Fatal(err)
		}
		var got cellv1.Restore
		if err := c.Get(ctx, client.ObjectKeyFromObject(rs), &got); err != nil {
			t.Fatal(err)
		}
		if i == 30 || got.Status.Phase == cellv1.RunFailed || got.Status.Phase == cellv1.RunCompleted {
			t.Fatalf("no restore job: %s %q", got.Status.Phase, got.Status.Message)
		}
		var a cellv1.App
		if err := c.Get(ctx, client.ObjectKey{Name: "keel"}, &a); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase == cellv1.RunRunning && a.Status.PausedBy != rs.Name {
			a.Status.PausedBy = rs.Name
			if err := c.Status().Update(ctx, &a); err != nil {
				t.Fatal(err)
			}
		}
	}
	var got cellv1.Restore
	if err := c.Get(ctx, client.ObjectKeyFromObject(rs), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Replicas["Deployment/keel"] != 2 || got.Status.Resolved == nil || got.Status.Resolved.Backup != "keel-weekly" {
		t.Errorf("not taken over: %+v", got.Status)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: jobName("lookup", rs.Name)}, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Errorf("looked the backup up again: %v", err)
	}
	if env := job.Spec.Template.Spec.Containers[0].Env; !slices.Contains(env, corev1.EnvVar{Name: "SNAPSHOT", Value: "snap1"}) ||
		!slices.Contains(env, corev1.EnvVar{Name: "CLAIMS", Value: "files"}) {
		t.Errorf("restore job env: %v", env)
	}
	var files corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "files"}, &files); err != nil || files.UID != "files-new" {
		t.Errorf("the volume made again was replaced: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(migrate), &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Errorf("the app's job waiting for the lost database stays: %v", err)
	}

	// A restore that gets no pod running (no room on the machines left)
	// fails the move after a while.
	now := time.Now()
	r.Now = func() time.Time { return now }
	job.Status.StartTime = ptr(metav1.NewTime(now.Add(-moveStartWait + time.Minute)))
	if err := c.Status().Update(ctx, &job); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(rs), &got); err != nil || got.Status.Phase != cellv1.RunRunning {
		t.Fatalf("before the wait is up: %s %q %v", got.Status.Phase, got.Status.Message, err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}); err != nil {
		t.Fatal(err)
	}
	want := "volumes: the restore of files did not start within 30m0s (no room on the machines left?); they stay empty and the app stopped until the move is retried: declare m2 gone again"
	if err := c.Get(ctx, client.ObjectKeyFromObject(rs), &got); err != nil || got.Status.Phase != cellv1.RunFailed || got.Status.Message != want {
		t.Fatalf("after the wait: %s %q %v", got.Status.Phase, got.Status.Message, err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(&job), &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Errorf("the restore job that never started stays: %v", err)
	}
}

// A move ends the hold of a failed move off its machine (E-229); one that
// lost nothing, or a move off another machine, ends no hold, and none ends
// the hold of a restore that failed halfway.
func TestMoveEndsOnlyItsHold(t *testing.T) {
	ctx := context.Background()
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "tern"}}
	at := func(s int64) *metav1.Time { return ptr(metav1.Unix(s, 0)) }
	restore := func(name, machine string, phase cellv1.RunPhase, ended int64, lost bool) *cellv1.Restore {
		rs := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cellv1.RestoreSpec{App: "tern", Machine: machine},
			Status: cellv1.RestoreStatus{Phase: phase, Step: stepVolumes, CompletedAt: at(ended)}}
		if lost {
			rs.Status.Lost = []cellv1.LostClaim{{Name: "files"}}
		}
		return rs
	}
	for _, tc := range []struct {
		name string
		objs []*cellv1.Restore
		held bool
	}{
		{"retried", []*cellv1.Restore{restore("m-1", "m2", cellv1.RunFailed, 100, true), restore("m-2", "m2", cellv1.RunCompleted, 200, true)}, false},
		{"nothing lost", []*cellv1.Restore{restore("m-1", "m2", cellv1.RunFailed, 100, true), restore("m-2", "m2", cellv1.RunCompleted, 200, false)}, true},
		{"other machine", []*cellv1.Restore{restore("m-1", "m2", cellv1.RunFailed, 100, true), restore("m-2", "m3", cellv1.RunCompleted, 200, true)}, true},
		{"half restored", []*cellv1.Restore{restore("r-1", "", cellv1.RunFailed, 100, false), restore("m-2", "m2", cellv1.RunCompleted, 200, true)}, true},
		{"restored", []*cellv1.Restore{restore("m-1", "m2", cellv1.RunFailed, 100, true), restore("r-2", "", cellv1.RunCompleted, 200, false)}, false},
	} {
		objs := []client.Object{}
		for _, rs := range tc.objs {
			objs = append(objs, rs)
		}
		c := fakeClient(k8s.Scheme(), objs...)
		ar := &AppReconciler{Client: c}
		act, err := ar.activity(ctx, app)
		if err != nil || act.paused != tc.held {
			t.Errorf("%s: held %v, want %v (%s) %v", tc.name, act.paused, tc.held, act.reason, err)
		}
		// A move about to complete starts the app only if nothing holds it then.
		last := tc.objs[len(tc.objs)-1]
		if last.Spec.Machine == "" {
			continue
		}
		running := last.DeepCopy()
		running.Status.Phase, running.Status.Step, running.Status.CompletedAt = cellv1.RunRunning, stepStart, nil
		if err := c.Status().Update(ctx, running); err != nil {
			t.Fatal(err)
		}
		r := &RestoreReconciler{Client: c, Now: func() time.Time { return time.Unix(200, 0) }}
		held, err := r.stillHeld(ctx, running, app)
		if err != nil || (held != "") != tc.held {
			t.Errorf("%s: a completing move is held by %q: %v", tc.name, held, err)
		}
		// The App reconciler takes the app back only if the move starts it.
		ar.Now = r.Now
		act, err = ar.activity(ctx, app)
		if err != nil || act.restoring == tc.held || act.paused != tc.held {
			t.Errorf("%s: a completing move hands the app back %v, keeps it paused %v, want held %v: %v", tc.name, act.restoring, act.paused, tc.held, err)
		}
	}
}

// A change whose backup waits for the app gives way to the app's move off a
// machine declared gone: its backup is cancelled and nothing changed.
func TestChangeGivesWayToMove(t *testing.T) {
	ctx := context.Background()
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "teal", UID: "teal-uid", Annotations: map[string]string{lockKey: "ChangeRequest/update-teal"}},
		Spec: cellv1.AppSpec{Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "files"}}}}}
	cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "update-teal", UID: "cr-uid", Finalizers: []string{changeFinalizer}},
		Spec: cellv1.ChangeRequestSpec{App: "teal", Patch: rawJSON(t, map[string]string{"version": "2"}),
			Approval: cellv1.Approval{Required: true, Decision: "Approved", By: "admin"}},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRunning, Backup: "update-teal-pre", AppUID: "teal-uid"}}
	pre := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "update-teal-pre", Labels: map[string]string{labelRun: "cr-uid"}, Finalizers: []string{backupFinalizer}},
		Spec: cellv1.BackupSpec{App: "teal", Reason: "pre-change"}, Status: cellv1.BackupStatus{Phase: cellv1.RunRunning}}
	c := fakeClient(k8s.Scheme(), app, cr, pre)
	r := &ChangeReconciler{Client: c}
	step := func() *cellv1.ChangeRequest {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cr)}); err != nil {
			t.Fatal(err)
		}
		var got cellv1.ChangeRequest
		if err := c.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
			t.Fatal(err)
		}
		return &got
	}
	if got := step(); got.Status.Phase != cellv1.RunRunning || got.Status.Message != "backing up" {
		t.Fatalf("before the move: %s %q", got.Status.Phase, got.Status.Message)
	}
	if err := c.Create(ctx, &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-teal-1"},
		Spec: cellv1.RestoreSpec{App: "teal", Backup: "latest", Machine: "m2"}}); err != nil {
		t.Fatal(err)
	}
	// A move whose declaration no longer stands moves nothing: the change goes on.
	if got := step(); got.Status.Phase != cellv1.RunRunning || got.Status.Message != "backing up" {
		t.Fatalf("with a stale move: %s %q", got.Status.Phase, got.Status.Message)
	}
	if err := c.Create(ctx, declared("m2", "1")); err != nil {
		t.Fatal(err)
	}
	// The backup's controller ends it once its job stopped; meanwhile the
	// change waits and does not make its backup again.
	for range 2 {
		if got := step(); got.Status.Phase != cellv1.RunRunning || !strings.HasPrefix(got.Status.Message, "stopping backup update-teal-pre") {
			t.Fatalf("while the backup stops: %s %q", got.Status.Phase, got.Status.Message)
		}
	}
	var b cellv1.Backup
	if err := c.Get(ctx, client.ObjectKey{Name: "update-teal-pre"}, &b); err != nil || b.DeletionTimestamp.IsZero() {
		t.Fatalf("the change's backup is not cancelled: %v", err)
	}
	b.Finalizers = nil
	if err := c.Update(ctx, &b); err != nil {
		t.Fatal(err)
	}
	if got := step(); got.Status.Phase != cellv1.RunFailed || got.Status.Message != "app teal moves off m2, which is gone; nothing changed" {
		t.Fatalf("with the move waiting: %s %q", got.Status.Phase, got.Status.Message)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "update-teal-pre"}, &cellv1.Backup{}); !apierrors.IsNotFound(err) {
		t.Errorf("the change's backup was made again: %v", err)
	}
	var a cellv1.App
	if err := c.Get(ctx, client.ObjectKey{Name: "teal"}, &a); err != nil || a.Annotations[lockKey] != "" {
		t.Errorf("the app stays held: %v %v", a.Annotations, err)
	}

	// A change restoring a backup keeps the app while its restore runs.
	app = &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "teal", UID: "teal-uid", Annotations: map[string]string{lockKey: "ChangeRequest/restore-teal"}},
		Spec: cellv1.AppSpec{Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "files"}}}}}
	cr = &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "restore-teal", UID: "cr2-uid", Finalizers: []string{changeFinalizer}},
		Spec: cellv1.ChangeRequestSpec{App: "teal", Action: actionRestore, Backup: "teal-old",
			Approval: cellv1.Approval{Required: true, Decision: "Approved", By: "admin"}},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRunning, Backup: "restore-teal-pre", AppUID: "teal-uid", Restore: "restore-teal-restore"}}
	pre = &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "restore-teal-pre", Labels: map[string]string{labelRun: "cr2-uid"}},
		Spec: cellv1.BackupSpec{App: "teal", Reason: "pre-change"}, Status: cellv1.BackupStatus{Phase: cellv1.RunCompleted}}
	child := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "restore-teal-restore", Labels: map[string]string{labelRun: "cr2-uid"}},
		Spec:   cellv1.RestoreSpec{App: "teal", Backup: "teal-old", Change: "restore-teal"},
		Status: cellv1.RestoreStatus{Phase: cellv1.RunRunning, Step: stepVolumes}}
	c = fakeClient(k8s.Scheme(), app, cr, pre, child, declared("m2", "1"), &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-teal-1"},
		Spec: cellv1.RestoreSpec{App: "teal", Backup: "latest", Machine: "m2"}})
	r = &ChangeReconciler{Client: c}
	if got := step(); got.Status.Phase != cellv1.RunRunning || got.Status.Message != "restoring backup teal-old" {
		t.Errorf("restore change: %s %q", got.Status.Phase, got.Status.Message)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "teal"}, &a); err != nil || a.Annotations[lockKey] != "ChangeRequest/restore-teal" {
		t.Errorf("the restore change let go of the app: %v %v", a.Annotations, err)
	}

	// A rollback that restored its data does not hold the app for its
	// health while a move waits.
	app = &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "teal", UID: "teal-uid", Annotations: map[string]string{lockKey: "ChangeRequest/update-teal"}},
		Spec: cellv1.AppSpec{Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "files"}}}}}
	cr = &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "update-teal", UID: "cr-uid", Finalizers: []string{changeFinalizer}},
		Spec: cellv1.ChangeRequestSpec{App: "teal", Patch: rawJSON(t, map[string]string{"version": "2"}),
			Approval: cellv1.Approval{Required: true, Decision: "Approved", By: "admin"}},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRunning, Backup: "update-teal-pre", AppUID: "teal-uid", AppliedGeneration: 2,
			PreviousSpec: rawJSON(t, app.Spec), Restore: "update-teal-rollback", Message: "unhealthy, rolling back"}}
	child = &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "update-teal-rollback", Labels: map[string]string{labelRun: "cr-uid"}},
		Spec:   cellv1.RestoreSpec{App: "teal", Backup: "update-teal-pre", Change: "update-teal"},
		Status: cellv1.RestoreStatus{Phase: cellv1.RunCompleted}}
	c = fakeClient(k8s.Scheme(), app, cr, child, &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-teal-1"},
		Spec: cellv1.RestoreSpec{App: "teal", Backup: "latest", Machine: "m2"}})
	r = &ChangeReconciler{Client: c}
	if got := step(); got.Status.Phase != cellv1.RunRunning {
		t.Fatalf("rollback with a stale move: %s %q", got.Status.Phase, got.Status.Message)
	}
	if err := c.Create(ctx, declared("m2", "1")); err != nil {
		t.Fatal(err)
	}
	if got := step(); got.Status.Phase != cellv1.RunFailed || got.Status.Message != "unhealthy, rolling back; app teal moves off m2, which is gone" {
		t.Fatalf("rollback with the move waiting: %s %q", got.Status.Phase, got.Status.Message)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "teal"}, &a); err != nil || a.Annotations[lockKey] != "" {
		t.Errorf("the rollback holds the app: %v %v", a.Annotations, err)
	}
}

// A restore whose volume was lost with a machine declared gone gives way to
// the app's move: its job never mounts the volume, so it fails and stops it.
func TestRestoreGivesWayToMove(t *testing.T) {
	ctx := context.Background()
	ns := "app-wren"
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wren", UID: "wren-uid"},
		Spec: cellv1.AppSpec{Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "files"}}}}}
	rs := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "update-wren-rollback", Finalizers: []string{restoreFinalizer}},
		Spec: cellv1.RestoreSpec{App: "wren"},
		Status: cellv1.RestoreStatus{Phase: cellv1.RunRunning, Step: stepVolumes, AppUID: "wren-uid",
			Resolved: &cellv1.ResolvedBackup{Backup: "wren-daily", VolumesSnapshot: "snap1", Claims: []string{"files"}, ClaimsRecorded: true}}}
	down := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "m2"}, Status: corev1.NodeStatus{
		Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}}}
	c := fakeClient(k8s.Scheme(), app, rs, claim(ns, "files", "pv-a", nil), replica("pv-a", "m2", ""), down,
		longhornCell())
	withTarget(t, c, app)
	r := &RestoreReconciler{Client: c}
	step := func() *cellv1.Restore {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}); err != nil {
			t.Fatal(err)
		}
		var got cellv1.Restore
		if err := c.Get(ctx, client.ObjectKeyFromObject(rs), &got); err != nil {
			t.Fatal(err)
		}
		return got.DeepCopy()
	}
	job := client.ObjectKey{Namespace: ns, Name: jobName("restore", rs.Name)}
	// The machine is down but not declared gone: the restore waits.
	for range 3 {
		if got := step(); got.Status.Phase != cellv1.RunRunning {
			t.Fatalf("before the declaration: %s %q", got.Status.Phase, got.Status.Message)
		}
	}
	if err := c.Get(ctx, job, &batchv1.Job{}); err != nil {
		t.Fatalf("no restore job: %v", err)
	}
	if err := c.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MachinesGone},
		Data: map[string]string{"m2": "1764752400 alice"}}); err != nil {
		t.Fatal(err)
	}
	want := "volumes: files were lost with m2, which is declared gone; the app moves off it and stays stopped until a restore succeeds"
	if got := step(); got.Status.Phase != cellv1.RunFailed || got.Status.Message != want {
		t.Errorf("declared gone: %s %q", got.Status.Phase, got.Status.Message)
	}
	if err := c.Get(ctx, job, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Errorf("the restore job stays: %v", err)
	}

	// A restore that waits in its stop for a job of the app that needs the
	// lost volume gives way too, before it touched data.
	stopping := &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "restore-wren-2", Finalizers: []string{restoreFinalizer}},
		Spec:   cellv1.RestoreSpec{App: "wren"},
		Status: cellv1.RestoreStatus{Phase: cellv1.RunRunning, Step: stepStop, AppUID: "wren-uid"}}
	if err := c.Create(ctx, stopping); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(ctx, stopping); err != nil {
		t.Fatal(err)
	}
	var paused cellv1.App
	if err := c.Get(ctx, client.ObjectKeyFromObject(app), &paused); err != nil {
		t.Fatal(err)
	}
	paused.Status.PausedBy = stopping.Name
	if err := c.Status().Update(ctx, &paused); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "import"}, Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "d", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "files"}}}}}}}}); err != nil {
		t.Fatal(err)
	}
	rs = stopping
	want = "volumes: files were lost with m2, which is declared gone; the app moves off it from its backup"
	if got := step(); got.Status.Phase != cellv1.RunFailed || got.Status.Message != want {
		t.Errorf("stopping: %s %q", got.Status.Phase, got.Status.Message)
	}
}

// A restore keeps the claims of a StatefulSet that deletes them when scaled
// down while it holds it at zero, and sets its policy back on start.
func TestRestoreKeepsScaledDownClaims(t *testing.T) {
	ctx := context.Background()
	ns := "app-kite"
	set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "kite"},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr(int32(1)), PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
			WhenDeleted: appsv1.DeletePersistentVolumeClaimRetentionPolicyType, WhenScaled: appsv1.DeletePersistentVolumeClaimRetentionPolicyType}}}
	c := fakeClient(k8s.Scheme(), set)
	r := &RestoreReconciler{Client: c}
	get := func() *appsv1.StatefulSet {
		t.Helper()
		var got appsv1.StatefulSet
		if err := c.Get(ctx, client.ObjectKeyFromObject(set), &got); err != nil {
			t.Fatal(err)
		}
		return &got
	}
	recorded := map[string]int32{"StatefulSet/kite": 1}
	for range 2 {
		if err := r.scale(ctx, ns, recorded, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	got := get()
	if p := got.Spec.PersistentVolumeClaimRetentionPolicy; *got.Spec.Replicas != 0 || p.WhenScaled != appsv1.RetainPersistentVolumeClaimRetentionPolicyType ||
		p.WhenDeleted != appsv1.DeletePersistentVolumeClaimRetentionPolicyType || got.Annotations[annWhenScaled] != "Delete" {
		t.Errorf("stopped: %d %+v %v", *got.Spec.Replicas, p, got.Annotations)
	}
	if err := r.scale(ctx, ns, recorded, false, map[string]string{"StatefulSet/kite": "1"}); err != nil {
		t.Fatal(err)
	}
	got = get()
	if p := got.Spec.PersistentVolumeClaimRetentionPolicy; *got.Spec.Replicas != 1 || p.WhenScaled != appsv1.DeletePersistentVolumeClaimRetentionPolicyType ||
		got.Annotations[annWhenScaled] != "" {
		t.Errorf("started: %d %+v %v", *got.Spec.Replicas, p, got.Annotations)
	}
}

// A move does not wait on what waits on it: it cancels the app's running
// backup before a target switch (which waits for that backup) holds it,
// and it waits for a ready machine the app's images run on.
func TestRestoreMoveWaitsOnlyForWhatCanCome(t *testing.T) {
	ctx := context.Background()
	work := cellv1.AppStatus{Conditions: []metav1.Condition{{Type: condWorkload, Status: metav1.ConditionTrue}}}
	reconcile := func(c client.Client, rs *cellv1.Restore) *cellv1.Restore {
		t.Helper()
		r := &RestoreReconciler{Client: c}
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}); err != nil {
			t.Fatal(err)
		}
		var got cellv1.Restore
		if err := c.Get(ctx, client.ObjectKeyFromObject(rs), &got); err != nil {
			t.Fatal(err)
		}
		return &got
	}
	restore := func() *cellv1.Restore {
		return &cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: "moved-ibis-1", Finalizers: []string{restoreFinalizer}},
			Spec: cellv1.RestoreSpec{App: "ibis", Backup: "latest", Machine: "m2"}}
	}

	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "ibis", Annotations: map[string]string{lockKey: "Backup/ibis-nightly"}},
		Spec: cellv1.AppSpec{Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "files"}}}}, Status: work}
	running := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "ibis-nightly"}, Spec: cellv1.BackupSpec{App: "ibis"},
		Status: cellv1.BackupStatus{Phase: cellv1.RunRunning}}
	lock := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: gatewayLock},
		Data: map[string]string{lockUsers: `["backup/ibis-nightly"]`, lockSwitching: "req-1"}}
	// A move whose declaration no longer stands touches nothing.
	rs := restore()
	c := fakeClient(k8s.Scheme(), app, running, lock, rs, declared("m2", "2"))
	if got := reconcile(c, rs); got.Status.Phase != cellv1.RunCompleted || !strings.HasPrefix(got.Status.Message, "nothing was moved") {
		t.Errorf("stale: %s %q", got.Status.Phase, got.Status.Message)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(running), &cellv1.Backup{}); err != nil {
		t.Errorf("a stale move cancelled the backup: %v", err)
	}

	rs = restore()
	c = fakeClient(k8s.Scheme(), app, running, lock, rs, declared("m2", "1"))
	if got := reconcile(c, rs); got.Status.Phase != cellv1.RunPending || got.Status.Message != waitingForSwitch {
		t.Errorf("while switching: %s %q", got.Status.Phase, got.Status.Message)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(running), &cellv1.Backup{}); !apierrors.IsNotFound(err) {
		t.Errorf("the backup the switch waits for still runs: %v", err)
	}

	arm := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "ibis"},
		Spec: cellv1.AppSpec{Architectures: []cellv1.Architecture{"arm64"}, Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "files"}}}}, Status: work}
	machine := func(name, arch string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelArchStable: arch}},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	}
	rs = restore()
	c = fakeClient(k8s.Scheme(), arm, rs, declared("m2", "1"), machine("m1", "amd64"))
	if got := reconcile(c, rs); got.Status.Phase != cellv1.RunPending || got.Status.Message != "waiting for a ready machine the app may run on (its architecture, site and trust) to move to" {
		t.Errorf("no arm64 machine: %s %q", got.Status.Phase, got.Status.Message)
	}
	if err := c.Create(ctx, machine("m3", "arm64")); err != nil {
		t.Fatal(err)
	}
	if got := reconcile(c, rs); got.Status.Phase != cellv1.RunRunning {
		t.Errorf("with an arm64 machine: %s %q", got.Status.Phase, got.Status.Message)
	}
}

// A failed move stays the one to retry until a restore repairs it: moves
// that recorded nothing (their declaration no longer stood) do not count.
func TestFailedMoveSkipsMovesThatRecordedNothing(t *testing.T) {
	move := func(name string, at int64, phase cellv1.RunPhase, lost bool) cellv1.Restore {
		rs := cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.Unix(at, 0)},
			Spec: cellv1.RestoreSpec{App: "keel", Machine: "m2"}, Status: cellv1.RestoreStatus{Phase: phase, AppUID: "keel-uid"}}
		if lost {
			rs.Status.Lost = []cellv1.LostClaim{{Name: "files"}}
		}
		return rs
	}
	restores := []cellv1.Restore{move("moved-keel-1", 1, cellv1.RunFailed, true), move("moved-keel-2", 2, cellv1.RunCompleted, false),
		move("moved-keel-3", 3, cellv1.RunPending, false)}
	if got := failedMove(restores, "keel", "keel-uid", ""); got == nil || got.Name != "moved-keel-1" {
		t.Errorf("failed move hidden: %v", got)
	}
	manual := func(name string, at int64, step string) cellv1.Restore {
		return cellv1.Restore{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.Unix(at, 0)},
			Spec: cellv1.RestoreSpec{App: "keel"}, Status: cellv1.RestoreStatus{Phase: cellv1.RunFailed, Step: step, AppUID: "keel-uid"}}
	}
	if got := failedMove(append(restores, manual("restore-keel-1", 4, stepLookup)), "keel", "keel-uid", ""); got == nil || got.Name != "moved-keel-1" {
		t.Errorf("failed move hidden by a restore that touched no data: %v", got)
	}
	if got := failedMove(append(restores, manual("restore-keel-1", 4, stepVolumes)), "keel", "keel-uid", ""); got != nil {
		t.Errorf("failed move not replaced by a restore that replaced data: %s", got.Name)
	}
	restores = append(restores, move("moved-keel-4", 4, cellv1.RunCompleted, true))
	if got := failedMove(restores, "keel", "keel-uid", ""); got != nil {
		t.Errorf("repaired move still failed: %s", got.Name)
	}
}
