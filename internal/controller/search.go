package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// SearchReconciler runs the cell's own search engine (SearXNG, E-359)
// while ConfigMap cell.WebAccess switches web access on, and scales it to
// nothing when it is off: no pod runs for a cell that does not use it. It
// asks public search engines without an account; NetworkPolicy cell-search
// (deploy/base/web.yaml) lets only the API in and nothing inside the cell
// out.
type SearchReconciler struct {
	client.Client
	Image string
}

func (r *SearchReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("search").
		For(&corev1.ConfigMap{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == cell.SystemNamespace && o.GetName() == cell.WebAccess
		}))).Complete(r)
}

// searchSettings keeps SearXNG's defaults and answers in JSON only, to the
// API; no limiter, as nobody else reaches it. Wikipedia's engines want a
// contact: the cell's address. The Tor engines cannot work here.
const searchSettings = `use_default_settings:
  engines:
    remove: [ahmia, torch]
general:
  instance_name: %s
  contact_url: https://%s
  enable_metrics: false
search:
  formats: [json]
  autocomplete: ""
server:
  limiter: false
  public_instance: false
  image_proxy: false
outgoing:
  request_timeout: 4.0
`

func (r *SearchReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	var cm corev1.ConfigMap
	if err := r.Get(ctx, system(cell.WebAccess), &cm); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	on := cell.WebOn(cm.Data)
	if on && r.Image == "" {
		return ctrl.Result{}, errors.New("the search engine's image is not set (SEARCH_IMAGE)")
	}
	if !on {
		// Scaled to nothing, not removed: the operator creates and patches
		// what it runs in the system namespace, it does not delete it.
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.Search}}
		err := r.Patch(ctx, d, client.RawPatch("application/merge-patch+json", []byte(`{"spec":{"replicas":0}}`)))
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	cfg, err := cell.LoadConfig(ctx, r)
	if err != nil {
		return ctrl.Result{}, err
	}
	labels := map[string]string{"app.kubernetes.io/name": cell.Search, "app.kubernetes.io/component": "search"}
	meta := metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.Search, Labels: labels}
	settings := &corev1.ConfigMap{ObjectMeta: meta, Data: map[string]string{"settings.yml": fmt.Sprintf(searchSettings, cfg.Domain, cfg.Domain)}}
	svc := &corev1.Service{ObjectMeta: meta, Spec: corev1.ServiceSpec{
		Selector: labels,
		Ports:    []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromString("http")}},
	}}
	dep := &appsv1.Deployment{ObjectMeta: meta, Spec: appsv1.DeploymentSpec{
		Replicas: ptr(int32(1)),
		Selector: &metav1.LabelSelector{MatchLabels: labels},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{"cell.internal/settings": fmt.Sprintf("%x", sha256.Sum256([]byte(settings.Data["settings.yml"])))[:16]}},
			Spec:       searchPod(r.Image),
		},
	}}
	_, err = serverApply(ctx, r.Client, settings, svc, dep)
	return ctrl.Result{}, err
}

// searchPod runs SearXNG as its own user on a read-only root. Its secret
// key signs nothing the cell keeps (no image proxy, no sessions), so each
// start makes a new one instead of a Secret ($$ keeps Kubernetes from
// reading $( as a variable).
func searchPod(image string) corev1.PodSpec {
	return corev1.PodSpec{
		EnableServiceLinks:           ptr(false),
		AutomountServiceAccountToken: ptr(false),
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(977)), RunAsGroup: ptr(int64(977)),
			FSGroup: ptr(int64(977)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers: []corev1.Container{{
			Name:    "searxng",
			Image:   image,
			Command: []string{"/bin/sh", "-c", `export SEARXNG_SECRET="$$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"; exec /usr/local/searxng/entrypoint.sh`},
			Env: []corev1.EnvVar{
				{Name: "GRANIAN_HOST", Value: "0.0.0.0"},
				{Name: "FORCE_OWNERSHIP", Value: "false"},
			},
			Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
			ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: "/healthz", Port: intstr.FromString("http")}}, PeriodSeconds: 10},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "settings", MountPath: "/etc/searxng/settings.yml", SubPath: "settings.yml", ReadOnly: true},
				{Name: "cache", MountPath: "/var/cache/searxng"},
				{Name: "tmp", MountPath: "/tmp"},
			},
			// ponytail: memory measured once on a laptop (about 150 MiB);
			// the limit leaves room for many engines at once.
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20m"), corev1.ResourceMemory: resource.MustParse("160Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
			},
			SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr(false), ReadOnlyRootFilesystem: ptr(true),
				Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
		}},
		Volumes: []corev1.Volume{
			{Name: "settings", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: cell.Search}}}},
			{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
	}
}
