package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// removeMachines moves everything off the machines an admin removes, step
// by step on each pass: it cordons the machine, has Longhorn move the
// copies of its volumes away, deletes the pods of apps and of the platform
// on it (their workloads start them elsewhere), and once nothing is left
// labels it to leave, so the cell-leave pod stops k3s there; the Node goes
// once the machine is no longer ready, and its entry with it. A removal an
// admin stopped gives the machine back its work.
func (h *HealthChecker) removeMachines(ctx context.Context, cfg cell.Config) error {
	said, err := cell.ReadMachines(ctx, h.Reader)
	if err != nil {
		return err
	}
	var nodes corev1.NodeList
	if err := h.Reader.List(ctx, &nodes); err != nil {
		return err
	}
	var errs []error
	present := map[string]bool{}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		present[n.Name] = true
		switch {
		case said[n.Name].Leaving != "":
			errs = append(errs, h.moveOffLeaving(ctx, n, cfg))
		case n.Labels[cell.LabelLeaving] != "" && n.Labels[cell.LabelLeave] == "":
			errs = append(errs, h.keepMachine(ctx, n, cfg))
		}
	}
	for name, m := range said {
		if m.Leaving != "" && !present[name] {
			cm := &corev1.ConfigMap{}
			cm.Namespace, cm.Name = cell.SystemNamespace, cell.MachinesConfig
			patch := fmt.Sprintf(`{"data":{%s:null}}`, strconv.Quote(name))
			errs = append(errs, client.IgnoreNotFound(h.Patch(ctx, cm, client.RawPatch(types.MergePatchType, []byte(patch)))))
		}
	}
	return errors.Join(errs...)
}

func (h *HealthChecker) moveOffLeaving(ctx context.Context, n *corev1.Node, cfg cell.Config) error {
	if n.Labels[cell.LabelLeave] != "" && !cell.NodeReady(n) {
		return client.IgnoreNotFound(h.Delete(ctx, n))
	}
	if n.Labels[cell.LabelLeaving] == "" || !n.Spec.Unschedulable {
		base := n.DeepCopy()
		if n.Labels == nil {
			n.Labels = map[string]string{}
		}
		n.Labels[cell.LabelLeaving], n.Spec.Unschedulable = "true", true
		if err := h.Patch(ctx, n, client.MergeFrom(base)); err != nil {
			return err
		}
	}
	held := 0
	if cfg.Storage == "longhorn" {
		var err error
		if held, err = h.longhornLeave(ctx, n.Name, true); err != nil {
			return err
		}
	}
	left, err := h.deletePodsOn(ctx, n.Name)
	if err != nil || left > 0 || held > 0 || n.Labels[cell.LabelLeave] != "" {
		return err
	}
	base := n.DeepCopy()
	n.Labels[cell.LabelLeave] = "true"
	return h.Patch(ctx, n, client.MergeFrom(base))
}

// keepMachine gives a machine whose removal an admin stopped its work back.
func (h *HealthChecker) keepMachine(ctx context.Context, n *corev1.Node, cfg cell.Config) error {
	if cfg.Storage == "longhorn" {
		if _, err := h.longhornLeave(ctx, n.Name, false); err != nil {
			return err
		}
	}
	base := n.DeepCopy()
	delete(n.Labels, cell.LabelLeaving)
	n.Spec.Unschedulable = false
	return h.Patch(ctx, n, client.MergeFrom(base))
}

// longhornLeave has Longhorn move every copy of a volume off a machine
// (no new ones there, the ones there evicted), or take copies again; it
// counts the copies still there.
func (h *HealthChecker) longhornLeave(ctx context.Context, name string, leave bool) (int, error) {
	ln := &unstructured.Unstructured{}
	ln.SetGroupVersionKind(gvkLonghornNode)
	if err := h.Reader.Get(ctx, client.ObjectKey{Namespace: "longhorn-system", Name: name}, ln); err != nil {
		return 0, client.IgnoreNotFound(err)
	}
	allow, _, _ := unstructured.NestedBool(ln.Object, "spec", "allowScheduling")
	evict, _, _ := unstructured.NestedBool(ln.Object, "spec", "evictionRequested")
	if allow == leave || evict != leave {
		raw, err := json.Marshal(map[string]any{"spec": map[string]any{"allowScheduling": !leave, "evictionRequested": leave}})
		if err == nil {
			err = h.Patch(ctx, ln, client.RawPatch(types.MergePatchType, raw))
		}
		if err != nil {
			return 0, err
		}
	}
	held := 0
	disks, _, _ := unstructured.NestedMap(ln.Object, "status", "diskStatus")
	for _, d := range disks {
		m, _ := d.(map[string]any)
		replicas, _ := m["scheduledReplica"].(map[string]any)
		held += len(replicas)
	}
	return held, nil
}

// deletePodsOn deletes the pods of apps and of the platform on a machine,
// and counts those still there. A DaemonSet's pod belongs on every machine
// and a Job's (a backup) finishes where it runs; neither is deleted, and
// only a Job's that still runs is waited for.
func (h *HealthChecker) deletePodsOn(ctx context.Context, name string) (int, error) {
	var apps cellv1.AppList
	if err := h.List(ctx, &apps); err != nil {
		return 0, err
	}
	namespaces := []string{cell.SystemNamespace}
	for _, a := range apps.Items {
		namespaces = append(namespaces, Namespace(a.Name))
	}
	left := 0
	var errs []error
	for _, ns := range namespaces {
		var pods corev1.PodList
		if err := h.Reader.List(ctx, &pods, client.InNamespace(ns)); err != nil {
			errs = append(errs, err)
			continue
		}
		for i := range pods.Items {
			p := &pods.Items[i]
			if p.Spec.NodeName != name || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
				continue
			}
			owner := ""
			if ref := metav1.GetControllerOf(p); ref != nil {
				owner = ref.Kind
			}
			switch owner {
			case "DaemonSet":
				continue
			case "Job":
				left++
				continue
			}
			left++
			if p.DeletionTimestamp.IsZero() {
				errs = append(errs, client.IgnoreNotFound(h.Delete(ctx, p)))
			}
		}
	}
	return left, errors.Join(errs...)
}
