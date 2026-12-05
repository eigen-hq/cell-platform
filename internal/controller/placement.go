package controller

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

var gvkLonghornNode = gvkReplicaList.GroupVersion().WithKind("Node")

// machineLabels are the labels a machine carries for what an admin said
// about it (E-350); an empty value removes the label. The zone is the site
// too, so Longhorn keeps a second copy in another site where it can.
func machineLabels(m cell.Machine) map[string]string {
	trusted := ""
	if m.Trusted {
		trusted = "true"
	}
	return map[string]string{cell.LabelSite: m.Site, corev1.LabelTopologyZone: m.Site, cell.LabelTrusted: trusted}
}

// labelMachines puts what admins said about the machines on their Nodes,
// where the scheduler places apps by it, and on a Longhorn cell the site
// as the machine's Longhorn tag, where a site-bound app's volumes keep
// their copies (keepCopies).
func (h *HealthChecker) labelMachines(ctx context.Context, cfg cell.Config) error {
	said, err := cell.ReadMachines(ctx, h.Reader)
	if err != nil {
		return err
	}
	var nodes corev1.NodeList
	if err := h.Reader.List(ctx, &nodes); err != nil {
		return err
	}
	var errs []error
	for _, n := range nodes.Items {
		m := said[n.Name]
		patch := map[string]any{}
		for k, v := range machineLabels(m) {
			switch {
			case v == "" && n.Labels[k] != "":
				patch[k] = nil
			case v != "" && n.Labels[k] != v:
				patch[k] = v
			}
		}
		if len(patch) > 0 {
			raw, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": patch}})
			if err == nil {
				err = h.Patch(ctx, &n, client.RawPatch(types.MergePatchType, raw))
			}
			errs = append(errs, err)
		}
		if cfg.Storage == "longhorn" {
			errs = append(errs, h.tagMachine(ctx, n.Name, m.Site))
		}
	}
	return errors.Join(errs...)
}

// tagMachine sets the Longhorn tags of a machine to its site, or none.
func (h *HealthChecker) tagMachine(ctx context.Context, name, site string) error {
	ln := &unstructured.Unstructured{}
	ln.SetGroupVersionKind(gvkLonghornNode)
	if err := h.Reader.Get(ctx, client.ObjectKey{Namespace: "longhorn-system", Name: name}, ln); err != nil {
		return client.IgnoreNotFound(err) // Longhorn has not seen it yet
	}
	have, _, _ := unstructured.NestedStringSlice(ln.Object, "spec", "tags")
	want := []string{}
	if site != "" {
		want = []string{site}
	}
	if slices.Equal(have, want) || len(have) == 0 && len(want) == 0 {
		return nil
	}
	raw, err := json.Marshal(map[string]any{"spec": map[string]any{"tags": want}})
	if err != nil {
		return err
	}
	return h.Patch(ctx, ln, client.RawPatch(types.MergePatchType, raw))
}
