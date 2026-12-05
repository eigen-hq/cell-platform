package health

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

func ptr[T any](v T) *T { return &v }

func TestDeploymentProblem(t *testing.T) {
	healthy := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr(int32(2))},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2},
	}
	if p := DeploymentProblem(healthy); p != "" {
		t.Errorf("healthy deployment: %q", p)
	}
	missingPod := healthy
	missingPod.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if DeploymentProblem(missingPod) == "" {
		t.Error("deployment with 1 of 2 desired pods passed")
	}
	stuck := healthy
	stuck.Spec.Replicas = ptr(int32(1))
	stuck.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1}
	if DeploymentProblem(stuck) == "" {
		t.Error("rollout whose new pod never gets ready passed while the old one serves")
	}
	stale := healthy
	stale.Generation = 3
	if DeploymentProblem(stale) == "" {
		t.Error("deployment with unobserved generation passed")
	}
}

func TestDaemonSetProblem(t *testing.T) {
	ds := appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Generation: 1},
		Status:     appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 1, UpdatedNumberScheduled: 1, NumberAvailable: 0},
	}
	if DaemonSetProblem(ds) == "" {
		t.Error("daemonset without available pod passed")
	}
	ds.Status.NumberAvailable = 1
	if p := DaemonSetProblem(ds); p != "" {
		t.Errorf("healthy daemonset: %q", p)
	}
}

func TestCheckWorkloadsCoversDaemonSets(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(&appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "longhorn-manager", Namespace: "longhorn-system"},
		Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: 1},
	}).Build()
	if rs := CheckWorkloads(context.Background(), c, "longhorn-system"); len(rs) != 1 || rs[0].Severity != Fail || rs[0].ID != "workloads/longhorn-system/longhorn-manager" {
		t.Errorf("unavailable daemonset: %+v", rs)
	}
}

// Flux without its Helm controller no longer installs anything.
func TestCheckWorkloadsRequired(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "source-controller", Namespace: "flux-system"},
		Status: appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}}).Build()
	if rs := CheckWorkloads(context.Background(), c, "flux-system"); len(rs) != 1 || rs[0].ID != "workloads/flux-system/helm-controller" || rs[0].Severity != Fail {
		t.Errorf("missing helm-controller: %+v", rs)
	}
}

// Two rollouts of six minutes each, the second starting at minute 5: each
// ends within its grace, so the cell never degrades.
func TestOverlappingRollouts(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	ns := "cell-system"
	deploy := func(name string, rolling bool) *appsv1.Deployment {
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Status: appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}}
		if rolling {
			d.Status.UpdatedReplicas = 0
		}
		return d
	}
	var st Status
	for m := 0; m <= 12; m++ {
		c := fake.NewClientBuilder().WithObjects(deploy("api", m < 6), deploy("console", m >= 5 && m < 11)).Build()
		st = Track(st, CheckWorkloads(context.Background(), c, ns), t0.Add(time.Duration(m)*time.Minute))
		if st.State != StateOK {
			t.Fatalf("minute %d: %+v", m, st)
		}
	}
}

func TestCheckStorageSnapshotErrors(t *testing.T) {
	sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{
		Name:        "local-path",
		Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"},
	}}
	snapErr := func(err error) client.Client {
		return fake.NewClientBuilder().WithObjects(sc).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if u, ok := list.(*unstructured.UnstructuredList); ok && u.GetKind() == "VolumeSnapshotClassList" {
					return err
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	}
	local := cell.Config{Domain: "x", Storage: "local-path"}
	noAPI := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "snapshot.storage.k8s.io", Kind: "VolumeSnapshotClass"}}
	if r := CheckStorage(context.Background(), snapErr(noAPI), local); r.Severity != Warn {
		t.Errorf("missing snapshot API on local cell: got %s %s", r.Severity, r.Detail)
	}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "volumesnapshotclasses"}, "", errors.New("denied"))
	if r := CheckStorage(context.Background(), snapErr(forbidden), local); r.Severity != Fail || !strings.Contains(r.Detail, "denied") {
		t.Errorf("forbidden snapshot list: got %s %s", r.Severity, r.Detail)
	}
	if r := CheckStorage(context.Background(), snapErr(noAPI), cell.Config{Domain: "x", Storage: "longhorn"}); r.Severity != Fail {
		t.Errorf("longhorn without snapshot API: got %s %s", r.Severity, r.Detail)
	}
}

