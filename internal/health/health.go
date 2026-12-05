// Package health checks the layers under the apps (E-212): the machines,
// Kubernetes and the platform's own services. The operator runs it every
// minute and keeps the findings; cellctl status runs it directly, so it
// answers while the operator is down.
package health

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

type Severity string

const (
	OK   Severity = "ok"
	Warn Severity = "warn" // worth knowing, the cell is not degraded by it
	Fail Severity = "fail"
)

type Layer string

const (
	Machine    Layer = "machine"
	Kubernetes Layer = "kubernetes"
	Platform   Layer = "platform"
	// App: what an app runs, for the default warnings (E-260).
	App Layer = "app"
)

// Result is one check. ID names what was checked and never its detail, so
// a finding keeps its start while its numbers change.
type Result struct {
	ID        string   `json:"id"`
	Layer     Layer    `json:"layer"`
	Component string   `json:"component"`
	Severity  Severity `json:"severity"`
	Detail    string   `json:"detail"`
	// Grace is how long a failure may last before it counts: a rollout,
	// a reboot or a volume rebuild fails the checks for a while.
	Grace time.Duration `json:"-"`
	// Seen is when the machine last reported a failure that only its
	// reports show: it counts once a report came a grace after it began,
	// not while an old report is still recent.
	Seen time.Time `json:"-"`
	// Heal, set, says the machine's watchdog heals the failure by
	// restarting k3s, then by a reboot: pods that do not stop (E-212). A
	// kill that failed leaves its pod so; a full disk a reboot does not
	// heal. It is when the first of those pods was deleted, which names
	// the failure: the watchdog heals each once.
	Heal time.Time `json:"-"`
	// Hold: the check is between its clear and its raise level. It keeps
	// a warning that is open and opens none (Track, E-260).
	Hold bool `json:"-"`
	// Notify: the operator mails IT of the warning, once per incident,
	// once it lasted its Grace (E-260).
	Notify bool `json:"-"`
	// Keep: while this result lasts, the open findings whose ID starts
	// with one of these stay as they are: their check could not look
	// (E-260).
	Keep []string `json:"-"`
}

const (
	// stuckAfter: a pod still terminating this long past its deadline
	// waits on its machine. It already took its time: it counts at once.
	stuckAfter = 10 * time.Minute
	// placeAfter: a pod no machine takes for this long waits on the cell.
	placeAfter = 10 * time.Minute
	// eventsFor: a report the kubelet has not repeated for this long is
	// over. It repeats one at least every 5 minutes while it lasts.
	eventsFor = 6 * time.Minute
	// runtimeGrace: the kubelet's reports count once they came again and
	// again for this long, so a run of them shorter than runtimeGrace minus
	// eventsFor (a retry that worked) never does.
	runtimeGrace = 10 * time.Minute
)

// runtimeReasons are the kubelet's reports that its container runtime did
// not do what it asked.
var runtimeReasons = []string{"FailedKillPod", "FailedCreatePodSandBox", "FailedPodSandBoxStatus", "ContainerGCFailed", "ImageGCFailed"}

// diskFull is the kubelet's ImageGCFailed when the disk is past the image
// cleanup line (E-104) and no unused image is left: the runtime works, the
// disk is filling (E-251). The group is its use, "66% of 74.8 GiB used",
// and only numbers in that shape: any pod may write an event's message.
// The kubelet merges an event it repeats often into one whose message
// starts "(combined from similar events): " (client-go).
var diskFull = regexp.MustCompile(`^(?:\(combined from similar events\): )?Insufficient free disk space on the node's image filesystem \((\d{1,3}% of [0-9.]+ [KMGTP]i?B used)\)`)

