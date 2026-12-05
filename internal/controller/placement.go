package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// trustedTag is the Longhorn tag of a trusted machine, where a sensitive
// app's volumes keep their copies.
const trustedTag = "cell-trusted"

// labelMachines puts what admins said about the machines on their Nodes,
// where the scheduler places apps by it, and on a Longhorn cell as the
// machine's Longhorn tags (its site, trustedTag), where an app's volumes
// keep their copies (keepCopies). The entry of a machine whose Node is
// gone goes too: a machine that joins under its name later is not trusted
// for it.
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
	for name := range said {
		if !slices.ContainsFunc(nodes.Items, func(n corev1.Node) bool { return n.Name == name }) {
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MachinesConfig}}
			patch := fmt.Sprintf(`{"data":{%s:null}}`, strconv.Quote(name))
			errs = append(errs, client.IgnoreNotFound(h.Patch(ctx, cm, client.RawPatch(types.MergePatchType, []byte(patch)))))
		}
	}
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
			errs = append(errs, h.tagMachine(ctx, n.Name, dataTags(m.Site, m.Trusted)))
		}
	}
	return errors.Join(errs...)
}

// dataTags are the Longhorn tags of a machine in site, trusted or not; as
// a volume's node selector, the tags a machine needs to hold its copies.
func dataTags(site string, trusted bool) []string {
	tags := []string{}
	if site != "" {
		tags = append(tags, site)
	}
	if trusted {
		tags = append(tags, trustedTag)
	}
	return tags
}

// tagMachine sets the Longhorn tags of a machine.
func (h *HealthChecker) tagMachine(ctx context.Context, name string, want []string) error {
	ln := &unstructured.Unstructured{}
	ln.SetGroupVersionKind(gvkLonghornNode)
	if err := h.Reader.Get(ctx, client.ObjectKey{Namespace: "longhorn-system", Name: name}, ln); err != nil {
		return client.IgnoreNotFound(err) // Longhorn has not seen it yet
	}
	have, _, _ := unstructured.NestedStringSlice(ln.Object, "spec", "tags")
	if slices.Equal(have, want) {
		return nil
	}
	raw, err := json.Marshal(map[string]any{"spec": map[string]any{"tags": want}})
	if err != nil {
		return err
	}
	return h.Patch(ctx, ln, client.RawPatch(types.MergePatchType, raw))
}
