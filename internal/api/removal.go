package api

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// removalPlan says up front what removing a machine does (E-352): what
// moves where, about how long it takes and what is at risk; or, in
// Refusal, why the cell cannot let it go.
type removalPlan struct {
	Machine string      `json:"machine"`
	Refusal string      `json:"refusal,omitempty"`
	Apps    []movingApp `json:"apps"`
	// Data is what the copies of volumes on the machine hold, in bytes.
	Data    int64    `json:"data"`
	Minutes int      `json:"minutes"`
	Risks   []string `json:"risks"`
}

// movingApp is an app that leaves the machine, and the machines that may
// take it.
type movingApp struct {
	Name string   `json:"name"`
	To   []string `json:"to"`
}

// copyRate is what a move copies a second between machines, for the
// estimate: WireGuard over the internet between hosters.
// ponytail: a fixed guess; measure it once moves run on real cells.
const copyRate = 30 << 20

// disk is a machine's Longhorn disks together, in bytes.
type disk struct {
	Size, Free int64
	// Held is what the copies of volumes on it hold.
	Held int64
}

// Room is what is left before Longhorn's 25 % line.
func (d disk) Room() int64 { return max(0, d.Free-d.Size/4) }

// disks are each machine's Longhorn disks; ok is false on a cell without
// Longhorn.
func (s *Server) disks(ctx context.Context) (map[string]disk, bool) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "longhorn.io", Version: "v1beta2", Kind: "NodeList"})
	if err := s.Kube.List(ctx, list, client.InNamespace("longhorn-system")); err != nil {
		return nil, false
	}
	out := map[string]disk{}
	for _, n := range list.Items {
		status, _, _ := unstructured.NestedMap(n.Object, "status", "diskStatus")
		d := out[n.GetName()]
		for _, raw := range status {
			m, _ := raw.(map[string]any)
			replicas, _ := m["scheduledReplica"].(map[string]any)
			for _, size := range replicas {
				d.Held += number(size)
			}
			d.Size += number(m["storageMaximum"])
			d.Free += number(m["storageAvailable"])
		}
		out[n.GetName()] = d
	}
	return out, true
}

// planRemoval works out what removing machine name does. The cell refuses
// its server, a machine that is not ready (an admin declares it gone
// instead, E-229), and one whose apps or volumes have nowhere to go: an
// app whose placement allows no other machine, apps whose memory requests
// fit on no other machine, volumes larger than the room on the others.
func (s *Server) planRemoval(ctx context.Context, name string) (*removalPlan, error) {
	var nodes corev1.NodeList
	if err := s.Kube.List(ctx, &nodes); err != nil {
		return nil, err
	}
	said, err := cell.ReadMachines(ctx, s.Kube)
	if err != nil {
		return nil, err
	}
	pods, err := s.cellPods(ctx)
	if err != nil {
		return nil, err
	}
	p := &removalPlan{Machine: name, Apps: []movingApp{}, Risks: []string{}}
	refuse := func(format string, a ...any) (*removalPlan, error) {
		p.Refusal = fmt.Sprintf(format, a...)
		return p, nil
	}
	i := slices.IndexFunc(nodes.Items, func(n corev1.Node) bool { return n.Name == name })
	if i < 0 {
		return nil, errorf(http.StatusNotFound, "no machine %q", name)
	}
	node := &nodes.Items[i]
	switch v := viewNode(node); {
	case v.Role == "server":
		return refuse("%s is the cell's server: the cell does not run without it", name)
	case said[name].Leaving != "":
		return refuse("%s is leaving the cell already", name)
	case !v.Ready:
		return refuse("%s is not ready: a machine that is away for good is declared gone instead", name)
	}
	// The memory each other machine has left: what the pods the API can
	// read request is taken.
	// ponytail: pods outside the apps' and the platform's namespaces
	// (Longhorn, k3s) are not counted; the scheduler has the last word.
	free := map[string]int64{}
	var others []*corev1.Node
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if n.Name != name && cell.NodeReady(n) && !n.Spec.Unschedulable && said[n.Name].Leaving == "" {
			others = append(others, n)
			free[n.Name] = n.Status.Allocatable.Memory().Value()
		}
	}
	need := map[string]int64{}
	for _, pod := range pods {
		mem := requested(&pod)
		if _, ok := free[pod.Spec.NodeName]; ok {
			free[pod.Spec.NodeName] -= mem
		}
		if app, ok := strings.CutPrefix(pod.Namespace, "app-"); ok && pod.Spec.NodeName == name {
			need[app] += mem
		}
	}
	// The largest app first, each to the machine with the most room.
	names := slices.SortedFunc(func(yield func(string) bool) {
		for app := range need {
			if !yield(app) {
				return
			}
		}
	}, func(a, b string) int { return cmp.Or(cmp.Compare(need[b], need[a]), strings.Compare(a, b)) })
	var apps []*cellv1.App
	for _, app := range names {
		var a cellv1.App
		if err := s.Kube.Get(ctx, client.ObjectKey{Name: app}, &a); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		var to []string
		best := ""
		for _, n := range others {
			if cell.Allows(&a.Spec, n, said[n.Name]) {
				to = append(to, n.Name)
				if best == "" || free[n.Name] > free[best] {
					best = n.Name
				}
			}
		}
		switch {
		case best == "":
			return refuse("%s has no other machine it may run on: it needs %s. Change where it runs, or add such a machine first", app, placeWords(&a.Spec))
		case free[best] < need[app]:
			return refuse("%s needs %s of memory; the most another machine it may run on has left is %s (%s). Add a machine first",
				app, resource.NewQuantity(need[app], resource.BinarySI), resource.NewQuantity(max(0, free[best]), resource.BinarySI), best)
		}
		free[best] -= need[app]
		p.Apps = append(p.Apps, movingApp{Name: app, To: to})
		apps = append(apps, &a)
	}
	if disks, ok := s.disks(ctx); ok {
		p.Data = disks[name].Held
		var left int64
		for _, n := range others {
			left += disks[n.Name].Room()
		}
		if p.Data > left {
			return refuse("its volumes hold %s; the other machines have room for %s. Add disk or a machine first",
				resource.NewQuantity(p.Data, resource.BinarySI), resource.NewQuantity(left, resource.BinarySI))
		}
	}
	p.Minutes = 2 + int(p.Data/copyRate/60)
	if len(p.Apps) > 0 {
		p.Risks = append(p.Risks, "Each app on it restarts once on another machine: about a minute without it.")
	}
	if p.Data > 0 {
		p.Risks = append(p.Risks, fmt.Sprintf("%s of data is copied over the network; the apps run meanwhile, a little slower.", resource.NewQuantity(p.Data, resource.BinarySI)))
	}
	for i, a := range apps {
		switch {
		case a.Status.Data != nil && a.Status.Data.Volumes > 0 && a.Status.LastBackup == nil:
			p.Risks = append(p.Risks, a.Name+" has no backup yet.")
		case a.Spec.SecondCopy && len(p.Apps[i].To) < 2:
			p.Risks = append(p.Risks, a.Name+" loses its second copy: no two other machines may hold it.")
		case len(p.Apps[i].To) == 1 && len(others) > 1:
			p.Risks = append(p.Risks, fmt.Sprintf("%s may then run only on %s: if that machine fails, it waits for it.", a.Name, p.Apps[i].To[0]))
		}
	}
	return p, nil
}