// Run checks the cell from inside: everything but what only a person's
// way in shows (the login through the public address). metrics, nil
// outside the cell, asks the metrics store for the memory warning.
func Run(ctx context.Context, rd client.Reader, cfg cell.Config, now time.Time, metrics Query) []Result {
	out := checkMachines(ctx, rd, now)
	// ponytail: checkMachines lists the pods too; pass them down once two
	// lists a minute weigh on a busy cell.
	var pods corev1.PodList
	var tests cellv1.AppList
	if err := errors.Join(rd.List(ctx, &pods), rd.List(ctx, &tests, client.HasLabels{cellv1.LabelRestoreTest})); err != nil {
		out = append(out, Result{ID: "pods", Layer: Kubernetes, Severity: Warn, Detail: "listing the pods: " + err.Error(),
			Keep: []string{"oom/", "restarts/", "memory/"}})
	} else {
		// A restore test's copy that fails is the test's result, one
		// warning of its own (E-275), not its containers'.
		own := slices.DeleteFunc(pods.Items, func(p corev1.Pod) bool {
			return slices.ContainsFunc(tests.Items, func(a cellv1.App) bool { return p.Namespace == "app-"+a.Name })
		})
		out = append(out, checkContainers(own, now)...)
		if metrics != nil {
			out = append(out, checkMemory(ctx, own, metrics, now)...)
		}
	}
	out = append(out, checkCertificates(ctx, rd, now)...)
	out = append(out, checkMail(ctx, rd)...)
	if cfg.Storage == "longhorn" {
		// Longhorn's view of a disk replaces the kubelet's report of it.
		var nodes corev1.NodeList
		if err := rd.List(ctx, &nodes); err == nil {
			for _, d := range checkDisks(ctx, rd, nodes.Items, diskGrowth(ctx, metrics)) {
				out = slices.DeleteFunc(out, func(r Result) bool { return r.ID == d.ID })
				out = append(out, d)
			}
		}
	}
	namespaces := []string{"kube-system", "cert-manager", "cnpg-system", "flux-system", cell.SystemNamespace, "cell-build"}
	if cfg.Storage == "longhorn" {
		namespaces = append(namespaces, "longhorn-system")
	}
	for _, ns := range namespaces {
		out = append(out, CheckWorkloads(ctx, rd, ns)...)
	}
	out = append(out,
		checkReady(ctx, rd, "tls-issuer", schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "ClusterIssuer"}, "", cell.Issuer),
		checkReady(ctx, rd, "identity-db", schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}, cell.SystemNamespace, "identity-db"),
		checkReady(ctx, rd, "platform-db", schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}, cell.SystemNamespace, "cell-db"),
		checkReady(ctx, rd, "login-cert", schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}, cell.SystemNamespace, "auth-tls"),
		CheckStorage(ctx, rd, cfg),
	)
	if cfg.Storage == "longhorn" {
		out = append(out, checkVolumes(ctx, rd))
	}
	out = append(out, CheckBackupTarget(ctx, rd))
	return append(out, checkBackups(ctx, rd, now)...)
}

func failed(id string, l Layer, component string, err error) Result {
	return Result{ID: id, Layer: l, Component: component, Severity: Fail, Detail: err.Error()}
}

