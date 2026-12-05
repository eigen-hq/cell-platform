package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The probers of the cell, by probe (deploy/base/metrics.yaml): each runs
// in a pod of its own, whose egress reaches only what its probes need.
var probers = map[string]string{cell.ProbePublic: "cell-probes", cell.ProbeInside: "cell-probes-inside"}

// ProbeTargets keeps the collector's targets in step with the installed
// apps (E-310): two probes per app and the ingress's figures, each named
// with the machine the prober or the ingress runs on, so only that
// machine's collector reads it. Beside them it writes each app's routes
// as the ingress's metrics name them, for the API: every one it had while
// it is installed, so a changed route keeps the history of the one before.
type ProbeTargets struct {
	Client client.Client
}

func (p *ProbeTargets) Start(ctx context.Context) error {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		if err := p.Sync(ctx); err != nil {
			ctrl.Log.Error(err, "writing the probe targets")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// fileTarget is one entry of a file_sd file.
type fileTarget struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

// Sync writes the targets once.
func (p *ProbeTargets) Sync(ctx context.Context) error {
	targets := []fileTarget{}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ProbeTargetsConfigMap}}
	err := p.Client.Get(ctx, client.ObjectKeyFromObject(cm), cm)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	exists := err == nil
	known := map[string][]string{}
	if v := cm.Data[cell.IngressRoutersKey]; v != "" {
		if err := json.Unmarshal([]byte(v), &known); err != nil {
			return fmt.Errorf("%s: %w", cell.ProbeTargetsConfigMap, err)
		}
	}
	services := map[string][]string{}
	// The machine each prober runs on; a prober that does not run asks
	// nothing.
	node := map[string]string{}
	for probe, name := range probers {
		pods, err := p.running(ctx, cell.SystemNamespace, name)
		if err != nil {
			return err
		}
		if len(pods) > 0 {
			node[probe] = pods[0].Spec.NodeName
		}
	}
	var apps cellv1.AppList
	if err := p.Client.List(ctx, &apps); err != nil {
		return err
	}
	var ings networkingv1.IngressList
	if err := p.Client.List(ctx, &ings); err != nil {
		return err
	}
	slices.SortFunc(apps.Items, func(a, b cellv1.App) int { return cmp.Compare(a.Name, b.Name) })
	for _, app := range apps.Items {
		if app.DeletionTimestamp != nil {
			continue
		}
		named := known[app.Name]
		for _, ing := range ings.Items {
			if ing.Namespace == Namespace(app.Name) {
				named = append(named, ingressRouters(&ing)...)
			}
		}
		slices.Sort(named)
		if named = slices.Compact(named); len(named) > 0 {
			services[app.Name] = named
		}
		if app.Status.URL == "" {
			continue
		}
		// The app's own route, as the operator made it: its host and the
		// service and port it leads to.
		at := slices.IndexFunc(ings.Items, func(i networkingv1.Ingress) bool {
			return i.Namespace == Namespace(app.Name) && i.Name == app.Name
		})
		if at < 0 || len(ings.Items[at].Spec.Rules) == 0 || ings.Items[at].Spec.Rules[0].HTTP == nil || len(ings.Items[at].Spec.Rules[0].HTTP.Paths) == 0 {
			continue
		}
		rule := ings.Items[at].Spec.Rules[0]
		svc := rule.HTTP.Paths[0].Backend.Service
		if svc == nil {
			continue
		}
		path := app.Spec.Health.Path
		if path == "" {
			path = "/"
		}
		probe := func(kind, url string, extra map[string]string) {
			if node[kind] == "" {
				return
			}
			l := map[string]string{"__node": node[kind], "__metrics_path__": "/probe",
				"__param_module": kind, "__param_target": url, "app": app.Name, "probe": kind}
			maps.Copy(l, extra)
			targets = append(targets, fileTarget{Targets: []string{probers[kind] + "." + cell.SystemNamespace + ".svc.cluster.local:9115"}, Labels: l})
		}
		probe(cell.ProbePublic, app.Status.URL+"/", nil)
		probe(cell.ProbeInside, fmt.Sprintf("http://%s.%s.svc.cluster.local:%d%s", svc.Name, Namespace(app.Name), svc.Port.Number, path),
			map[string]string{"__param_hostname": rule.Host})
	}
	ingress, err := p.running(ctx, "kube-system", "traefik")
	if err != nil {
		return err
	}
	for _, pod := range ingress {
		for _, c := range pod.Spec.Containers {
			for _, port := range c.Ports {
				if port.Name == "metrics" {
					targets = append(targets, fileTarget{Targets: []string{fmt.Sprintf("%s:%d", pod.Status.PodIP, port.ContainerPort)},
						Labels: map[string]string{"__node": pod.Spec.NodeName, "__metrics_path__": "/metrics"}})
				}
			}
		}
	}
	data, err := json.MarshalIndent(targets, "", "  ")
	if err != nil {
		return err
	}
	byApp, err := json.Marshal(services)
	if err != nil {
		return err
	}
	want := map[string]string{"targets.json": string(data), cell.IngressRoutersKey: string(byApp)}
	switch {
	case !exists:
		cm.Data = want
		return p.Client.Create(ctx, cm)
	case maps.Equal(cm.Data, want):
		return nil
	}
	cm.Data = want
	return p.Client.Update(ctx, cm)
}

// ingressRouters are an ingress's routes as the ingress's metrics name
// them: Traefik's <namespace>-<ingress>-<host><path>@kubernetes, with every
// run of other characters than letters and digits one dash
// (provider.Normalize, Traefik v3.7), once for the plain entrypoint and
// once with the prefix websecure-: Traefik copies a route onto every
// entrypoint with a TLS default, as k3s's chart sets on websecure, under
// the entrypoint's name (seen on the test cell, k3s v1.37.2).
func ingressRouters(ing *networkingv1.Ingress) []string {
	var out []string
	for _, r := range ing.Spec.Rules {
		if r.HTTP == nil {
			continue
		}
		for _, p := range r.HTTP.Paths {
			name := strings.Join(strings.FieldsFunc(ing.Namespace+"-"+ing.Name+"-"+r.Host+p.Path, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsNumber(c) }), "-")
			out = append(out, name+"@kubernetes", "websecure-"+name+"@kubernetes")
		}
	}
	return out
}

// running lists the running pods named name (app.kubernetes.io/name) in ns.
func (p *ProbeTargets) running(ctx context.Context, ns, name string) ([]corev1.Pod, error) {
	var pods corev1.PodList
	if err := p.Client.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app.kubernetes.io/name": name}); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(pods.Items, func(p corev1.Pod) bool {
		return p.Status.Phase != corev1.PodRunning || p.Spec.NodeName == "" || p.Status.PodIP == "" || p.DeletionTimestamp != nil
	}), nil
}
