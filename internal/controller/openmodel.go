package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The open model's file (E-211): Apache-2.0, pinned to a commit of its
// repository, so the cell runs the file it was tested with.
const openModelSource = "https://huggingface.co/unsloth/Qwen3-4B-Instruct-2507-GGUF/resolve/a06e946bb6b655725eafa393f4a9745d460374c9/Qwen3-4B-Instruct-2507-Q4_K_M.gguf"

// openModel runs the open model while the cell's provider is its own and
// tells whether it answers; otherwise it removes it. Its cache volume
// stays, so switching back downloads nothing.
func (r *ModelsReconciler) openModel(ctx context.Context, on bool) (bool, error) {
	var d appsv1.Deployment
	err := r.Get(ctx, system(cell.OpenModelName), &d)
	if !on {
		if err == nil {
			err = r.Delete(ctx, &d)
		}
		return false, client.IgnoreNotFound(err)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	if r.OpenModelImage == "" {
		return false, errors.New("the open model's image is not set (LLM_IMAGE)")
	}
	if _, err := serverApply(ctx, r.Client, openModelDeployment(r.OpenModelImage)); err != nil {
		return false, err
	}
	return d.Status.AvailableReplicas > 0, nil
}

// openModelDeployment runs llama.cpp's server with the open model. The
// first start downloads the model (2.5 GB) into the cache volume; later
// starts read it from there, also when the download address cannot be
// reached.
func openModelDeployment(image string) *appsv1.Deployment {
	labels := map[string]string{"app.kubernetes.io/name": cell.OpenModelName}
	res := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("3Gi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("7Gi")},
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.OpenModelName, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			// The cache volume mounts on one pod at a time.
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: llamaPod(image, openModelSource, cell.OpenModel, res,
					corev1.Volume{Name: "models", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: cell.OpenModelName}}}),
			},
		},
	}
}

// llamaPod runs llama.cpp's server on the model file at source under the
// name alias. It downloads the file into volume models at the first start
// and reads it from there later, from a directory named by its address: a
// new address that fails never serves the file of the old one, and a file
// split in parts lands there too. What an earlier address left goes before
// the start. One request at a time gets the whole context; the others wait.
// ponytail: a 32k context with its cache in 8 bits needs about 5 GiB for a
// 4B model; CPU only, at the speed of the machine's cores.
func llamaPod(image, source, alias string, res corev1.ResourceRequirements, volumes ...corev1.Volume) corev1.PodSpec {
	sum := sha256.Sum256([]byte(source))
	key := hex.EncodeToString(sum[:8])
	dir := "/models/" + key
	secure := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr(false), ReadOnlyRootFilesystem: ptr(true),
		Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	models := corev1.VolumeMount{Name: "models", MountPath: "/models"}
	return corev1.PodSpec{
		AutomountServiceAccountToken: ptr(false),
		SecurityContext:              &corev1.PodSecurityContext{RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(65532)), FSGroup: ptr(int64(65532))},
		// Only the hex key reaches the shell.
		InitContainers: []corev1.Container{{
			Name: "prune", Image: image, ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         []string{"sh", "-c", "find /models -mindepth 1 -maxdepth 1 ! -name " + key + " ! -name lost+found -exec rm -rf {} + && mkdir -p " + dir},
			SecurityContext: secure, VolumeMounts: []corev1.VolumeMount{models},
		}},
		Containers: []corev1.Container{{
			Name: "llm", Image: image, ImagePullPolicy: corev1.PullIfNotPresent,
			Args: []string{"-m", dir + "/" + path.Base(source), "-mu", source, "-a", alias,
				"--host", "0.0.0.0", "--port", "8080", "--jinja", "--no-webui",
				"-c", "32768", "-np", "1", "-fa", "on", "-ctk", "q8_0", "-ctv", "q8_0", "--cache-ram", "512"},
			Env:   []corev1.EnvVar{{Name: "LLAMA_CACHE", Value: dir}},
			Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
			// No liveness probe: the first start downloads for minutes.
			ReadinessProbe:  &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromString("http")}}, PeriodSeconds: 10},
			Resources:       res,
			SecurityContext: secure,
			VolumeMounts:    []corev1.VolumeMount{models, {Name: "tmp", MountPath: "/tmp"}},
		}},
		Volumes: append(volumes, corev1.Volume{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}),
	}
}