// checkMachines reports each machine twice: what its kubelet says of it
// (machine/<name>), and what shows that its container runtime does not
// follow (runtime/<name>): pods that do not stop, and the kubelet's own
// reports of failed runtime calls. A pod that does not start or a probe
// that errs says nothing of the runtime: a long migration, a missing
// volume or a probe command that does not exist is the app's. A hung
// runtime nobody acts on shows only to the machine's watchdog.
func checkMachines(ctx context.Context, rd client.Reader, now time.Time) []Result {
	var nodes corev1.NodeList
	if err := rd.List(ctx, &nodes); err != nil {
		return []Result{failed("machines", Machine, "", err)}
	}
	if len(nodes.Items) == 0 {
		return []Result{{ID: "machines", Layer: Machine, Severity: Fail, Detail: "no machines"}}
	}
	var pods corev1.PodList
	podsErr := rd.List(ctx, &pods)
	// ponytail: lists every event each minute; a field selector on type
	// once a busy cell makes this slow.
	var events corev1.EventList
	eventsErr := rd.List(ctx, &events)

	stuck, reported, disk := map[string][]string{}, map[string][]string{}, map[string]string{}
	seen, heal := map[string]time.Time{}, map[string]time.Time{}
	// An app's sandbox that does not start can be the app's own (a runtime
	// class the machine lacks); any other report speaks for the machine.
	machineWide := map[string]bool{}
	var unplaced []string
	// An app's pod nobody takes (a missing volume, a selector no machine
	// matches) is the app's own; it only warns.
	placing := Warn
	for _, p := range pods.Items {
		switch {
		// A finished pod a finalizer keeps (a Job's) has nothing left to stop.
		case p.DeletionTimestamp != nil && now.Sub(p.DeletionTimestamp.Time) > stuckAfter && p.Spec.NodeName != "" &&
			p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed:
			stuck[p.Spec.NodeName] = append(stuck[p.Spec.NodeName], p.Namespace+"/"+p.Name+" does not stop")
			if h := heal[p.Spec.NodeName]; h.IsZero() || p.DeletionTimestamp.Time.Before(h) {
				heal[p.Spec.NodeName] = p.DeletionTimestamp.Time
			}
		case p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodPending && p.Spec.NodeName == "" && now.Sub(p.CreationTimestamp.Time) >= placeAfter:
			unplaced = append(unplaced, p.Namespace+"/"+p.Name)
			if !strings.HasPrefix(p.Namespace, "app-") {
				placing = Fail
			}
		}
	}
	for _, e := range events.Items {
		host := e.Source.Host
		if host == "" {
			host = e.ReportingInstance
		}
		last := lastSeen(e)
		if e.Type != corev1.EventTypeWarning || host == "" || now.Sub(last) > eventsFor {
			continue
		}
		if m := diskFull.FindStringSubmatch(e.Message); e.Reason == "ImageGCFailed" && m != nil {
			disk[host] = m[1]
			continue
		}
		// Only the report's reason: its message can quote the app.
		if slices.Contains(runtimeReasons, e.Reason) {
			reported[host] = append(reported[host], fmt.Sprintf("%s on %s/%s", e.Reason, e.InvolvedObject.Namespace, e.InvolvedObject.Name))
			if e.Reason != "FailedCreatePodSandBox" || !strings.HasPrefix(e.InvolvedObject.Namespace, "app-") {
				machineWide[host] = true
				if last.After(seen[host]) {
					seen[host] = last
				}
			}
		}
	}

	var out []Result
	for _, n := range nodes.Items {
		out = append(out, checkNode(n, now))
		r := Result{ID: "runtime/" + n.Name, Layer: Machine, Component: n.Name, Severity: OK, Detail: "pods stop, runtime answers"}
		switch {
		case podsErr != nil:
			r = failed(r.ID, Machine, n.Name, podsErr)
		case eventsErr != nil:
			r = failed(r.ID, Machine, n.Name, eventsErr)
		case len(stuck[n.Name])+len(reported[n.Name]) > 0:
			all := slices.Concat(stuck[n.Name], reported[n.Name])
			slices.Sort(all)
			r.Severity, r.Detail = Fail, summary(slices.Compact(all))
			r.Heal = heal[n.Name]
			switch {
			case len(stuck[n.Name]) > 0:
			case machineWide[n.Name]:
				r.Grace, r.Seen = runtimeGrace, seen[n.Name]
			default:
				r.Severity = Warn
			}
		}
		out = append(out, r)
		// It only warns: a disk that is really full fails the machine
		// through the kubelet's DiskPressure.
		if use, ok := disk[n.Name]; ok {
			out = append(out, Result{ID: "disk/" + n.Name, Layer: Machine, Component: n.Name, Severity: Warn,
				Detail: use + ", past the line where unused images go, and none is left to remove", Notify: true, Grace: diskGrace})
		}
	}
	if len(unplaced) > 0 {
		out = append(out, Result{ID: "scheduling", Layer: Kubernetes, Severity: placing,
			Detail: fmt.Sprintf("no machine takes %s", summary(unplaced))})
	}
	return out
}