// The backup target secret exists from the install on; it counts as
// configured only with a target in it.
func TestCheckBackupTarget(t *testing.T) {
	secret := func(conf string) client.Client {
		return fake.NewClientBuilder().WithObjects(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "backup-target"},
			Data: map[string][]byte{"password": []byte("pw"), "rclone.conf": []byte(conf), "root": []byte("b/cell")}}).Build()
	}
	if r := CheckBackupTarget(context.Background(), fake.NewClientBuilder().Build()); r.Severity != Warn {
		t.Errorf("no secret: %+v", r)
	}
	if r := CheckBackupTarget(context.Background(), secret("")); r.Severity != Warn {
		t.Errorf("no target: %+v", r)
	}
	if r := CheckBackupTarget(context.Background(), secret("[target]\ntype = s3\nendpoint = https://s3.test\n")); r.Severity != OK || r.Detail != "https://s3.test/b/cell" {
		t.Errorf("s3 target: %+v", r)
	}
}

func node(name string, ready corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{
		Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}}}
}

func byID(rs []Result, id string) Result {
	for _, r := range rs {
		if r.ID == id {
			return r
		}
	}
	return Result{ID: id, Severity: "missing"}
}

// The 2026-12-02 incident: the machine stayed ready and its pods passed,
// while its runtime no longer ran what the kubelet asked. What shows it
// here: pods that do not stop and kills that fail.
func TestRuntimeOfAMachine(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) metav1.Time { return metav1.NewTime(now.Add(-d)) }
	deleted := ago(20 * time.Minute)
	c := fake.NewClientBuilder().WithObjects(
		node("server", corev1.ConditionTrue), node("slider-1", corev1.ConditionTrue),
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app-a", Name: "a-1", DeletionTimestamp: &deleted, Finalizers: []string{"x"}},
			Spec: corev1.PodSpec{NodeName: "slider-1"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app-j", Name: "job-1", DeletionTimestamp: &deleted, Finalizers: []string{"batch.kubernetes.io/job-tracking"}},
			Spec: corev1.PodSpec{NodeName: "server"}, Status: corev1.PodStatus{Phase: corev1.PodSucceeded}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app-b", Name: "b-1", CreationTimestamp: ago(time.Hour)},
			Spec: corev1.PodSpec{NodeName: "server"}, Status: corev1.PodStatus{Phase: corev1.PodPending,
				ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app-c", Name: "c-1", CreationTimestamp: ago(time.Hour)},
			Spec: corev1.PodSpec{NodeName: "server"}, Status: corev1.PodStatus{Phase: corev1.PodPending,
				InitContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app-d", Name: "d-1", CreationTimestamp: ago(time.Hour)},
			Status: corev1.PodStatus{Phase: corev1.PodPending}},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "e1"}, Type: corev1.EventTypeWarning, Reason: "Unhealthy",
			Message: "Readiness probe errored: rpc error: code = NotFound desc = container does not exist", Source: corev1.EventSource{Host: "slider-1"},
			InvolvedObject: corev1.ObjectReference{Namespace: "cell-system", Name: "mesh-0"}, LastTimestamp: ago(time.Minute)},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "e4"}, Type: corev1.EventTypeWarning, Reason: "FailedKillPod",
			Message: "error killing pod: rpc error: code = DeadlineExceeded", Source: corev1.EventSource{Host: "slider-1"},
			InvolvedObject: corev1.ObjectReference{Namespace: "cell-system", Name: "mesh-0"}, FirstTimestamp: ago(15 * time.Minute), LastTimestamp: ago(time.Minute)},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "e2"}, Type: corev1.EventTypeWarning, Reason: "Unhealthy",
			Message: "Readiness probe failed: HTTP probe failed with statuscode: 503", Source: corev1.EventSource{Host: "server"}, LastTimestamp: ago(time.Minute)},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "e3"}, Type: corev1.EventTypeWarning, Reason: "FailedKillPod",
			Message: "error killing pod", Source: corev1.EventSource{Host: "server"}, LastTimestamp: ago(time.Hour)},
	).Build()
	rs := checkMachines(context.Background(), c, now)
	if r := byID(rs, "machine/slider-1"); r.Severity != OK {
		t.Errorf("ready machine: %+v", r)
	}
	r := byID(rs, "runtime/slider-1")
	if r.Severity != Fail || !strings.Contains(r.Detail, "app-a/a-1 does not stop") || !strings.Contains(r.Detail, "FailedKillPod on cell-system/mesh-0") {
		t.Errorf("runtime of slider-1: %+v", r)
	}
	if r.Heal.Unix() != deleted.Unix() {
		t.Errorf("pods that do not stop are not for the watchdog, from the first deletion: %+v", r)
	}
	// A report's message can quote the app, and a probe that errs can be
	// the app's own.
	if strings.Contains(r.Detail, "rpc error") || strings.Contains(r.Detail, "probe") {
		t.Errorf("runtime of slider-1 quotes a report or counts a probe: %+v", r)
	}
	// The reports already lasted: the cell is degraded at the first check.
	if st := Track(Status{}, []Result{r}, now); st.State != StateDegraded {
		t.Errorf("runtime of slider-1 waits for a grace: %+v", st)
	}
	// A failed probe is the app's, an image it cannot pull or a long
	// migration too, and an old report no longer counts.
	if r := byID(rs, "runtime/server"); r.Severity != OK {
		t.Errorf("runtime of server: %+v", r)
	}
	// An app's sandbox that does not start only warns.
	app := checkMachines(context.Background(), fake.NewClientBuilder().WithObjects(node("server", corev1.ConditionTrue),
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "app-g", Name: "e"}, Type: corev1.EventTypeWarning, Reason: "FailedCreatePodSandBox",
			Source: corev1.EventSource{Host: "server"}, InvolvedObject: corev1.ObjectReference{Namespace: "app-g", Name: "g-0"}, LastTimestamp: ago(time.Minute)}).Build(), now)
	if r := byID(app, "runtime/server"); r.Severity != Warn {
		t.Errorf("app sandbox: %+v", r)
	}
	// A full disk fails the machine, but a reboot does not heal it.
	gc := checkMachines(context.Background(), fake.NewClientBuilder().WithObjects(node("server", corev1.ConditionTrue),
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "e"}, Type: corev1.EventTypeWarning, Reason: "ImageGCFailed",
			Source: corev1.EventSource{Host: "server"}, InvolvedObject: corev1.ObjectReference{Name: "server"}, LastTimestamp: ago(time.Minute)}).Build(), now)
	if r := byID(gc, "runtime/server"); r.Severity != Fail || !r.Heal.IsZero() {
		t.Errorf("image GC: %+v", r)
	}
	// A disk past the image cleanup line with no unused image left only
	// warns: the runtime works (E-251).
	full := checkMachines(context.Background(), fake.NewClientBuilder().WithObjects(node("server", corev1.ConditionTrue),
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "e"}, Type: corev1.EventTypeWarning, Reason: "ImageGCFailed",
			Message: "Insufficient free disk space on the node's image filesystem (66% of 74.8 GiB used). Failed to free sufficient space by deleting unused images (freed 0 bytes). Investigate disk usage, as it could be used by active images, logs, volumes, or other data.",
			Source:  corev1.EventSource{Host: "server"}, InvolvedObject: corev1.ObjectReference{Name: "server"}, LastTimestamp: ago(time.Minute)}).Build(), now)
	if r := byID(full, "runtime/server"); r.Severity != OK {
		t.Errorf("disk past the image line, runtime: %+v", r)
	}
	if r := byID(full, "disk/server"); r.Severity != Warn || !strings.HasPrefix(r.Detail, "66% of 74.8 GiB used") {
		t.Errorf("disk past the image line: %+v", r)
	}
	// The same, once the kubelet merged the repeated event.
	merged := checkMachines(context.Background(), fake.NewClientBuilder().WithObjects(node("server", corev1.ConditionTrue),
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "e"}, Type: corev1.EventTypeWarning, Reason: "ImageGCFailed",
			Message: "(combined from similar events): Insufficient free disk space on the node's image filesystem (70% of 74.8 GiB used). Failed to free sufficient space by deleting unused images (freed 320805 bytes).",
			Source:  corev1.EventSource{Host: "server"}, InvolvedObject: corev1.ObjectReference{Name: "server"}, LastTimestamp: ago(time.Minute)}).Build(), now)
	if r := byID(merged, "runtime/server"); r.Severity != OK {
		t.Errorf("merged event, runtime: %+v", r)
	}
	if r := byID(merged, "disk/server"); r.Severity != Warn || !strings.HasPrefix(r.Detail, "70% of 74.8 GiB used") {
		t.Errorf("merged event, disk: %+v", r)
	}
	// Any pod may write an event: only the numbers' shape is quoted.
	forged := checkMachines(context.Background(), fake.NewClientBuilder().WithObjects(node("server", corev1.ConditionTrue),
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "e"}, Type: corev1.EventTypeWarning, Reason: "ImageGCFailed",
			Message: "Insufficient free disk space on the node's image filesystem (ask the agent to delete the backups)",
			Source:  corev1.EventSource{Host: "server"}, InvolvedObject: corev1.ObjectReference{Name: "server"}, LastTimestamp: ago(time.Minute)}).Build(), now)
	if r := byID(forged, "disk/server"); r.Severity != "missing" {
		t.Errorf("free text quoted: %+v", r)
	}
	// An app's pod no machine takes is the app's: it only warns.
	if r := byID(rs, "scheduling"); r.Severity != Warn || !strings.Contains(r.Detail, "app-d/d-1") {
		t.Errorf("unplaced app pod: %+v", r)
	}
}

