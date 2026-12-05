package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/garage"
)

// The cell's object storage (E-300): one Garage in cell-system, started by
// the operator when the first app needs a bucket. Its Service, ConfigMap,
// volume and NetworkPolicy are in deploy/base/bucket.yaml; the operator
// applies the Deployment and makes the Secret with its RPC secret and
// admin token. Each app gets a bucket and a key of its own, kept in the
// app's Secret cell-bucket.
const (
	bucketBlock     = "cell-s3"
	bucketSecret    = "cell-bucket"
	bucketS3Port    = 3900
	bucketAdminPort = 3903
	// bucketStage is where a backup or restore job holds the objects; a
	// claim name never starts with a dot.
	bucketStage = resticDataRoot + "/.bucket"
)

var (
	bucketHost = bucketBlock + "." + cell.SystemNamespace + ".svc.cluster.local"
	bucketURL  = fmt.Sprintf("http://%s:%d", bucketHost, bucketS3Port)
	// The annotations of the block's Deployment that hold the last image
	// that ran and the one whose rollout failed.
	annHealthyImage = cellv1.GroupVersion.Group + "/healthy-image"
	annFailedImage  = cellv1.GroupVersion.Group + "/failed-image"
)

// BucketImage is Garage's image, set once at start from GARAGE_IMAGE
// (pinned by digest, E-76).
var BucketImage string

// Buckets gives each app a bucket and a key that reaches only it;
// implemented by *garage.Client.
type Buckets interface {
	EnsureBucket(ctx context.Context, token, bucket, keyID, secret string, origins []string) error
	Snapshot(ctx context.Context, token string) error
	Buckets(ctx context.Context, token, prefix string) ([]string, error)
	DropBucket(ctx context.Context, token, bucket string) (bool, error)
}

func (r *AppReconciler) buckets() Buckets { return orGarage(r.Buckets) }

func orGarage(b Buckets) Buckets {
	if b != nil {
		return b
	}
	return &garage.Client{URL: fmt.Sprintf("http://%s:%d", bucketHost, bucketAdminPort), S3URL: bucketURL, Region: gatewayRegion,
		HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// dropBuckets deletes, with their objects, the buckets of namespace ns
// that its Secret cell-bucket does not name: all of them once ns is gone.
// It is how an app's bucket goes with its data (a personal app's removal,
// a removal with deleteData). done is false while one is being emptied.
func dropBuckets(ctx context.Context, c client.Reader, b Buckets, ns string) (bool, error) {
	var block corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: bucketBlock}, &block)
	if apierrors.IsNotFound(err) {
		return true, nil // the object storage never ran
	}
	if err != nil {
		return false, err
	}
	token := string(block.Data["adminToken"])
	names, err := b.Buckets(ctx, token, ns+"-")
	if err != nil || len(names) == 0 {
		return err == nil, err
	}
	// Listed first: an app installed again makes its Secret before its
	// bucket, so a bucket listed here is named by a Secret read after.
	var keep corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: bucketSecret}, &keep); client.IgnoreNotFound(err) != nil {
		return false, err
	}
	done := true
	for _, name := range names {
		// Only this namespace's form: app-x's prefix also starts app-x-y's.
		suffix := strings.TrimPrefix(name, ns+"-")
		if name == string(keep.Data["bucket"]) || len(suffix) != 6 || strings.Trim(suffix, "0123456789abcdef") != "" {
			continue
		}
		ok, err := b.DropBucket(ctx, token, name)
		if err != nil {
			return false, err
		}
		done = done && ok
	}
	return done, nil
}

// bucketApps wakes the apps with a bucket when the object storage changes:
// they wait for it to run.
func bucketApps(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		var apps cellv1.AppList
		if err := c.List(ctx, &apps); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "list apps for the object storage")
			return nil
		}
		var out []reconcile.Request
		for _, a := range apps.Items {
			if a.Spec.Needs.Bucket {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKey{Name: a.Name}})
			}
		}
		return out
	})
}