func checkNode(n corev1.Node, now time.Time) Result {
	r := Result{ID: "machine/" + n.Name, Layer: Machine, Component: n.Name, Severity: OK, Detail: "ready, " + n.Status.NodeInfo.KubeletVersion}
	var bad []string
	ready := false
	for _, c := range n.Status.Conditions {
		switch {
		case c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue:
			ready = true
		case c.Type == corev1.NodeReady:
			bad = append(bad, fmt.Sprintf("not ready for %s: %s", now.Sub(c.LastTransitionTime.Time).Round(time.Second), c.Message))
		case c.Status == corev1.ConditionTrue:
			bad = append(bad, string(c.Type)+": "+c.Message)
		}
	}
	switch {
	case len(bad) > 0:
		r.Severity, r.Detail, r.Grace = Fail, strings.Join(bad, "; "), 2*time.Minute
	case !ready:
		r.Severity, r.Detail, r.Grace = Fail, "no ready report yet", 2*time.Minute
	case n.Spec.Unschedulable:
		r.Severity, r.Detail = Warn, "takes no new pods (cordoned)"
	}
	return r
}

func lastSeen(e corev1.Event) time.Time {
	t := e.LastTimestamp.Time
	if e.EventTime.After(t) {
		t = e.EventTime.Time
	}
	if e.Series != nil && e.Series.LastObservedTime.After(t) {
		t = e.Series.LastObservedTime.Time
	}
	return t
}

// summary names the first three of what it lists and counts the rest.
func summary(items []string) string {
	if len(items) <= 3 {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:3], ", "), len(items)-3)
}

// required are Deployments a namespace cannot do without, so a deleted
// one counts: Flux's sources work without Helm, the apps do not.
var required = map[string][]string{"flux-system": {"source-controller", "helm-controller"}}

// CheckWorkloads requires every Deployment and DaemonSet in ns to run its
// desired number of up-to-date pods. Each one that does not is a finding
// of its own (workloads/<ns>/<name>), so overlapping rollouts each get
// their grace; a namespace without one is a single line.
func CheckWorkloads(ctx context.Context, rd client.Reader, ns string) []Result {
	layer := Platform
	if ns == "kube-system" {
		layer = Kubernetes
	}
	id := "workloads/" + ns
	var deploys appsv1.DeploymentList
	if err := rd.List(ctx, &deploys, client.InNamespace(ns)); err != nil {
		return []Result{failed(id, layer, ns, err)}
	}
	var daemons appsv1.DaemonSetList
	if err := rd.List(ctx, &daemons, client.InNamespace(ns)); err != nil {
		return []Result{failed(id, layer, ns, err)}
	}
	if len(deploys.Items)+len(daemons.Items) == 0 {
		return []Result{{ID: id, Layer: layer, Component: ns, Severity: Fail, Detail: "none found"}}
	}
	var bad []Result
	add := func(name, problem string) {
		if problem != "" {
			bad = append(bad, Result{ID: id + "/" + name, Layer: layer, Component: ns, Severity: Fail, Detail: name + " " + problem, Grace: 10 * time.Minute})
		}
	}
	for _, d := range deploys.Items {
		add(d.Name, DeploymentProblem(d))
	}
	for _, name := range required[ns] {
		if !slices.ContainsFunc(deploys.Items, func(d appsv1.Deployment) bool { return d.Name == name }) {
			add(name, "missing")
		}
	}
	for _, d := range daemons.Items {
		add(d.Name, DaemonSetProblem(d))
	}
	if len(bad) > 0 {
		return bad
	}
	return []Result{{ID: id, Layer: layer, Component: ns, Severity: OK,
		Detail: fmt.Sprintf("%d deployments, %d daemonsets ready", len(deploys.Items), len(daemons.Items))}}
}

