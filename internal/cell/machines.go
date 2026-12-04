package cell

import (
	"context"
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

// Machines counts the ready, schedulable machines that can run an app of
// the architectures archs (any machine if archs is empty).
func Machines(ctx context.Context, rd client.Reader, archs []cellv1.Architecture) (int, error) {
	var nodes corev1.NodeList
	if err := rd.List(ctx, &nodes); err != nil {
		return 0, err
	}
	n := 0
	for _, node := range nodes.Items {
		arch := cellv1.Architecture(node.Labels[corev1.LabelArchStable])
		if NodeReady(&node) && !node.Spec.Unschedulable && (len(archs) == 0 || slices.Contains(archs, arch)) {
			n++
		}
	}
	return n, nil
}
