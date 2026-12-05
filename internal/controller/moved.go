package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// outOfService marks a machine declared gone (E-229). Kubernetes then
// deletes the pods on it and detaches their volumes (non-graceful node
// shutdown), so they can start on another machine.
var outOfService = corev1.Taint{Key: corev1.TaintNodeOutOfService, Value: "nodeshutdown", Effect: corev1.TaintEffectNoExecute}

var gvkReplicaList = schema.GroupVersionKind{Group: "longhorn.io", Version: "v1beta2", Kind: "ReplicaList"}

// moveOff moves the apps off the machines an admin declared gone (E-229).
// It marks each one out of service and restores every app that lost a
// volume with it from the app's last backup. A machine that is back
// loses the mark; a machine that is back or whose Node is deleted leaves
// the list.
func (h *HealthChecker) moveOff(ctx context.Context, cfg cell.Config) error {
	var cm corev1.ConfigMap
	if err := h.Reader.Get(ctx, system(cell.MachinesGone), &cm); err != nil {
		return client.IgnoreNotFound(err)
	}
	var errs []error
	var down []string
	for name := range cm.Data {
		var n corev1.Node
		err := h.Reader.Get(ctx, client.ObjectKey{Name: name}, &n)
		switch {
		case apierrors.IsNotFound(err):
			errs = append(errs, h.forget(ctx, name))
		case err != nil:
			errs = append(errs, err)
		case cell.NodeReady(&n):
			// It is back: the mark goes first, so a machine on the list
			// never runs without being moved off or freed again.
			err := h.markOutOfService(ctx, &n, false)
			if err == nil {
				err = h.forget(ctx, name)
			}
			errs = append(errs, err)
		default:
			errs = append(errs, h.markOutOfService(ctx, &n, true))
			down = append(down, name)
		}
	}
	// One machine cells keep their volumes on it (local-path): there is
	// nowhere else to move them.
	if len(down) == 0 || cfg.Storage != "longhorn" {
		return errors.Join(errs...)
	}
	lost, err := lostVolumes(ctx, h.Reader, down)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	var apps cellv1.AppList
	if err := h.List(ctx, &apps); err != nil {
		return errors.Join(append(errs, err)...)
	}
	var restores cellv1.RestoreList
	if err := h.List(ctx, &restores); err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, app := range apps.Items {
		if !app.DeletionTimestamp.IsZero() {
			continue
		}
		claims, err := lostClaims(ctx, h.Reader, Namespace(app.Name), lost)
		var machine string
		switch {
		case err != nil:
			errs = append(errs, err)
			continue
		case len(claims) > 0:
			machine = lost[claims[0].Spec.VolumeName]
		default:
			// A move that failed after it made the lost volumes again.
			prev := failedMove(restores.Items, app.Name, string(app.UID), "")
			if prev == nil || !slices.Contains(down, prev.Spec.Machine) {
				continue
			}
			machine = prev.Spec.Machine
		}
		since, _, _ := strings.Cut(cm.Data[machine], " ")
		rs := &cellv1.Restore{
			ObjectMeta: metav1.ObjectMeta{Name: "moved-" + app.Name + "-" + since},
			Spec:       cellv1.RestoreSpec{App: app.Name, Backup: "latest", Machine: machine},
		}
		// One restore per declaration: one that failed is retried when the
		// machine is declared gone again.
		if err := h.Create(ctx, rs); err != nil && !apierrors.IsAlreadyExists(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// forget takes a machine off the list of machines declared gone.
func (h *HealthChecker) forget(ctx context.Context, name string) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MachinesGone}}
	patch := fmt.Sprintf(`{"data":{%s:null}}`, strconv.Quote(name))
	return client.IgnoreNotFound(h.Patch(ctx, cm, client.RawPatch(types.MergePatchType, []byte(patch))))
}