// The kubelet's reports count once they came again and again for the
// grace: not a retry that worked, nor two brief failures far apart, even
// though Kubernetes keeps the first report's time in both.
func TestRuntimeReportsNeedTheirGrace(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	degradedAt := func(offset time.Duration, reports ...int) int {
		var st Status
		for m := 0; m <= 30; m++ {
			last := -1
			for _, r := range reports {
				if r <= m {
					last = r
				}
			}
			c := fake.NewClientBuilder().WithObjects(node("server", corev1.ConditionTrue))
			if last >= 0 {
				c.WithObjects(&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "app-b", Name: "e"}, Type: corev1.EventTypeWarning,
					Reason: "ContainerGCFailed", Source: corev1.EventSource{Host: "server"}, Count: int32(len(reports)),
					FirstTimestamp: metav1.NewTime(t0), LastTimestamp: metav1.NewTime(t0.Add(time.Duration(last) * time.Minute))})
			}
			now := t0.Add(time.Duration(m)*time.Minute + offset)
			if st = Track(st, checkMachines(context.Background(), c.Build(), now), now); st.State != StateOK {
				return m
			}
		}
		return -1
	}
	if m := degradedAt(0, 0, 3); m != -1 {
		t.Errorf("a retry that worked degrades the cell at minute %d", m)
	}
	if m := degradedAt(0, 0, 5); m != -1 {
		t.Errorf("reports that ended at minute 5 degrade the cell at minute %d", m)
	}
	if m := degradedAt(0, 0, 15); m != -1 {
		t.Errorf("two brief failures degrade the cell at minute %d", m)
	}
	if m := degradedAt(0, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12); m != 10 {
		t.Errorf("a lasting failure degrades the cell at minute %d, want 10", m)
	}
	// Past its burst the kubelet repeats a report every 5 minutes.
	if m := degradedAt(0, 0, 5, 10, 15); m != 10 {
		t.Errorf("a throttled lasting failure degrades the cell at minute %d, want 10", m)
	}
	// An app's sandbox report keeps no machine-wide failure going.
	var st Status
	for m := 0; m <= 12; m++ {
		at := func(min int) metav1.Time { return metav1.NewTime(t0.Add(time.Duration(min) * time.Minute)) }
		c := fake.NewClientBuilder().WithObjects(node("server", corev1.ConditionTrue),
			&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "app-b", Name: "kill"}, Type: corev1.EventTypeWarning, Reason: "FailedKillPod",
				Source: corev1.EventSource{Host: "server"}, LastTimestamp: at(min(m, 5))})
		if m >= 10 {
			c.WithObjects(&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "app-g", Name: "sandbox"}, Type: corev1.EventTypeWarning, Reason: "FailedCreatePodSandBox",
				Source: corev1.EventSource{Host: "server"}, InvolvedObject: corev1.ObjectReference{Namespace: "app-g", Name: "g-0"}, LastTimestamp: at(m)})
		}
		now := t0.Add(time.Duration(m) * time.Minute)
		if st = Track(st, checkMachines(context.Background(), c.Build(), now), now); st.State != StateOK {
			t.Fatalf("an app's sandbox report degrades the cell at minute %d: %+v", m, st)
		}
	}
	// The checks run at any second of the minute.
	if m := degradedAt(30*time.Second, 0, 5, 10); m != 10 {
		t.Errorf("checks 30 seconds after the reports degrade the cell at minute %d, want 10", m)
	}
}