// ensureBucket runs the cell's object storage and gives the app its bucket
// and key; it returns what templates see as .bucket. Dropping needs.bucket
// keeps the bucket, its objects and the key, so a rollback finds them.
// origins are the app's addresses, which browsers may reach a public
// bucket from (E-305).
func (r *AppReconciler) ensureBucket(ctx context.Context, app *cellv1.App, cfg cell.Config, origins []string) (map[string]any, string, error) {
	token, wait, err := r.ensureBucketBlock(ctx)
	if err != nil || wait != "" {
		return nil, wait, err
	}
	key, err := r.ensureSecret(ctx, Namespace(app.Name), bucketSecret, corev1.SecretTypeOpaque, map[string]string{
		"bucket": bucketName(app), "accessKeyId": "GK" + randomHex(12), "secretAccessKey": randomHex(32),
	})
	if err != nil {
		return nil, "", err
	}
	// The namespace is the app's, a chart's too: its Secret names only a
	// bucket of the app's own form, never another app's.
	name := string(key["bucket"])
	if !bucketOf(app, name) {
		return nil, "", fmt.Errorf("secret %s names bucket %q, not one of app %s", bucketSecret, name, app.Name)
	}
	data := map[string]any{"url": bucketURL, "host": bucketHost, "port": fmt.Sprint(bucketS3Port), "name": name,
		"region": gatewayRegion, "secretName": bucketSecret}
	if !app.Spec.Needs.BucketPublic {
		origins = nil
	} else {
		data["publicUrl"] = "https://" + cfg.Host(bucketPublicSub)
	}
	with := strings.Join(append([]string{string(key["accessKeyId"]), string(key["secretAccessKey"])}, origins...), "\n")
	if v, ok := r.bucketSynced.Load(name); ok && v.(bucketSync).with == with && r.now().Sub(v.(bucketSync).at) < bucketResync {
		return data, "", nil
	}
	if err := r.buckets().EnsureBucket(ctx, token, name, string(key["accessKeyId"]), string(key["secretAccessKey"]), origins); err != nil {
		return nil, "", err
	}
	r.bucketSynced.Store(name, bucketSync{with: with, at: r.now()})
	return data, "", nil
}

type bucketSync struct {
	with string
	at   time.Time
}

// bucketResync is how often a bucket is ensured again without changes.
const bucketResync = 10 * time.Minute

// bucketOf tells whether name has the form of app's bucket: its
// namespace's name and six hex digits, never another app's.
func bucketOf(app *cellv1.App, name string) bool {
	suffix, ok := strings.CutPrefix(name, Namespace(app.Name)+"-")
	return ok && len(suffix) == 6 && strings.Trim(suffix, "0123456789abcdef") == ""
}

// bucketPublicSub is the cell's name for the object storage from outside.
const bucketPublicSub = "s3"

// publicBucketHost opens https://s3.<domain> to the object storage's S3
// port while a company app asks for a public bucket, and closes it when
// none does (E-305). It routes only those apps' buckets (path-style
// /<bucket>), never another's. Without cfg (an app's removal) it only
// closes or narrows.
func (r *AppReconciler) publicBucketHost(ctx context.Context, cfg *cell.Config) error {
	var apps cellv1.AppList
	if err := r.List(ctx, &apps); err != nil {
		return err
	}
	var buckets []string
	for _, a := range apps.Items {
		if a.Spec.Owner != "" || !a.Spec.Needs.Bucket || !a.Spec.Needs.BucketPublic || !a.DeletionTimestamp.IsZero() {
			continue
		}
		// Past the cache: the app's pass may have made its Secret just now.
		var key corev1.Secret
		err := apiReader(r.Reader, r).Get(ctx, client.ObjectKey{Namespace: Namespace(a.Name), Name: bucketSecret}, &key)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		if name := string(key.Data["bucket"]); bucketOf(&a, name) {
			buckets = append(buckets, name)
		}
	}
	slices.Sort(buckets)
	ing := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: bucketBlock}}
	if len(buckets) == 0 {
		return r.deleteOwn(ctx, ing)
	}
	host := ""
	var cur networkingv1.Ingress
	if err := r.Get(ctx, client.ObjectKeyFromObject(ing), &cur); err == nil && len(cur.Spec.Rules) == 1 {
		host = cur.Spec.Rules[0].Host
		var have []string
		for _, p := range cur.Spec.Rules[0].HTTP.Paths {
			have = append(have, strings.TrimPrefix(p.Path, "/"))
		}
		if (cfg == nil || host == cfg.Host(bucketPublicSub)) && slices.Equal(have, buckets) {
			return nil // as it should be: no write on every app's pass
		}
	} else if client.IgnoreNotFound(err) != nil {
		return err
	}
	if cfg != nil {
		host = cfg.Host(bucketPublicSub)
	}
	if host == "" {
		return nil // a removal opens nothing; the next app's pass does
	}
	if cfg != nil {
		if err := ensureACMEAccount(ctx, r.Client, *cfg, host); err != nil {
			return err
		}
	}
	prefix := networkingv1.PathTypePrefix
	var paths []networkingv1.HTTPIngressPath
	for _, b := range buckets {
		paths = append(paths, networkingv1.HTTPIngressPath{Path: "/" + b, PathType: &prefix, Backend: networkingv1.IngressBackend{
			Service: &networkingv1.IngressServiceBackend{Name: bucketBlock, Port: networkingv1.ServiceBackendPort{Name: "s3"}}}})
	}
	ing.Labels = map[string]string{"app.kubernetes.io/managed-by": "cell-operator"}
	ing.Annotations = map[string]string{"cert-manager.io/cluster-issuer": "cell"}
	ing.Spec = networkingv1.IngressSpec{
		IngressClassName: ptr("traefik"),
		TLS:              []networkingv1.IngressTLS{{Hosts: []string{host}, SecretName: bucketPublicSub + "-tls"}},
		Rules:            []networkingv1.IngressRule{{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: paths}}}},
	}
	_, err := r.apply(ctx, ing)
	return err
}