// markOutOfService sets or removes the out-of-service taint of a machine.
func (h *HealthChecker) markOutOfService(ctx context.Context, n *corev1.Node, set bool) error {
	has := slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.MatchTaint(&outOfService) })
	if has == set {
		return nil
	}
	base := n.DeepCopy()
	if set {
		n.Spec.Taints = append(n.Spec.Taints, outOfService)
	} else {
		n.Spec.Taints = slices.DeleteFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.MatchTaint(&outOfService) })
	}
	return h.Patch(ctx, n, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// readyMachine tells whether a ready, schedulable machine carries labels sel.
func readyMachine(ctx context.Context, rd client.Reader, sel map[string]string) (bool, error) {
	var nodes corev1.NodeList
	if err := rd.List(ctx, &nodes, client.MatchingLabels(sel)); err != nil {
		return false, err
	}
	return slices.ContainsFunc(nodes.Items, func(n corev1.Node) bool { return cell.NodeReady(&n) && !n.Spec.Unschedulable }), nil
}

// lostVolumes maps each Longhorn volume that had a copy on one of the gone
// machines and has no good copy on another to a gone machine it was on.
func lostVolumes(ctx context.Context, rd client.Reader, gone []string) (map[string]string, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvkReplicaList)
	if err := rd.List(ctx, list, client.InNamespace("longhorn-system")); err != nil {
		return nil, err
	}
	on, kept := map[string]string{}, map[string]bool{}
	for _, r := range list.Items {
		volume, _, _ := unstructured.NestedString(r.Object, "spec", "volumeName")
		node, _, _ := unstructured.NestedString(r.Object, "spec", "nodeID")
		healthy, _, _ := unstructured.NestedString(r.Object, "spec", "healthyAt")
		failed, _, _ := unstructured.NestedString(r.Object, "spec", "failedAt")
		switch {
		case slices.Contains(gone, node):
			on[volume] = node
		case node != "" && healthy != "" && failed == "":
			kept[volume] = true
		}
	}
	for v := range kept {
		delete(on, v)
	}
	return on, nil
}

// goneDown maps each machine declared gone that is still down (not ready,
// or its Node deleted) to the time of its declaration.
func goneDown(ctx context.Context, rd client.Reader) (map[string]string, error) {
	var cm corev1.ConfigMap
	if err := rd.Get(ctx, system(cell.MachinesGone), &cm); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	down := map[string]string{}
	for name, v := range cm.Data {
		var n corev1.Node
		if err := rd.Get(ctx, client.ObjectKey{Name: name}, &n); client.IgnoreNotFound(err) != nil {
			return nil, err
		} else if err == nil && cell.NodeReady(&n) {
			continue
		}
		down[name], _, _ = strings.Cut(v, " ")
	}
	return down, nil
}

// goneClaims names the claims among names in ns (all of them if names is
// nil) whose volume was lost with a machine declared gone and still down,
// and one such machine.
func goneClaims(ctx context.Context, rd client.Reader, ns string, names []string) ([]string, string, error) {
	since, err := goneDown(ctx, rd)
	if err != nil || len(since) == 0 {
		return nil, "", err
	}
	if cfg, err := cell.LoadConfig(ctx, rd); err != nil || cfg.Storage != "longhorn" {
		return nil, "", err
	}
	down := slices.Collect(maps.Keys(since))
	lost, err := lostVolumes(ctx, rd, down)
	if err != nil {
		return nil, "", err
	}
	claims, err := lostClaims(ctx, rd, ns, lost)
	if err != nil {
		return nil, "", err
	}
	var gone []string
	var machine string
	for _, p := range claims {
		if names == nil || slices.Contains(names, p.Name) {
			gone, machine = append(gone, p.Name), lost[p.Spec.VolumeName]
		}
	}
	return gone, machine, nil
}