func DeploymentProblem(d appsv1.Deployment) string {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	s := d.Status
	switch {
	case s.ObservedGeneration < d.Generation:
		return "rollout not observed yet"
	case s.UpdatedReplicas < want || s.AvailableReplicas < want:
		return fmt.Sprintf("%d/%d available, %d updated", s.AvailableReplicas, want, s.UpdatedReplicas)
	case s.Replicas > s.UpdatedReplicas:
		// An old pod serves while the new one does not get ready.
		return fmt.Sprintf("%d old pods still run", s.Replicas-s.UpdatedReplicas)
	}
	return ""
}

func DaemonSetProblem(d appsv1.DaemonSet) string {
	s := d.Status
	switch {
	case s.ObservedGeneration < d.Generation:
		return "rollout not observed yet"
	case s.NumberAvailable < s.DesiredNumberScheduled || s.UpdatedNumberScheduled < s.DesiredNumberScheduled:
		return fmt.Sprintf("%d/%d available, %d updated", s.NumberAvailable, s.DesiredNumberScheduled, s.UpdatedNumberScheduled)
	}
	return ""
}

// checkReady reports the Ready condition of any resource that has one.
func checkReady(ctx context.Context, rd client.Reader, id string, gvk schema.GroupVersionKind, ns, name string) Result {
	r := Result{ID: id, Layer: Platform, Component: name, Grace: 10 * time.Minute}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	if err := rd.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, u); err != nil {
		r.Severity, r.Detail = Fail, err.Error()
		return r
	}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, raw := range conds {
		cond, _ := raw.(map[string]any)
		if cond["type"] == "Ready" {
			if cond["status"] == "True" {
				r.Severity, r.Detail = OK, gvk.Kind+" "+name
				return r
			}
			r.Severity, r.Detail = Fail, fmt.Sprintf("%s %s: %v", gvk.Kind, name, cond["message"])
			return r
		}
	}
	r.Severity, r.Detail = Fail, gvk.Kind+" "+name+": no Ready condition yet"
	return r
}

func CheckStorage(ctx context.Context, rd client.Reader, cfg cell.Config) Result {
	r := Result{ID: "storage", Layer: Platform, Component: "storage"}
	var classes storagev1.StorageClassList
	if err := rd.List(ctx, &classes); err != nil {
		r.Severity, r.Detail = Fail, err.Error()
		return r
	}
	def := ""
	for _, sc := range classes.Items {
		if sc.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" {
			def = sc.Name
		}
	}
	if def == "" {
		r.Severity, r.Detail = Fail, "no default StorageClass"
		return r
	}
	snap := &unstructured.UnstructuredList{}
	snap.SetGroupVersionKind(schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotClassList"})
	err := rd.List(ctx, snap)
	if err != nil && !meta.IsNoMatchError(err) {
		r.Severity, r.Detail = Fail, "list VolumeSnapshotClasses: "+err.Error()
		return r
	}
	switch {
	case len(snap.Items) > 0:
		r.Severity, r.Detail = OK, def+", snapshots via "+snap.Items[0].GetName()
	case cfg.Storage == "local-path":
		r.Severity, r.Detail = Warn, def+", no snapshots (local cell)"
	default:
		r.Severity, r.Detail = Fail, def+", no VolumeSnapshotClass"
	}
	return r
}

// checkVolumes reports Longhorn volumes that lost a replica (degraded,
// rebuilt on its own within the grace) or all of them (faulted).
func checkVolumes(ctx context.Context, rd client.Reader) Result {
	r := Result{ID: "volumes", Layer: Platform, Component: "longhorn", Severity: OK}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "longhorn.io", Version: "v1beta2", Kind: "VolumeList"})
	if err := rd.List(ctx, list, client.InNamespace("longhorn-system")); err != nil {
		r.Severity, r.Detail = Fail, err.Error()
		return r
	}
	var faulted, degraded []string
	for _, v := range list.Items {
		switch robustness, _, _ := unstructured.NestedString(v.Object, "status", "robustness"); robustness {
		case "faulted":
			faulted = append(faulted, v.GetName())
		case "degraded":
			degraded = append(degraded, v.GetName())
		}
	}
	switch {
	case len(faulted) > 0:
		r.Severity, r.Detail = Fail, "faulted: "+summary(faulted)
		if len(degraded) > 0 {
			r.Detail += "; degraded: " + summary(degraded)
		}
	case len(degraded) > 0:
		r.Severity, r.Detail, r.Grace = Fail, "degraded: "+summary(degraded), 15*time.Minute
	default:
		r.Detail = fmt.Sprintf("%d volumes healthy", len(list.Items))
	}
	return r
}

