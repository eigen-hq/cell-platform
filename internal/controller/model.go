package controller

import (
	"context"
	"errors"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// ModelReconciler runs each Model's copies (E-230): a StatefulSet of
// llama.cpp servers from Image, each with its own volume for the file, and
// a Service the model gateway reaches them at. NetworkPolicy cell-models
// (deploy/base/models.yaml) lets only the gateway in, which checks each
// key. Both belong to the Model and go with it.
type ModelReconciler struct {
	client.Client
	Image string
}

func (r *ModelReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// The operator may not watch StatefulSets across the cluster (E-70): it
	// reads its own and looks again.
	return ctrl.NewControllerManagedBy(mgr).For(&cellv1.Model{}).Complete(r)
}

func (r *ModelReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	m := &cellv1.Model{}
	if err := r.Get(ctx, req.NamespacedName, m); err != nil || !m.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if r.Image == "" {
		return ctrl.Result{}, errors.New("the model server's image is not set (LLM_IMAGE)")
	}
	name := cell.ModelPrefix + m.Name
	labels := map[string]string{"app.kubernetes.io/name": name, "app.kubernetes.io/component": "model"}
	owner := []metav1.OwnerReference{*metav1.NewControllerRef(m, cellv1.GroupVersion.WithKind("Model"))}
	meta := metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: name, Labels: labels, OwnerReferences: owner}
	storage := resource.MustParse("8Gi")
	if m.Spec.Storage != nil {
		storage = *m.Spec.Storage
	}
	replicas := ptr(int32(1))
	if m.Spec.Replicas != nil {
		replicas = m.Spec.Replicas
	}
	svc := &corev1.Service{ObjectMeta: meta, Spec: corev1.ServiceSpec{
		Selector: labels,
		Ports:    []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromString("http")}},
	}}
	sts := &appsv1.StatefulSet{ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{
		Replicas:    replicas,
		ServiceName: name,
		Selector:    &metav1.LabelSelector{MatchLabels: labels},
		// The copies download at once, not one after the other.
		PodManagementPolicy: appsv1.ParallelPodManagement,
		// A removed model frees its disk; a copy scaled away keeps its file
		// for when it comes back.
		PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
			WhenDeleted: appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
			WhenScaled:  appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
		},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels},
			Spec:       llamaPod(r.Image, m.Spec.File, cell.LocalModelPrefix+m.Name, m.Spec.Resources),
		},
		VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
			ObjectMeta: metav1.ObjectMeta{Name: "models"},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: storage}},
			},
		}},
	}}
	if _, err := serverApply(ctx, r.Client, svc, sts); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(sts), sts); err != nil {
		return ctrl.Result{}, err
	}
	// Why a copy waits is the scheduler's word: no machine has what it asks
	// for. The platform refuses nothing; it says so.
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(cell.SystemNamespace), client.MatchingLabels{"app.kubernetes.io/name": name}); err != nil {
		return ctrl.Result{}, err
	}
	// A changed spec replaces the copies: a copy counts once it runs the
	// StatefulSet's update revision, so agents wait for the new file.
	current := sts.Status.ObservedGeneration >= sts.Generation
	var st cellv1.ModelStatus
	for _, p := range pods.Items {
		for _, c := range p.Status.Conditions {
			switch {
			case c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue && current && p.DeletionTimestamp.IsZero() &&
				p.Labels[appsv1.ControllerRevisionHashLabelKey] == sts.Status.UpdateRevision:
				st.Ready++
			case c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && st.Waiting == "":
				st.Waiting = c.Message
			}
		}
	}
	if st != m.Status {
		orig := m.DeepCopy()
		m.Status = st
		if err := r.Status().Patch(ctx, m, client.MergeFrom(orig)); err != nil {
			return ctrl.Result{}, err
		}
	}
	if st.Ready < *replicas {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	return ctrl.Result{RequeueAfter: time.Minute}, nil
}
