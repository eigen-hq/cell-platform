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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// A restore of the mail server's store (E-276) waits for its approval,
// stops the server, notes that the passwords the copy brings back wait to
// be revoked, restores the copy where the server ran, and starts it again;
// a server that does not become ready gets its store from before back, and
// a restore that fails leaves the store as it was.
func TestMailRestoreFlow(t *testing.T) {
	ctx := context.Background()
	const copyName = "backup-20261204T023000Z"
	start := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	server := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.OwnMailApp},
		Spec: appsv1.DeploymentSpec{Replicas: ptr(int32(1)), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			NodeSelector: map[string]string{"node-role.kubernetes.io/control-plane": "true"},
			Containers: []corev1.Container{{Name: "stalwart", Image: "mail:1.2.2",
				Ports:           []corev1.ContainerPort{{ContainerPort: 25, HostPort: 25}},
				VolumeMounts:    []corev1.VolumeMount{{Name: "data", MountPath: "/var/lib/stalwart"}, {Name: "config", MountPath: "/etc/stalwart"}},
				SecurityContext: &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: []corev1.Capability{"NET_BIND_SERVICE"}}}}},
			Volumes: []corev1.Volume{{Name: "data"}, {Name: "config"}},
		}}},
	}
	mailPod := func() *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: "mail-1",
			Labels: map[string]string{"app.kubernetes.io/name": cell.OwnMailApp}}}
	}
	change := func(name string) *cellv1.ChangeRequest {
		return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: cellv1.ChangeRequestSpec{App: cell.MailBackupKey, Action: actionRestore, Backup: copyName, Approval: cellv1.Approval{Required: true}}}
	}
	// Jobs get UIDs, as jobResult finds their pods by them.
	c := fake.NewClientBuilder().WithScheme(k8s.Scheme()).WithObjects(server, mailPod(), change("restore-a"), change("restore-b"), change("restore-c")).
		WithStatusSubresource(&cellv1.ChangeRequest{}, &appsv1.Deployment{}, &batchv1.Job{}).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, w client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if _, ok := o.(*batchv1.Job); ok {
				o.SetUID(types.UID("uid-" + o.GetName()))
			}
			return w.Create(ctx, o, opts...)
		}}).Build()
	now := start
	r := &ChangeReconciler{Client: c, ResticImage: "restic:test", Now: func() time.Time { return now }}
	step := func(name string) *cellv1.ChangeRequest {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
			t.Fatal(err)
		}
		var got cellv1.ChangeRequest
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &got); err != nil {
			t.Fatal(err)
		}
		return &got
	}
	replicas := func() int32 {
		t.Helper()
		var d appsv1.Deployment
		if err := c.Get(ctx, client.ObjectKeyFromObject(server), &d); err != nil {
			t.Fatal(err)
		}
		return *d.Spec.Replicas
	}
	job := func(name string) *batchv1.Job {
		t.Helper()
		var j batchv1.Job
		if err := c.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: name}, &j); err != nil {
			t.Fatalf("job %s: %v", name, err)
		}
		return &j
	}
	// end finishes a Job as jobResult reads it.
	end := func(j *batchv1.Job, ok bool, msg string) {
		t.Helper()
		cond, code := batchv1.JobComplete, int32(0)
		if !ok {
			cond, code = batchv1.JobFailed, 1
		}
		j.Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue}}
		if err := c.Status().Update(ctx, j); err != nil {
			t.Fatal(err)
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: j.Name, Namespace: cell.SystemNamespace,
			Labels: map[string]string{"batch.kubernetes.io/controller-uid": string(j.UID)}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "store",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: msg}}}}}}
		if err := c.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
	approve := func(name string) {
		t.Helper()
		var cr cellv1.ChangeRequest
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &cr); err != nil {
			t.Fatal(err)
		}
		cr.Spec.Approval.Decision, cr.Spec.Approval.By = "Approved", "admin"
		if err := c.Update(ctx, &cr); err != nil {
			t.Fatal(err)
		}
	}
	ready := func(n int32) {
		t.Helper()
		var d appsv1.Deployment
		if err := c.Get(ctx, client.ObjectKeyFromObject(server), &d); err != nil {
			t.Fatal(err)
		}
		d.Status.ReadyReplicas = n
		if err := c.Status().Update(ctx, &d); err != nil {
			t.Fatal(err)
		}
	}

	// Nothing happens before an admin approved.
	step("restore-a")
	if got := step("restore-a"); got.Status.Phase != cellv1.RunWaitingForApproval || replicas() != 1 {
		t.Fatalf("undecided: %s, %d replicas", got.Status.Phase, replicas())
	}
	approve("restore-a")
	if got := step("restore-a"); got.Status.Phase != cellv1.RunRunning {
		t.Fatalf("approved: %s %s", got.Status.Phase, got.Status.Message)
	}
	// Another restore of the mail server waits for this one.
	approve("restore-b")
	step("restore-b")
	if got := step("restore-b"); got.Status.Phase != cellv1.RunPending {
		t.Fatalf("second restore: %s %s", got.Status.Phase, got.Status.Message)
	}

	// The server stops; the Job starts only once its pod is gone.
	if got := step("restore-a"); replicas() != 0 || !strings.Contains(got.Status.Message, "stopping") {
		t.Fatalf("stopping: %d replicas, %s", replicas(), got.Status.Message)
	}
	if err := c.Delete(ctx, mailPod()); err != nil {
		t.Fatal(err)
	}
	step("restore-a")
	var sec corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailRevoke}, &sec); err != nil || string(sec.Data[cell.MailRevokeCheck]) != "restore-a" {
		t.Fatalf("check: %v %v", err, sec.Data)
	}
	if closed, _ := cell.MailClosed(&sec, nil); !closed {
		t.Error("the server would start open to mail apps")
	}
	j := job("restore-a")
	pod := j.Spec.Template.Spec
	ctr := pod.Containers[0]
	if pod.Affinity != nil || pod.NodeSelector["node-role.kubernetes.io/control-plane"] != "true" || ctr.Image != "mail:1.2.2" || ctr.Ports != nil ||
		!slices.Contains(ctr.SecurityContext.Capabilities.Add, "NET_BIND_SERVICE") || len(pod.InitContainers) != 1 || pod.InitContainers[0].Image != "restic:test" ||
		!slices.Contains(ctr.Env, corev1.EnvVar{Name: "COPY", Value: copyName}) {
		t.Fatalf("restore job: %+v", pod)
	}

	// Restored: the server starts and has its time to become ready.
	end(j, true, "")
	if got := step("restore-a"); got.Status.AppliedAt == nil || replicas() != 1 {
		t.Fatalf("restored: %v, %d replicas", got.Status.AppliedAt, replicas())
	}
	now = start.Add(5 * time.Minute)
	if got := step("restore-a"); got.Status.Phase != cellv1.RunRunning {
		t.Fatalf("waiting for ready: %s %s", got.Status.Phase, got.Status.Message)
	}
	ready(1)
	if got := step("restore-a"); got.Status.Phase != cellv1.RunSucceeded {
		t.Fatalf("ready: %s %s", got.Status.Phase, got.Status.Message)
	}
	if cleanup := job("restore-a-cleanup"); cleanup.Spec.Template.Spec.Affinity == nil {
		t.Error("the cleanup runs away from the server's volume")
	}

	// The next one fails to restore: the store is put back, the server runs.
	if err := c.Create(ctx, mailPod()); err != nil {
		t.Fatal(err)
	}
	if got := step("restore-b"); got.Status.Phase != cellv1.RunRunning {
		t.Fatalf("second restore starts: %s %s", got.Status.Phase, got.Status.Message)
	}
	step("restore-b")
	if err := c.Delete(ctx, mailPod()); err != nil {
		t.Fatal(err)
	}
	step("restore-b")
	end(job("restore-b"), false, "Stalwart could not restore it, the store is as before")
	step("restore-b")
	step("restore-b")
	end(job("restore-b-rollback"), true, "")
	if got := step("restore-b"); got.Status.Phase != cellv1.RunFailed || !strings.Contains(got.Status.Message, "Stalwart could not restore it") || replicas() != 1 {
		t.Fatalf("failed restore: %s %s, %d replicas", got.Status.Phase, got.Status.Message, replicas())
	}

	// A server that does not become ready on the copy gets its store back.
	ready(0)
	approve("restore-c")
	step("restore-c")
	step("restore-c")
	step("restore-c")
	end(job("restore-c"), true, "")
	step("restore-c")
	now = start.Add(time.Hour)
	step("restore-c")
	step("restore-c")
	end(job("restore-c-rollback"), true, "")
	if got := step("restore-c"); got.Status.Phase != cellv1.RunRolledBack || replicas() != 1 {
		t.Fatalf("not ready: %s %s, %d replicas", got.Status.Phase, got.Status.Message, replicas())
	}
}