// bucketName is unique to the app's namespace: a fresh namespace gets a
// fresh bucket. App names have at most 40 characters, so it stays within
// S3's 63.
func bucketName(app *cellv1.App) string {
	return Namespace(app.Name) + "-" + randomHex(3)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return hex.EncodeToString(b)
}

// ensureBucketBlock runs Garage until it answers and returns its admin
// token. An update to a new image takes a snapshot of the metadata first;
// a rollout of it that fails goes back to the last image that ran, and the
// failed one is not tried again until another is pinned (E-300).
func (r *AppReconciler) ensureBucketBlock(ctx context.Context) (string, string, error) {
	if BucketImage == "" {
		return "", "", fmt.Errorf("the object storage's image is not set (GARAGE_IMAGE)")
	}
	s, err := r.systemSecret(ctx, bucketBlock, map[string]string{"rpcSecret": randomHex(32), "adminToken": token()})
	if err != nil {
		return "", "", err
	}
	tok := string(s["adminToken"])
	var cur appsv1.Deployment
	err = r.Get(ctx, system(bucketBlock), &cur)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", "", err
	}
	exists := err == nil
	healthy, failed := cur.Annotations[annHealthyImage], cur.Annotations[annFailedImage]
	running := ""
	if exists && len(cur.Spec.Template.Spec.Containers) > 0 {
		running = cur.Spec.Template.Spec.Containers[0].Image
	}
	if exists && rolledOut(&cur) {
		healthy = running
	}
	if exists && running != healthy && progressFailed(&cur) {
		failed = running
		ctrl.LoggerFrom(ctx).Info("object storage: the rollout failed, back to the last image that ran", "failed", running, "back to", healthy)
	}
	want := BucketImage
	if want == failed && healthy != "" {
		want = healthy
	}
	if exists && running != want && rolledOut(&cur) {
		if err := r.buckets().Snapshot(ctx, tok); err != nil {
			return "", "", fmt.Errorf("snapshot before the update: %w", err)
		}
	}
	applied, err := r.apply(ctx, bucketDeployment(want, healthy, failed))
	if err != nil {
		return "", "", err
	}
	var d appsv1.Deployment
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(findKind(applied, "Deployment").Object, &d); err != nil {
		return "", "", err
	}
	if !rolledOut(&d) {
		return "", "starting the object storage", nil
	}
	return tok, "", nil
}

// progressFailed tells whether a Deployment's rollout passed its deadline.
func progressFailed(d *appsv1.Deployment) bool {
	for _, c := range d.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded" {
			return true
		}
	}
	return false
}

// systemSecret makes a Secret in cell-system once and returns its data.
func (r *AppReconciler) systemSecret(ctx context.Context, name string, data map[string]string) (map[string][]byte, error) {
	var s corev1.Secret
	err := r.Get(ctx, system(name), &s)
	if apierrors.IsNotFound(err) {
		s = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: name}, Type: corev1.SecretTypeOpaque, StringData: data}
		if err := r.Create(ctx, &s); err != nil {
			return nil, err
		}
		out := map[string][]byte{}
		for k, v := range data {
			out[k] = []byte(v)
		}
		return out, nil
	}
	return s.Data, err
}