// lostClaims lists the volume claims in ns whose volume is lost.
func lostClaims(ctx context.Context, rd client.Reader, ns string, lost map[string]string) ([]corev1.PersistentVolumeClaim, error) {
	var pvcs corev1.PersistentVolumeClaimList
	if err := rd.List(ctx, &pvcs, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	var out []corev1.PersistentVolumeClaim
	for _, p := range pvcs.Items {
		if _, ok := lost[p.Spec.VolumeName]; ok && p.Spec.VolumeName != "" && p.DeletionTimestamp.IsZero() {
			out = append(out, p)
		}
	}
	return out, nil
}

// recordLost finds what the app lost with the restore's machine: the
// database's volume, and the other claims as they were, so the restore
// can make them again. It reports whether anything was lost.
func (r *RestoreReconciler) recordLost(ctx context.Context, rs *cellv1.Restore, ns string) (bool, error) {
	rd := apiReader(r.Reader, r)
	// Only the declaration that made this move counts: a machine that came
	// back left the list, and one down again later (a reboot) is not gone.
	gone, err := goneDown(ctx, rd)
	if err != nil || !moveDeclared(gone, rs) {
		return false, err
	}
	// Declared gone again after a move failed: this one goes on from what
	// that one recorded (it may have made some lost claims again already),
	// with its backup and the app's workloads as they were before it
	// stopped them. So does a move off another machine that the failed one
	// gave way to before it started the app.
	var restores cellv1.RestoreList
	if err := rd.List(ctx, &restores); err != nil {
		return false, err
	}
	if prev := failedMove(restores.Items, rs.Spec.App, rs.Status.AppUID, rs.Name); prev != nil &&
		(prev.Spec.Machine == rs.Spec.Machine || prev.Status.Step == stepStart) {
		rs.Status.Lost, rs.Status.LostDatabase = prev.Status.Lost, prev.Status.LostDatabase
		rs.Status.Resolved, rs.Status.Replicas = prev.Status.Resolved, prev.Status.Replicas
	}
	// Every machine declared gone and down at once: an app with volumes on
	// two of them waits for neither.
	lost, err := lostVolumes(ctx, rd, slices.Collect(maps.Keys(gone)))
	if err != nil {
		return false, err
	}
	claims, err := lostClaims(ctx, rd, ns, lost)
	if err != nil {
		return false, err
	}
	for _, p := range claims {
		_, isDB := p.Labels["cnpg.io/cluster"]
		known := slices.ContainsFunc(rs.Status.Lost, func(l cellv1.LostClaim) bool { return l.Name == p.Name })
		if (isDB && !rs.Status.LostDatabase) || (!isDB && !known) {
			// More lost than the taken-over backup was checked for.
			rs.Status.Resolved = nil
		}
		if isDB {
			rs.Status.LostDatabase = true
		} else if !known {
			rs.Status.Lost = append(rs.Status.Lost, lostClaim(&p))
		}
	}
	return len(rs.Status.Lost) > 0 || rs.Status.LostDatabase, nil
}

// moveDeclared tells whether the declaration that made the move rs still
// stands in gone (from goneDown): a machine that came back left the list,
// and one declared gone again made another move.
func moveDeclared(gone map[string]string, rs *cellv1.Restore) bool {
	since, ok := gone[rs.Spec.Machine]
	return ok && rs.Name == "moved-"+rs.Spec.App+"-"+since
}

// failedMove is the app's last restore (skip left out) if it is a move
// that failed on the installation with uid after it recorded what was lost.
// Moves that recorded nothing (yet) and restores that failed before they
// touched data are left out: they repaired nothing.
func failedMove(restores []cellv1.Restore, app, uid, skip string) *cellv1.Restore {
	var last *cellv1.Restore
	for i := range restores {
		rs := &restores[i]
		repairs := len(rs.Status.Lost) > 0 || rs.Status.LostDatabase
		if rs.Spec.Machine == "" {
			repairs = rs.Status.Phase != cellv1.RunFailed ||
				!slices.Contains([]string{"", stepLookup, stepCheck, stepStop}, rs.Status.Step)
		}
		if rs.Spec.App == app && rs.Name != skip && repairs &&
			(last == nil || last.CreationTimestamp.Before(&rs.CreationTimestamp)) {
			last = rs
		}
	}
	if last == nil || last.Spec.Machine == "" || last.Status.Phase != cellv1.RunFailed || last.Status.AppUID != uid ||
		(len(last.Status.Lost) == 0 && !last.Status.LostDatabase) {
		return nil
	}
	return last
}

// lostClaim keeps what makes a claim again: the binding to its old volume
// and the marks of its provisioning go, the rest stays.
func lostClaim(p *corev1.PersistentVolumeClaim) cellv1.LostClaim {
	spec := p.Spec.DeepCopy()
	spec.VolumeName, spec.DataSource, spec.DataSourceRef = "", nil, nil
	var annotations map[string]string
	for k, v := range p.Annotations {
		switch {
		case strings.HasPrefix(k, "pv.kubernetes.io/"),
			k == "volume.kubernetes.io/selected-node",
			k == "volume.kubernetes.io/storage-provisioner",
			k == "volume.beta.kubernetes.io/storage-provisioner":
			continue
		}
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[k] = v
	}
	return cellv1.LostClaim{Name: p.Name, UID: string(p.UID), Labels: p.Labels, Annotations: annotations,
		OwnerReferences: p.OwnerReferences, Spec: *spec}
}

// replaceLost deletes the lost claims and makes them again, empty, on
// another machine. It reports whether all of them are new.
func (r *RestoreReconciler) replaceLost(ctx context.Context, rs *cellv1.Restore, ns string) (bool, error) {
	done := true
	for _, l := range rs.Status.Lost {
		var p corev1.PersistentVolumeClaim
		err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: l.Name}, &p)
		switch {
		case apierrors.IsNotFound(err):
			// Owners without blockOwnerDeletion: setting it needs the right
			// to update the owner's finalizers where the API server
			// enforces owner references.
			owners := slices.Clone(l.OwnerReferences)
			for i := range owners {
				owners[i].BlockOwnerDeletion = nil
			}
			p = corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: l.Name, Labels: l.Labels, Annotations: l.Annotations, OwnerReferences: owners},
				Spec:       l.Spec,
			}
			if err := r.Create(ctx, &p); err != nil && !apierrors.IsAlreadyExists(err) {
				return false, err
			}
			done = false
		case err != nil:
			return false, err
		case string(p.UID) == l.UID:
			if p.DeletionTimestamp.IsZero() {
				if err := r.Delete(ctx, &p, client.Preconditions{UID: &p.UID}); client.IgnoreNotFound(err) != nil {
					return false, err
				}
			}
			done = false
		case !p.DeletionTimestamp.IsZero():
			done = false
		}
	}
	return done, nil
}