// requested is the memory a pod's containers request.
func requested(pod *corev1.Pod) int64 {
	var sum int64
	for _, c := range pod.Spec.Containers {
		sum += c.Resources.Requests.Memory().Value()
	}
	return sum
}

// placeWords says where an app may run, in the admin's words.
func placeWords(spec *cellv1.AppSpec) string {
	p := spec.Placement
	where := "a machine"
	switch {
	case p.Site != "" && p.Sensitive:
		where = "a trusted machine in site " + p.Site
	case p.Site != "":
		where = "a machine in site " + p.Site
	case p.Sensitive:
		where = "a trusted machine"
	case spec.Owner != "":
		where = "a machine that is not trusted"
	}
	if len(spec.Architectures) == 1 {
		where += " (" + string(spec.Architectures[0]) + ")"
	}
	return where
}

func (s *Server) removalPlanOf(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	p, err := s.planRemoval(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, p)
	return nil
}

// removeMachine starts removing a machine whose plan the cell accepts
// (E-352). The operator then moves its apps and volumes off it, stops k3s
// on it and deletes its Node; the machine's entry shows how far it got.
func (s *Server) removeMachine(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ctx := r.Context()
	p, err := s.planRemoval(ctx, r.PathValue("name"))
	if err != nil {
		return err
	}
	if p.Refusal != "" {
		return errorf(http.StatusConflict, "%s", p.Refusal)
	}
	if err := s.setLeaving(ctx, p.Machine, fmt.Sprintf("%d %s", s.now().Unix(), c.Username)); err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, p)
	return nil
}

// keepMachine stops a removal: the operator lets the machine take work
// again. What moved stays where it went.
func (s *Server) keepMachine(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	ctx := r.Context()
	name := r.PathValue("name")
	said, err := cell.ReadMachines(ctx, s.Kube)
	if err != nil {
		return err
	}
	var node corev1.Node
	if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &node); apierrors.IsNotFound(err) {
		return errorf(http.StatusNotFound, "no machine %q", name)
	} else if err != nil {
		return err
	}
	switch {
	case said[name].Leaving == "":
		return errorf(http.StatusConflict, "%s is not leaving", name)
	case node.Labels[cell.LabelLeave] != "":
		return errorf(http.StatusConflict, "%s is past the point of return: k3s is stopping on it", name)
	}
	if err := s.setLeaving(ctx, name, ""); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// setLeaving records in the machine's entry that it leaves, or no longer.
func (s *Server) setLeaving(ctx context.Context, name, leaving string) error {
	said, err := cell.ReadMachines(ctx, s.Kube)
	if err != nil {
		return err
	}
	m := said[name]
	m.Leaving = leaving
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{"data": map[string]string{name: string(raw)}})
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MachinesConfig}}
	return s.Kube.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch))
}