func CheckBackupTarget(ctx context.Context, rd client.Reader) Result {
	r := Result{ID: "backup-target", Layer: Platform, Component: "backups"}
	var s corev1.Secret
	if err := rd.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.BackupTargetSecret}, &s); client.IgnoreNotFound(err) != nil {
		r.Severity, r.Detail = Fail, err.Error()
		return r
	}
	// The secret exists from the install on; a target only once it has one.
	t := cell.DescribeBackupTarget(s.Data)
	if !t.Configured {
		r.Severity, r.Detail = Warn, "not configured (console: Backups, or CELL_BACKUP_S3_*)"
		return r
	}
	r.Severity, r.Detail = OK, t.Where
	// The operator checks the target in use every hour (E-262). A failed
	// check is checked again within minutes: one failure alone mails nobody.
	var cm corev1.ConfigMap
	if err := rd.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.BackupTargetStatus}, &cm); client.IgnoreNotFound(err) != nil {
		r.Severity, r.Detail = Fail, err.Error()
		return r
	}
	var st cell.BackupTarget
	if raw := cm.Data[cell.BackupTargetStatusKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			r.Severity, r.Detail = Fail, "backup target status: "+err.Error()
			return r
		}
	}
	if c := st.Recheck; c != nil && c.State == cell.CheckFailed && c.Target == t.Where {
		r.Severity, r.Detail, r.Notify, r.Grace = Warn, "the hourly check failed: "+c.Message, true, 15*time.Minute
	}
	return r
}

// checkBackups warns of each app whose scheduled backup did not come in
// time or whose last backup failed (E-262). Without a target the
// backup-target check warns; personal apps have no backups (E-189).
func checkBackups(ctx context.Context, rd client.Reader, now time.Time) []Result {
	var s corev1.Secret
	var apps cellv1.AppList
	var backups cellv1.BackupList
	err := rd.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.BackupTargetSecret}, &s)
	if apierrors.IsNotFound(err) || err == nil && !cell.DescribeBackupTarget(s.Data).Configured {
		return nil
	}
	// While a target is checked and switched, the apps' first backups on
	// it are still to come (they start before the check ends): what is
	// open stays, nothing opens.
	var cm corev1.ConfigMap
	if err == nil {
		err = client.IgnoreNotFound(rd.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.BackupTargetStatus}, &cm))
	}
	var st cell.BackupTarget
	if raw := cm.Data[cell.BackupTargetStatusKey]; err == nil && raw != "" {
		err = json.Unmarshal([]byte(raw), &st)
	}
	if err == nil && st.Check != nil && st.Check.State == cell.CheckRunning {
		return []Result{{ID: "backups", Layer: Platform, Component: "backups", Severity: OK, Detail: "the backup target changes", Keep: []string{"backup/"}}}
	}
	if err == nil {
		err = errors.Join(rd.List(ctx, &apps), rd.List(ctx, &backups))
	}
	if err != nil {
		return []Result{{ID: "backups", Layer: Platform, Component: "backups", Severity: Warn, Detail: "reading the backups: " + err.Error(),
			Keep: []string{"backup/"}}}
	}
	var out []Result
	for i := range apps.Items {
		a := &apps.Items[i]
		interval := cellv1.BackupInterval(a.Spec.Backup.Schedule)
		if interval == 0 || !a.Backed() || !a.DeletionTimestamp.IsZero() {
			continue
		}
		h := cellv1.BackupHealthOf(a, backups.Items, now)
		var detail string
		switch h.State {
		case cellv1.BackupFailed:
			detail = "the last backup failed: " + cmp.Or(h.Ended.Status.Message, "no reason given")
			if h.Ended.Spec.Reason == cellv1.BackupRetry {
				detail = "the last backup failed, also when tried again: " + cmp.Or(h.Ended.Status.Message, "no reason given")
			}
		case cellv1.BackupNone:
			detail = "no backup yet, installed " + a.CreationTimestamp.UTC().Format(time.RFC3339)
		case cellv1.BackupLate:
			detail = fmt.Sprintf("the last backup is from %s; the schedule is %s", h.Last.Status.CompletedAt.UTC().Format(time.RFC3339), cmp.Or(a.Spec.Backup.Schedule, "daily"))
		default:
			continue
		}
		// A backup that runs or waits may still come, unless it takes
		// longer than the schedule allows.
		hold := h.Running != nil && now.Sub(h.Running.CreationTimestamp.Time) < interval+cellv1.BackupSlack
		// A failed backup the operator tries again first (E-265).
		hold = hold || h.State == cellv1.BackupFailed && h.Ended.Spec.Reason != cellv1.BackupRetry &&
			now.Sub(h.Ended.Status.CompletedAt.Time) < cellv1.BackupRetryAfter+5*time.Minute
		out = append(out, Result{ID: "backup/app-" + a.Name, Layer: App, Component: a.Name, Severity: Warn, Detail: detail, Hold: hold, Notify: true})
	}
	// A backup that did not come back as a working app (E-275); the next
	// test that passes clears it.
	for i := range apps.Items {
		if a := &apps.Items[i]; a.Status.RestoreTest != nil && !a.Status.RestoreTest.Passed && a.Backed() && a.DeletionTimestamp.IsZero() {
			out = append(out, Result{ID: "restore-test/app-" + a.Name, Layer: App, Component: a.Name, Severity: Warn, Notify: true,
				Detail: "the restore test of backup " + a.Status.RestoreTest.Backup + " failed: " + a.Status.RestoreTest.Message})
		}
	}
	return append(out, checkMailBackup(ctx, rd, now)...)
}

