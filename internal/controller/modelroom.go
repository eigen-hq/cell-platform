package controller

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// ModelRoom tells, every 30 seconds, what memory each machine has for new
// copies of a model (E-281): what it offers pods and what the pods on it
// ask for, the numbers the scheduler places a copy by.
type ModelRoom struct {
	Client client.Client
	// Reader lists uncached: the operator may list pods across the cell,
	// not watch them.
	Reader client.Reader
}

func (m *ModelRoom) Start(ctx context.Context) error {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		if err := m.Sync(ctx); err != nil {
			ctrl.Log.Error(err, "writing the machines' room for models")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Sync writes the room once.
func (m *ModelRoom) Sync(ctx context.Context) error {
	var nodes corev1.NodeList
	var pods corev1.PodList
	for _, l := range []client.ObjectList{&nodes, &pods} {
		if err := m.Reader.List(ctx, l); err != nil {
			return err
		}
	}
	b, err := json.Marshal(machineRoom(nodes.Items, pods.Items))
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsRoom},
		Data: map[string]string{cell.ModelsRoomKey: string(b)}}
	_, err = serverApply(ctx, m.Client, cm)
	return err
}

// machineRoom is each machine's memory for pods and what the pods on it
// ask for, by name.
func machineRoom(nodes []corev1.Node, pods []corev1.Pod) []cell.MachineRoom {
	out := make([]cell.MachineRoom, len(nodes))
	by := map[string]*cell.MachineRoom{}
	for i, n := range nodes {
		ready := slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
			return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
		})
		out[i] = cell.MachineRoom{Name: n.Name, Memory: n.Status.Allocatable.Memory().Value(), Open: ready && !n.Spec.Unschedulable}
		by[n.Name] = &out[i]
	}
	for i := range pods {
		p := &pods[i]
		r := by[p.Spec.NodeName]
		if r == nil || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		need := podMemory(p)
		r.Requested += need
		if p.Namespace == cell.SystemNamespace && p.Labels["app.kubernetes.io/component"] == "model" {
			if r.Models == nil {
				r.Models = map[string]int64{}
			}
			r.Models[cell.LocalModelPrefix+strings.TrimPrefix(p.Labels["app.kubernetes.io/name"], cell.ModelPrefix)] += need
		}
	}
	slices.SortFunc(out, func(a, b cell.MachineRoom) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// podMemory is the memory the scheduler holds for p: what its containers
// ask for, or its largest init container when that asks more, and its
// overhead.
// ponytail: an init container that keeps running (a sidecar) counts as an
// init container, not on top.
func podMemory(p *corev1.Pod) int64 {
	var n int64
	for _, c := range p.Spec.Containers {
		n += c.Resources.Requests.Memory().Value()
	}
	for _, c := range p.Spec.InitContainers {
		n = max(n, c.Resources.Requests.Memory().Value())
	}
	return n + p.Spec.Overhead.Memory().Value()
}
