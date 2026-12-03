package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

const (
	meshPolicy = "cell-mesh-policy"
	meshName   = "cell-mesh"
	// policyAnnotation on the mesh's pods names the policy they read.
	policyAnnotation = "cell.internal/policy"
)

// MeshReconciler writes the mesh's access rules (E-56): the people's
// devices reach each other, and of the cell's address the web ports and the
// ports apps open (E-206), nothing else of the machine. The router gets its
// route without a manual approval.
type MeshReconciler struct {
	client.Client
}

func (r *MeshReconciler) SetupWithManager(mgr ctrl.Manager) error {
	one := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: system(meshPolicy)}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("mesh").
		Watches(&corev1.ConfigMap{}, one, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == cell.SystemNamespace && (o.GetName() == "cell-config" || o.GetName() == meshPolicy)
		}))).
		Watches(&corev1.Service{}, one, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetLabels()[portLabel] != ""
		}))).
		Complete(r)
}

func (r *MeshReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	cfg, err := cell.LoadConfig(ctx, r)
	if err != nil {
		return ctrl.Result{}, err
	}
	if cfg.Address == "" {
		return ctrl.Result{}, nil // no mesh: the cell has no address of its own
	}
	var open corev1.ServiceList
	if err := r.List(ctx, &open, client.HasLabels{portLabel}); err != nil {
		return ctrl.Result{}, err
	}
	policy, err := meshRules(cfg.Address, open.Items)
	if err != nil {
		return ctrl.Result{}, err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: meshPolicy, Namespace: cell.SystemNamespace},
		Data: map[string]string{"policy.json": policy}}
	if _, err := serverApply(ctx, r.Client, cm); err != nil {
		return ctrl.Result{}, err
	}
	var dep appsv1.Deployment
	if err := r.Get(ctx, system(meshName), &dep); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err) // it reads the policy when it starts
	}
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(policy)))[:16]
	if dep.Spec.Template.Annotations[policyAnnotation] == sum {
		return ctrl.Result{}, nil
	}
	// ponytail: Headscale reads its policy only at start (or on SIGHUP), so a
	// changed port restarts it: tunnels stay, the relay is gone for some
	// seconds. A sidecar sending SIGHUP would spare that, should it matter.
	orig := dep.DeepCopy()
	if dep.Spec.Template.Annotations == nil {
		dep.Spec.Template.Annotations = map[string]string{}
	}
	dep.Spec.Template.Annotations[policyAnnotation] = sum
	return ctrl.Result{}, r.Patch(ctx, &dep, client.MergeFrom(orig))
}

type meshRule struct {
	Action string   `json:"action"`
	Src    []string `json:"src"`
	Proto  string   `json:"proto,omitempty"`
	Dst    []string `json:"dst"`
}

// meshRules is the Headscale policy for the cell's address and the ports
// apps hold open on it: the operator's port Services on that address (an
// app's own Service gets none, cell-external-ips).
func meshRules(address string, open []corev1.Service) (string, error) {
	members, host := []string{"autogroup:member"}, address+"/32"
	ports := map[string][]int32{}
	for _, svc := range open {
		if !slices.Contains(svc.Spec.ExternalIPs, address) {
			continue
		}
		for _, sp := range svc.Spec.Ports {
			proto := strings.ToLower(string(sp.Protocol))
			ports[proto] = append(ports[proto], sp.Port)
		}
	}
	acls := []meshRule{
		{Action: "accept", Src: members, Dst: []string{"autogroup:member:*"}},
		{Action: "accept", Src: members, Proto: "tcp", Dst: []string{host + ":80,443"}},
	}
	// Each app port rule names its protocol: one without opens both, and
	// 22/udp of an app would open the machine's SSH to every device.
	for _, proto := range []string{"tcp", "udp"} {
		if p := ports[proto]; len(p) > 0 {
			slices.Sort(p)
			var list []string
			for _, n := range slices.Compact(p) {
				list = append(list, strconv.Itoa(int(n)))
			}
			acls = append(acls, meshRule{Action: "accept", Src: members, Proto: proto, Dst: []string{host + ":" + strings.Join(list, ",")}})
		}
	}
	b, err := json.MarshalIndent(map[string]any{
		"tagOwners":     map[string][]string{"tag:cell": {}},
		"autoApprovers": map[string]any{"routes": map[string][]string{host: {"tag:cell"}}},
		"acls":          acls,
	}, "", "  ")
	return string(b), err
}
