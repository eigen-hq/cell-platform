package cell

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// MachinesGone is the ConfigMap in the system namespace with the machines
// an admin declared gone (E-229): Node name -> "<unix seconds> <admin>".
// The API adds a machine, the operator moves the apps off it and takes it
// out again once the machine is back or its Node is deleted.
const MachinesGone = "cell-machines-gone"

func NodeReady(n *corev1.Node) bool {
	return slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

// MachinesConfig is the ConfigMap in the system namespace with what an
// admin says about each machine (E-350): Node name -> JSON Machine. The
// API writes it, the operator puts it on the Node as labels.
const MachinesConfig = "cell-machines"

// Labels the operator puts on a Node from its Machine entry. A kubelet may
// not set labels under node-restriction.kubernetes.io/ on its own Node
// (NodeRestriction admission), so a machine cannot claim a site or trust
// for itself. The zone is the site as well: Longhorn puts a second copy in
// another zone where it can (E-244).
const (
	LabelSite    = "node-restriction.kubernetes.io/cell-site"
	LabelTrusted = "node-restriction.kubernetes.io/cell-trusted"
)

// Machine is what an admin says about a machine (E-350).
type Machine struct {
	// Site is a short name the admin picks: a country, city, office or hoster.
	Site string `json:"site,omitempty"`
	// Trusted: sensitive apps may run on it, personal apps never do.
	Trusted bool `json:"trusted,omitempty"`
	// Leaving: an admin removes it (E-352), "<unix seconds> <admin>".
	Leaving string `json:"leaving,omitempty"`
}

// Labels of a machine an admin removes (E-352): the operator sets leaving
// while it moves everything off, leave once nothing is left, which starts
// the cell-leave pod there that stops k3s.
const (
	LabelLeaving = "node-restriction.kubernetes.io/cell-leaving"
	LabelLeave   = "node-restriction.kubernetes.io/cell-leave"
)

// ReadMachines reads what admins said about the machines, by Node name.
func ReadMachines(ctx context.Context, rd client.Reader) (map[string]Machine, error) {
	var cm corev1.ConfigMap
	if err := rd.Get(ctx, client.ObjectKey{Namespace: SystemNamespace, Name: MachinesConfig}, &cm); err != nil {
		return map[string]Machine{}, client.IgnoreNotFound(err)
	}
	out := make(map[string]Machine, len(cm.Data))
	for name, raw := range cm.Data {
		var m Machine
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return nil, fmt.Errorf("%s: machine %s: %w", MachinesConfig, name, err)
		}
		out[name] = m
	}
	return out, nil
}

// Allows tells whether an app of spec (owner: a personal app) may run on
// node n, which an admin described as m: its architecture, its site, a
// trusted machine for a sensitive app, never one for a personal app.
func Allows(spec *cellv1.AppSpec, n *corev1.Node, m Machine) bool {
	arch := cellv1.Architecture(n.Labels[corev1.LabelArchStable])
	p := spec.Placement
	return (len(spec.Architectures) == 0 || slices.Contains(spec.Architectures, arch)) &&
		(p.Site == "" || p.Site == m.Site) &&
		(!p.Sensitive || m.Trusted) && (spec.Owner == "" || !m.Trusted)
}

// Machines counts the ready, schedulable machines an app of spec may run on.
func Machines(ctx context.Context, rd client.Reader, spec *cellv1.AppSpec) (int, error) {
	var nodes corev1.NodeList
	if err := rd.List(ctx, &nodes); err != nil {
		return 0, err
	}
	said, err := ReadMachines(ctx, rd)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, node := range nodes.Items {
		if m := said[node.Name]; NodeReady(&node) && !node.Spec.Unschedulable && m.Leaving == "" && Allows(spec, &node, m) {
			n++
		}
	}
	return n, nil
}