// mountsLost tells whether a pod mounts one of the lost claims.
func mountsLost(spec *corev1.PodSpec, lost []cellv1.LostClaim) bool {
	return slices.ContainsFunc(spec.Volumes, func(v corev1.Volume) bool {
		return v.PersistentVolumeClaim != nil && slices.ContainsFunc(lost, func(l cellv1.LostClaim) bool {
			return l.Name == v.PersistentVolumeClaim.ClaimName
		})
	})
}

// movedClaims splits the lost claims into those the backup has and those
// that start empty.
func movedClaims(rs *cellv1.Restore) (restored, empty []string) {
	b := rs.Status.Resolved
	for _, l := range rs.Status.Lost {
		if b.Backup != "" && (!b.ClaimsRecorded || slices.Contains(b.Claims, l.Name)) {
			restored = append(restored, l.Name)
		} else {
			empty = append(empty, l.Name)
		}
	}
	return restored, empty
}

// movedMessage says what a move brought back and what starts empty.
func movedMessage(rs *cellv1.Restore, app *cellv1.App) string {
	restored, empty := movedClaims(rs)
	if rs.Status.LostDatabase {
		restored = append(restored, "the database")
	}
	// A MariaDB or MySQL comes back from its dump (E-301); the volume of
	// one the app no longer has starts empty, whatever a backup holds.
	var unused string
	if i := slices.Index(empty, mysqlName); i >= 0 && slices.ContainsFunc(rs.Status.Lost, isMySQLClaim) {
		empty = slices.Delete(empty, i, i+1)
		if lostMySQL(rs, app) && rs.Status.Resolved != nil && rs.Status.Resolved.Dump == app.Spec.Needs.Database.Engine {
			restored = append(restored, "the database")
		} else {
			unused = "; " + mysqlName + ", the volume of a database the app no longer has, started empty"
		}
	}
	msg := "moved off " + rs.Spec.Machine
	if len(restored) > 0 {
		msg += ": restored " + strings.Join(restored, ", ") + " from " + rs.Status.Resolved.Backup
	}
	if len(empty) > 0 {
		msg += "; " + strings.Join(empty, ", ") + " had no backup and started empty"
	}
	return msg + unused
}

// moveWaiting names the machine an app waits to move off, if any: a move
// whose declaration no longer stands moves nothing.
func moveWaiting(ctx context.Context, rd client.Reader, app string) (string, error) {
	var restores cellv1.RestoreList
	if err := rd.List(ctx, &restores); err != nil {
		return "", err
	}
	for _, rs := range restores.Items {
		if rs.Spec.App == app && rs.Spec.Machine != "" && (rs.Status.Phase == "" || rs.Status.Phase == cellv1.RunPending) {
			gone, err := goneDown(ctx, rd)
			if err != nil || moveDeclared(gone, &rs) {
				return rs.Spec.Machine, err
			}
		}
	}
	return "", nil
}

// stillHeld names the failed restore that holds the app once the move rs
// completed, if any; a restore that is not a move holds nothing more.
func (r *RestoreReconciler) stillHeld(ctx context.Context, rs *cellv1.Restore, app *cellv1.App) (string, error) {
	if rs.Spec.Machine == "" {
		return "", nil
	}
	var restores cellv1.RestoreList
	if err := r.List(ctx, &restores); err != nil {
		return "", err
	}
	if held := heldAfter(restores.Items, rs, app, r.now()); held != nil {
		return held.Name, nil
	}
	return "", nil
}

// heldAfter is the failed restore that still holds the app once rs
// completes at now: a move repairs only what its machine took.
func heldAfter(restores []cellv1.Restore, rs *cellv1.Restore, app *cellv1.App, now time.Time) *cellv1.Restore {
	done := rs.DeepCopy()
	done.Status.Phase, done.Status.CompletedAt = cellv1.RunCompleted, ptr(metav1.NewTime(now))
	items := []cellv1.Restore{*done}
	for _, o := range restores {
		if o.Name != rs.Name {
			items = append(items, o)
		}
	}
	if held := brokenRestores(items, app); len(held) > 0 {
		return held[len(held)-1]
	}
	return nil
}