// checkMailBackup warns when the mailboxes went into no backup for more
// than a day (E-276): the upload failed or the server wrote no copy.
func checkMailBackup(ctx context.Context, rd client.Reader, now time.Time) []Result {
	var server appsv1.Deployment
	var cm corev1.ConfigMap
	err := rd.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.OwnMailApp}, &server)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err == nil {
		err = rd.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MailBackupStatus}, &cm)
	}
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return []Result{{ID: "backup/mail", Layer: Platform, Component: "mail", Severity: Warn, Detail: "reading the mail backup: " + err.Error()}}
	}
	st := cell.ReadMailBackup(cm.Data)
	// Since the first upload, the upload that worked last.
	since := st.At
	if since.IsZero() {
		since = cm.CreationTimestamp.Time
	}
	if now.Sub(since) < 26*time.Hour {
		return nil
	}
	detail := "the mailboxes went into no backup since " + since.UTC().Format(time.RFC3339)
	if st.Error != "" {
		detail += ": " + st.Error
	}
	return []Result{{ID: "backup/mail", Layer: Platform, Component: "mail", Severity: Warn, Detail: detail, Notify: true}}
}

// Status is what the operator keeps of its last check.
type Status struct {
	// State is ok, or degraded once a failure outlasted its grace.
	State   string    `json:"state"`
	Checked time.Time `json:"checked"`
	// Since is, while the cell is degraded, when it became so: the start
	// of the incident, however its findings change.
	Since    time.Time `json:"since,omitzero"`
	Findings []Finding `json:"findings"`
}

// Finding is a check that did not pass, since when, and whether it
// outlasted its grace (Confirmed): only then it degrades the cell.
type Finding struct {
	Result
	Since     time.Time `json:"since"`
	Confirmed bool      `json:"confirmed"`
	// Warned is, for a warning IT is mailed of, when the mail went out,
	// or why none did (E-260). It stays with the finding while it lasts.
	Warned string `json:"warned,omitempty"`
}

const (
	StateOK       = "ok"
	StateDegraded = "degraded"
)