// bucketDeployment is Garage on one machine (--single-node lays out the
// cluster itself), its data and metadata on the volume cell-s3. The image
// has no shell: health is its admin API's /health.
func bucketDeployment(image, healthy, failed string) *appsv1.Deployment {
	labels := map[string]string{"app.kubernetes.io/name": bucketBlock}
	ann := map[string]string{}
	if healthy != "" {
		ann[annHealthyImage] = healthy
	}
	if failed != "" {
		ann[annFailedImage] = failed
	}
	env := func(name, key string) corev1.EnvVar {
		return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: bucketBlock}, Key: key}}}
	}
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: bucketBlock, Labels: labels, Annotations: ann},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			// The volume mounts on one pod at a time.
			Strategy:                appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			ProgressDeadlineSeconds: ptr(int32(600)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					EnableServiceLinks: ptr(false),
					SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(1000)), RunAsGroup: ptr(int64(1000)),
						FSGroup: ptr(int64(1000)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
					Containers: []corev1.Container{{
						Name:    "garage",
						Image:   image,
						Command: []string{"/garage", "server", "--single-node"},
						Env:     []corev1.EnvVar{env("GARAGE_RPC_SECRET", "rpcSecret"), env("GARAGE_ADMIN_TOKEN", "adminToken")},
						Ports: []corev1.ContainerPort{{Name: "s3", ContainerPort: bucketS3Port},
							{Name: "admin", ContainerPort: bucketAdminPort}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
							Path: "/health", Port: intstr.FromInt32(bucketAdminPort)}}, PeriodSeconds: 5},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "config", MountPath: "/etc/garage.toml", SubPath: "garage.toml", ReadOnly: true},
							{Name: "data", MountPath: "/var/lib/garage"},
						},
						// ponytail: memory unmeasured on a cell; the limit is
						// a guess with room (E-300).
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
						},
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr(false),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
					}},
					Volumes: []corev1.Volume{
						{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: bucketBlock}}}},
						{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: bucketBlock}}},
					},
				},
			},
		},
	}
}

// withBucket stages the app's bucket in a backup or restore job: a backup
// copies the objects into /data/.bucket before restic runs; a restore lets
// restic fill it, then makes the bucket hold exactly those objects. rclone
// reaches the bucket with the app's own key.
// ponytail: the objects pass through the node's disk (emptyDir) once per
// run; a bucket larger than the node's free disk needs a streaming copy.
func withBucket(job *batchv1.Job, rcloneImage string, restore bool) {
	from := func(key string) *corev1.EnvVarSource {
		return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: bucketSecret}, Key: key}}
	}
	args := []string{"sync", "bucket:$(BUCKET)", bucketStage}
	if restore {
		args = []string{"sync", bucketStage, "bucket:$(BUCKET)"}
	}
	stageIn(job, "bucket", bucketStage, corev1.EnvVar{Name: "BUCKET", ValueFrom: from("bucket")}, corev1.Container{
		Name:    "bucket",
		Image:   rcloneImage,
		Command: []string{"rclone"},
		Args:    args,
		Env: []corev1.EnvVar{
			{Name: "BUCKET", ValueFrom: from("bucket")},
			{Name: "RCLONE_CONFIG_BUCKET_TYPE", Value: "s3"},
			{Name: "RCLONE_CONFIG_BUCKET_PROVIDER", Value: "Other"},
			{Name: "RCLONE_CONFIG_BUCKET_ENDPOINT", Value: bucketURL},
			{Name: "RCLONE_CONFIG_BUCKET_REGION", Value: gatewayRegion},
			{Name: "RCLONE_CONFIG_BUCKET_FORCE_PATH_STYLE", Value: "true"},
			{Name: "RCLONE_CONFIG_BUCKET_NO_CHECK_BUCKET", Value: "true"},
			{Name: "RCLONE_CONFIG_BUCKET_ACCESS_KEY_ID", ValueFrom: from("accessKeyId")},
			{Name: "RCLONE_CONFIG_BUCKET_SECRET_ACCESS_KEY", ValueFrom: from("secretAccessKey")},
		},
	}, restore)
}