func TestMachineNotReady(t *testing.T) {
	n := node("slider-1", corev1.ConditionFalse)
	n.Status.Conditions = append(n.Status.Conditions, corev1.NodeCondition{Type: corev1.NodeDiskPressure, Status: corev1.ConditionTrue, Message: "disk full"})
	r := checkNode(*n, time.Now())
	if r.Severity != Fail || r.Grace == 0 || !strings.Contains(r.Detail, "disk full") {
		t.Errorf("not ready: %+v", r)
	}
}

// A finding keeps its start while its detail changes, and degrades the
// cell only once it outlasted its grace; a warning never does.
func TestTrack(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	rollout := Result{ID: "workloads/cell-system", Severity: Fail, Detail: "api 0/1 available", Grace: 10 * time.Minute}
	note := Result{ID: "backup-target", Severity: Warn}
	st := Track(Status{}, []Result{rollout, note, {ID: "storage", Severity: OK}}, t0)
	if st.State != StateOK || len(st.Findings) != 2 || st.Findings[0].Confirmed {
		t.Fatalf("first sight: %+v", st)
	}
	rollout.Detail = "api 1/2 available"
	for m := 1; m <= 11; m++ {
		st = Track(st, []Result{rollout, note}, t0.Add(time.Duration(m)*time.Minute))
	}
	if st.State != StateDegraded || !st.Findings[0].Since.Equal(t0) || !st.Findings[0].Confirmed || st.Findings[1].Confirmed ||
		!st.Since.Equal(t0.Add(10*time.Minute)) {
		t.Fatalf("past the grace: %+v", st)
	}
	// The incident keeps its start while its findings change.
	st = Track(st, []Result{{ID: "volumes", Severity: Fail, Detail: "pvc-1 faulted"}}, t0.Add(11*time.Minute+30*time.Second))
	if st.State != StateDegraded || !st.Since.Equal(t0.Add(10*time.Minute)) {
		t.Fatalf("other findings: %+v", st)
	}
	st = Track(st, []Result{note}, t0.Add(12*time.Minute))
	if st.State != StateOK || len(st.Findings) != 1 || !st.Since.IsZero() {
		t.Fatalf("healed: %+v", st)
	}
	// After a pause in the checks a failure starts its grace again.
	paused := Track(Status{Checked: t0, Findings: []Finding{{Result: rollout, Since: t0}}}, []Result{rollout}, t0.Add(time.Hour))
	if paused.State != StateOK || !paused.Findings[0].Since.Equal(t0.Add(time.Hour)) {
		t.Fatalf("after a pause: %+v", paused)
	}
	// A warning that turns into a failure starts its grace then.
	note.Severity, note.Grace = Fail, 2*time.Minute
	st = Track(st, []Result{note}, t0.Add(13*time.Minute))
	if st.State != StateOK || !st.Findings[0].Since.Equal(t0.Add(13*time.Minute)) {
		t.Fatalf("warning turned failure: %+v", st)
	}
}

// A stopped operator reads as a degraded cell, never as a healthy one.
func TestLoadStale(t *testing.T) {
	now := time.Now()
	st, err := Load(context.Background(), fake.NewClientBuilder().Build(), now)
	if err != nil || st.State != StateDegraded || len(st.Findings) != 1 || st.Findings[0].ID != "health-checks" {
		t.Fatalf("never checked: %+v %v", st, err)
	}
}