// Track turns a check's results into the status, keeping each finding's
// start from the status before while its severity stays: a cordoned
// machine that goes down for its reboot gets its grace.
func Track(prev Status, results []Result, now time.Time) Status {
	since := map[string]time.Time{}
	// What was open before, and whether IT heard of it: a pause in the
	// checks (an operator update) does not make it a new incident.
	open := map[string]string{}
	// After a pause in the checks nobody knows how long a failure lasted.
	fresh := now.Sub(prev.Checked) <= StaleAfter
	for _, f := range prev.Findings {
		open[f.ID] = f.Warned
		// A warning degrades nothing: it keeps its start, so its mail
		// keeps its hour (E-260).
		if fresh || f.Severity == Warn {
			since[f.ID+"/"+string(f.Severity)] = f.Since
		}
	}
	st := Status{State: StateOK, Checked: now, Findings: []Finding{}}
	checked := map[string]bool{}
	for _, r := range results {
		checked[r.ID] = true
	}
	for _, f := range prev.Findings {
		if !checked[f.ID] && slices.ContainsFunc(results, func(r Result) bool {
			return slices.ContainsFunc(r.Keep, func(p string) bool { return strings.HasPrefix(f.ID, p) })
		}) {
			st.Findings = append(st.Findings, f)
		}
	}
	for _, r := range results {
		warned, wasOpen := open[r.ID]
		if r.Severity == OK || r.Hold && !wasOpen {
			continue
		}
		f := Finding{Result: r, Since: now, Warned: warned}
		// A failure only reports show began with its report, not with
		// the check that read it.
		if !r.Seen.IsZero() {
			f.Since = r.Seen
		}
		if t, ok := since[r.ID+"/"+string(r.Severity)]; ok {
			f.Since = t
		}
		f.Confirmed = r.Severity == Fail && now.Sub(f.Since) >= r.Grace && (r.Seen.IsZero() || r.Seen.Sub(f.Since) >= r.Grace)
		if f.Confirmed {
			st.State = StateDegraded
		}
		st.Findings = append(st.Findings, f)
	}
	if st.State == StateDegraded {
		st.Since = now
		if fresh && prev.State == StateDegraded && !prev.Since.IsZero() {
			st.Since = prev.Since
		}
	}
	return st
}

// ConfigMap in the system namespace holds the operator's last Status.
const (
	ConfigMap = "cell-health"
	Key       = "status.json"
	// StaleAfter: a check older than this means the operator stopped
	// checking, and with it stopped healing.
	StaleAfter = 3 * time.Minute
)

// StaleID is the finding Load adds when the operator stopped checking.
const StaleID = "health-checks"

// Stale is whether the operator stopped checking the cell.
func (st Status) Stale() bool {
	return slices.ContainsFunc(st.Findings, func(f Finding) bool { return f.ID == StaleID })
}

// Load reads the operator's last Status as of now: a check that is stale
// or missing is a finding of its own, so a stopped operator never reads
// as a healthy cell.
func Load(ctx context.Context, rd client.Reader, now time.Time) (Status, error) {
	var cm corev1.ConfigMap
	err := rd.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: ConfigMap}, &cm)
	if client.IgnoreNotFound(err) != nil {
		return Status{}, err
	}
	var st Status
	if raw := cm.Data[Key]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			return Status{}, fmt.Errorf("read %s: %w", ConfigMap, err)
		}
	}
	if st.Findings == nil {
		st.Findings = []Finding{}
	}
	if age := now.Sub(st.Checked); age > StaleAfter {
		detail := "the operator has not checked the cell yet"
		if !st.Checked.IsZero() {
			detail = fmt.Sprintf("the operator last checked the cell %s ago", age.Round(time.Minute))
		}
		st.State = StateDegraded
		st.Findings = append(st.Findings, Finding{Result: Result{ID: StaleID, Layer: Platform, Component: "operator",
			Severity: Fail, Detail: detail}, Since: st.Checked, Confirmed: true})
	}
	return st, nil
}
