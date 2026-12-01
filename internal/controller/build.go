package controller

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	cellv1 "github.com/eigen-hq/cell-platform/api/v1alpha1"
	"github.com/eigen-hq/cell-platform/internal/oci"
)

// Builder fetches and builds sources in Jobs of the build namespace
// (E-122): images it runs, and the registry it reads sources from.
type Builder struct {
	// BuildKit also clones repositories: it carries git.
	BuildKit string
	// Railpack plans builds of apps without a Dockerfile; its image is
	// also BuildKit's frontend for them.
	Railpack string
	// Source is the platform image: /source moves sources and images.
	Source   string
	Registry *oci.Registry
}

const (
	buildNamespace = "cell-build"
	// registrySecret holds the builder's registry password in the build
	// namespace.
	registrySecret = "registry-builder"
	// appRegistry is where nodes pull built images (the k3s mirror).
	appRegistry = "apps.cell.internal"
	// builtPort is where an app built without a Dockerfile listens: the
	// build sets PORT to it.
	builtPort = 8080
	// maxDetectText is the largest file detection reads; a larger one
	// fails the deploy rather than be read in part.
	maxDetectText = 1 << 20
	// maxPackerInput is the most a packer task quotes: its brief and the
	// file it works on.
	maxPackerInput = 64 << 10
	// maxPackerText is the largest Compose file of a fetched source: the
	// packer reads it only in its task, with room left for the brief.
	maxPackerText = maxPackerInput - 4<<10
)

// The files detection looks for in the app's folder, by priority.
var (
	composeFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}
	// languageFiles mark an app Railpack builds.
	languageFiles = []string{"package.json", "requirements.txt", "pyproject.toml", "go.mod", "Gemfile", "composer.json",
		"pom.xml", "build.gradle", "Cargo.toml", "mix.exs", "deno.json", "index.html"}
	expose = regexp.MustCompile(`(?im)^\s*EXPOSE\s+(\d+)`)
	from   = regexp.MustCompile(`(?im)^\s*FROM\s`)
)

// manifestFile is an App manifest in a repository: deployed as it is.
const manifestFile = "cell.yaml"

// detect says what a folder holds by the names of its files: an App
// manifest, a Compose file, a Dockerfile, or an app Railpack knows, in
// that order; "unknown" for none of them.
func detect(files map[string]string) (kind, file string) {
	has := func(f string) bool { _, ok := files[f]; return ok }
	if has(manifestFile) {
		return "manifest", manifestFile
	}
	for _, f := range composeFiles {
		if has(f) {
			return "compose", f
		}
	}
	if has("Dockerfile") {
		return "dockerfile", "Dockerfile"
	}
	for _, f := range languageFiles {
		if has(f) {
			return "language", f
		}
	}
	return "unknown", ""
}

// readsText is whether detection needs the text of a file.
func readsText(name string) bool {
	return name == manifestFile || name == "Dockerfile" || strings.Contains(name, "compose.y")
}

// sourceFiles lists the files of folder dir in a source artifact, with the
// text of those want names (at most maxDetectText each). A wanted name
// that is a link reads as the file it leads to in the tree, and a folder
// that is a link lists as the folder it leads to.
func sourceFiles(ctx context.Context, reg *oci.Registry, artifact, dir string, want func(string) bool) (map[string]string, error) {
	dir = path.Clean("/" + dir)
	files, linked, links, err := listDir(ctx, reg, artifact, dir, want)
	if err != nil {
		return nil, err
	}
	// The fetch kept only links that end inside the tree (cmd/source).
	if at, err := resolve(links, dir); err != nil {
		return nil, err
	} else if at != dir {
		if files, linked, _, err = listDir(ctx, reg, artifact, at, want); err != nil {
			return nil, err
		}
	}
	if len(linked) == 0 {
		return files, nil
	}
	real := map[string][]string{}
	for base, name := range linked {
		p, err := resolve(links, name)
		if err != nil {
			return nil, err
		}
		real[p] = append(real[p], base)
	}
	found := map[string]bool{}
	err = eachSource(ctx, reg, artifact, func(name string, h *tar.Header, r io.Reader) error {
		bases := real[name]
		if bases == nil || h.Typeflag != tar.TypeReg {
			return nil
		}
		found[name] = true
		text, err := readText(name, r)
		for _, b := range bases {
			files[b] = text
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	for p, bases := range real {
		if !found[p] {
			return nil, fmt.Errorf("%w: %s leads to %s, which is no file", oci.ErrPermanent, linked[bases[0]][1:], p[1:])
		}
	}
	return files, nil
}

// listDir is one pass of sourceFiles over the artifact: the files of
// folder dir, the wanted ones of them that are links, and every link of
// the tree.
func listDir(ctx context.Context, reg *oci.Registry, artifact, dir string, want func(string) bool) (files, linked, links map[string]string, err error) {
	files, linked, links = map[string]string{}, map[string]string{}, map[string]string{}
	err = eachSource(ctx, reg, artifact, func(name string, h *tar.Header, r io.Reader) error {
		if h.Typeflag == tar.TypeSymlink {
			links[name] = h.Linkname
		}
		if path.Dir(name) != dir || (h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeSymlink) {
			return nil
		}
		base := path.Base(name)
		files[base] = ""
		switch {
		case !want(base):
		case h.Typeflag == tar.TypeSymlink:
			linked[base] = name
		default:
			var err error
			files[base], err = readText(name, r)
			return err
		}
		return nil
	})
	return files, linked, links, err
}

// resolve follows the links of a tree, by path from its top, to where
// name really is: links of its folders too.
func resolve(links map[string]string, name string) (string, error) {
	parts, cur := strings.Split(name[1:], "/"), "/"
	for i, hops := 0, 0; i < len(parts); i++ {
		next := path.Join(cur, parts[i])
		target, ok := links[next]
		if !ok {
			cur = next
			continue
		}
		if hops++; hops > 40 {
			return "", fmt.Errorf("%w: %s leads through too many links", oci.ErrPermanent, name[1:])
		}
		parts = append(strings.Split(strings.TrimPrefix(path.Join(cur, target), "/"), "/"), parts[i+1:]...)
		cur, i = "/", -1
	}
	return cur, nil
}

// eachSource calls fn for every entry of a source artifact, named by its
// path from the top.
func eachSource(ctx context.Context, reg *oci.Registry, artifact string, fn func(name string, h *tar.Header, r io.Reader) error) error {
	body, desc, err := reg.Source(ctx, artifact)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	if desc.MediaType != oci.MediaTarGz {
		return fmt.Errorf("%w: %s is no tar archive", oci.ErrPermanent, artifact)
	}
	gz, err := gzip.NewReader(body)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", oci.ErrPermanent, artifact, err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: %s: %v", oci.ErrPermanent, artifact, err)
		}
		if err := fn(path.Clean("/"+h.Name), h, tr); err != nil {
			return err
		}
	}
	// To the end: the blob checks its digest there.
	_, err = io.Copy(io.Discard, body)
	return err
}

// readText reads a file detection needs in full, or fails for one past
// maxDetectText.
func readText(name string, r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxDetectText+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxDetectText {
		return "", fmt.Errorf("%w: %s is larger than %d MiB", oci.ErrPermanent, name[1:], maxDetectText>>20)
	}
	return string(b), nil
}

// proposedName proposes an app name from where the source came from.
func proposedName(in cellv1.DeployInput) string {
	if in.Path != "" {
		return path.Base(in.Path)
	}
	if in.Kind == "upload" {
		name, _, _ := strings.Cut(path.Base(in.File), ".")
		return or(name, "app")
	}
	return strings.TrimSuffix(path.Base(strings.TrimSuffix(in.URL, "/")), ".git")
}

func fetchJobName(d *cellv1.Deploy) string { return d.Name + "-fetch" }
func buildJobName(d *cellv1.Deploy) string { return d.Name + "-build" }

// job is a Job of the build namespace for d: no account token, no
// service links, non-root, and a work folder its containers share.
func (b *Builder) job(d *cellv1.Deploy, name string, deadline int64, init []corev1.Container, main corev1.Container) *batchv1.Job {
	l := map[string]string{"app.kubernetes.io/name": "cell-build-job", cellv1.LabelDeploy: d.Name}
	work := []corev1.VolumeMount{{Name: "work", MountPath: "/work"}}
	restricted := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	containers := append(init, main)
	for i := range containers {
		c := &containers[i]
		c.VolumeMounts = append(work, c.VolumeMounts...)
		c.TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
		if c.SecurityContext == nil {
			c.SecurityContext = restricted
		}
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: buildNamespace, Labels: l},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(int32(0)),
			ActiveDeadlineSeconds:   ptr(deadline),
			TTLSecondsAfterFinished: ptr(int32(3600)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: l},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: ptr(false),
					EnableServiceLinks:           ptr(false),
					// The platform image runs on the first machine only (E-61).
					NodeSelector: map[string]string{"node-role.kubernetes.io/control-plane": "true"},
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(1000)), RunAsGroup: ptr(int64(1000)),
					},
					InitContainers: containers[:len(containers)-1],
					Containers:     containers[len(containers)-1:],
					Volumes: []corev1.Volume{
						{Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr(resource.MustParse("4Gi"))}}},
						{Name: "buildkit", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr(resource.MustParse("8Gi"))}}},
					},
				},
			},
		},
	}
}

// source runs /source with the builder's registry password.
func (b *Builder) source(name string, args ...string) corev1.Container {
	return corev1.Container{
		Name: name, Image: b.Source, Command: append([]string{"/source"}, args...),
		Env: []corev1.EnvVar{{Name: "REGISTRY_PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: registrySecret}, Key: "password"}}}},
	}
}

// cloneScript fetches one commit of a public repository over https.
const cloneScript = `set -eu
git init -q /work/src
cd /work/src
git fetch -q --depth 1 --no-tags -- "$URL" "${REF:-HEAD}"
git checkout -q --detach FETCH_HEAD`

// fetchJob brings the deploy's source into the registry as the canonical
// source artifact: a repository's commit or the upload's files.
func (b *Builder) fetchJob(d *cellv1.Deploy) *batchv1.Job {
	in := d.Spec.Input
	var get corev1.Container
	if in.Kind == "git" {
		get = corev1.Container{
			Name: "clone", Image: b.BuildKit, Command: []string{"sh", "-c", cloneScript},
			Env: []corev1.EnvVar{
				{Name: "URL", Value: in.URL}, {Name: "REF", Value: in.Ref},
				{Name: "GIT_ALLOW_PROTOCOL", Value: "https"}, {Name: "GIT_TERMINAL_PROMPT", Value: "0"},
				{Name: "HOME", Value: "/work"},
			},
		}
	} else {
		get = b.source("unpack", "pull", in.Source, "/work/src")
	}
	return b.job(d, fetchJobName(d), 600, []corev1.Container{get}, b.source("pack", "pack", "/work/src", "sources/"+d.Name+":"+d.Name, in.Path))
}

// buildJob builds the source's folder into an image of the started app:
// the source comes in, BuildKit builds without any credential, and the
// image goes to the registry under a tag of this deploy.
func (b *Builder) buildJob(d *cellv1.Deploy) *batchv1.Job {
	dir := path.Join("/work/src", d.Spec.Input.Path)
	init := []corev1.Container{b.source("pull", "pull", d.Status.Source.Artifact, "/work/src")}
	args := []string{"build", "--progress", "plain", "--local", "context=" + dir, "--output", "type=oci,dest=/work/out,tar=false"}
	if d.Status.Detected.Kind == "language" {
		init = append(init, corev1.Container{
			Name: "plan", Image: b.Railpack, Command: []string{"/railpack"},
			Args: []string{"prepare", dir, "--plan-out", "/work/plan/railpack-plan.json", "--info-out", "/work/plan/info.json", "--error-missing-start"},
			Env:  []corev1.EnvVar{{Name: "HOME", Value: "/work"}},
		})
		args = append(args, "--frontend", "gateway.v0", "--opt", "source="+b.Railpack, "--local", "dockerfile=/work/plan")
	} else {
		args = append(args, "--frontend", "dockerfile.v0", "--local", "dockerfile="+dir)
	}
	init = append(init, corev1.Container{
		Name: "build", Image: b.BuildKit, Command: []string{"buildctl-daemonless.sh"}, Args: args,
		Env:          []corev1.EnvVar{{Name: "BUILDKITD_FLAGS", Value: "--oci-worker-no-process-sandbox"}},
		VolumeMounts: []corev1.VolumeMount{{Name: "buildkit", MountPath: "/home/user/.local/share/buildkit"}},
		// Rootless BuildKit makes its own namespaces: it needs no
		// privilege, but seccomp and AppArmor would refuse them.
		SecurityContext: &corev1.SecurityContext{
			SeccompProfile:  &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
			AppArmorProfile: &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined},
		},
		// A request that fits the smallest server (4 GB, with the cell's own
		// services); the limit lets a build take more when it is free.
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
		},
	})
	push := b.source("push", "push", "/work/out", "apps/"+d.Spec.Start.Name+":"+d.Name)
	return b.job(d, buildJobName(d), 1800, init, push)
}

// runJob runs job for d once and reports how it ended, as jobResult does.
func (r *DeployReconciler) runJob(ctx context.Context, d *cellv1.Deploy, job *batchv1.Job) (done bool, message string, err error) {
	var have batchv1.Job
	err = r.Get(ctx, client.ObjectKeyFromObject(job), &have)
	if apierrors.IsNotFound(err) {
		// Blocking the deploy's deletion would need update on
		// deploys/finalizers where OwnerReferencesPermissionEnforcement runs.
		if err := controllerutil.SetControllerReference(d, job, r.Scheme(), controllerutil.WithBlockOwnerDeletion(false)); err != nil {
			return false, "", err
		}
		if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
			return false, "", err
		}
		d.Status.Job = job.Name
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if !metav1.IsControlledBy(&have, d) {
		return true, "", fmt.Errorf("job %s belongs to another deploy", job.Name)
	}
	d.Status.Job = job.Name
	return jobResult(ctx, r, &have)
}

// fetch reads a repository or an upload: a Job brings it into the
// registry, then rules alone say what it holds.
func (r *DeployReconciler) fetch(ctx context.Context, d *cellv1.Deploy) (ctrl.Result, error) {
	in := d.Spec.Input
	if r.Builder == nil {
		return r.fail(d, "This cell has no builder: deploy an image instead.")
	}
	if in.Kind == "upload" && !strings.HasPrefix(in.Source, "sources/"+d.Name+"@") {
		return r.fail(d, "The upload "+in.Source+" is not this deploy's.")
	}
	if d.Status.Source == nil {
		done, msg, err := r.runJob(ctx, d, r.Builder.fetchJob(d))
		switch {
		case err != nil && done:
			what := "The repository does not fetch: "
			if in.Kind == "upload" {
				what = "The upload does not unpack: "
			}
			return r.fail(d, what+lastLines(msg, 6))
		case err != nil:
			return ctrl.Result{}, err
		case !done:
			r.to(d, cellv1.DeployReading, "Fetching "+or(in.URL, in.File)+".")
			return ctrl.Result{}, nil
		}
		var src cellv1.DeploySource
		if err := json.Unmarshal([]byte(msg), &src); err != nil || src.Artifact == "" {
			return r.fail(d, "The fetch reported "+firstLine(msg))
		}
		d.Status.Source = &src
	}
	files, err := sourceFiles(ctx, r.Builder.Registry, d.Status.Source.Artifact, in.Path, readsText)
	if err != nil {
		if errors.Is(err, oci.ErrPermanent) {
			return r.fail(d, "The source does not read: "+err.Error())
		}
		r.to(d, cellv1.DeployReading, "Reading the source again: "+err.Error())
		return ctrl.Result{RequeueAfter: 20 * time.Second}, nil
	}
	kind, file := detect(files)
	det := &cellv1.DeployDetected{Kind: kind, Path: path.Join(in.Path, file)}
	where := or(in.Path, "the top folder")
	var spec *cellv1.AppSpec
	name, summary := proposedName(in), ""
	switch kind {
	case "manifest":
		s, metaName, err := parseManifest(files[file])
		if err != nil {
			return r.fail(d, manifestFile+" is not an App: "+err.Error())
		}
		if why, res, err := r.pin(ctx, d, metaName, s); why != "" || err != nil || !res.IsZero() {
			return res, err
		}
		spec, name, det.Port = s, metaName, s.Access.Port
		summary = fmt.Sprintf("An App manifest (%s) for %s, version %s.", det.Path, or(s.Title, metaName), s.Version)
	case "compose":
		services, project, err := composeServices(files[file])
		if err != nil {
			return r.fail(d, det.Path+" does not read: "+err.Error())
		}
		if len(files[file]) > maxPackerText {
			return r.fail(d, fmt.Sprintf("%s is larger than %d KiB, more than the packer reads: deploy its app with a %s instead.", det.Path, maxPackerText>>10, manifestFile))
		}
		det.Services = services
		if strings.Contains(files[file], "name:") {
			name = project
		}
		summary = fmt.Sprintf("A Compose file (%s) with %d services (%s): the packer turns it into an app once you start it.", det.Path, len(services), strings.Join(services, ", "))
	case "dockerfile":
		// The last stage is the image that runs.
		last := files[file]
		if l := from.FindAllStringIndex(last, -1); len(l) > 0 {
			last = last[l[len(l)-1][0]:]
		}
		if m := expose.FindStringSubmatch(last); m != nil {
			p, _ := strconv.ParseInt(m[1], 10, 32)
			det.Port = int32(p)
		}
		summary = "A Dockerfile: the platform builds the image once you start it."
		if det.Port == 0 {
			summary += " It exposes no port: say which one the app listens on."
		}
	case "language":
		det.Port = builtPort
		summary = fmt.Sprintf("An app with %s and no Dockerfile: the platform builds it with Railpack once you start it, listening on PORT %d.", file, builtPort)
	default:
		return r.fail(d, "Found no "+manifestFile+", Compose file, Dockerfile or app the builder knows in "+where+".")
	}
	if spec != nil {
		raw, err := json.Marshal(spec)
		if err != nil {
			return ctrl.Result{}, err
		}
		d.Status.Manifest, d.Status.Image = &apiextensionsv1.JSON{Raw: raw}, imageOf(spec)
	}
	if c := d.Status.Source.Commit; c != "" {
		summary = "Commit " + c[:min(12, len(c))] + ". " + summary
	}
	d.Status.Name, d.Status.Detected = appNameFrom(name), det
	r.to(d, cellv1.DeployUnderstood, summary)
	return ctrl.Result{}, nil
}

// builds is whether d's app is built from its source.
func builds(d *cellv1.Deploy) bool {
	return d.Status.Detected != nil && (d.Status.Detected.Kind == "dockerfile" || d.Status.Detected.Kind == "language")
}

// detectedText reads again the file detection found in the fetched
// source; the input's text for a deploy of a file.
func (r *DeployReconciler) detectedText(ctx context.Context, d *cellv1.Deploy) (string, error) {
	if d.Status.Source == nil {
		return d.Spec.Input.Text, nil
	}
	if r.Builder == nil {
		return "", errors.New("this cell has no builder")
	}
	p := d.Status.Detected.Path
	files, err := sourceFiles(ctx, r.Builder.Registry, d.Status.Source.Artifact, path.Dir(p), func(n string) bool { return n == path.Base(p) })
	return files[path.Base(p)], err
}

// build builds the started app's image and records its install: the
// image by digest from the cell's registry, on the machines it was
// built for.
func (r *DeployReconciler) build(ctx context.Context, d *cellv1.Deploy) (ctrl.Result, error) {
	if r.Builder == nil {
		return r.fail(d, "This cell has no builder.")
	}
	done, msg, err := r.runJob(ctx, d, r.Builder.buildJob(d))
	switch {
	case err != nil && done:
		return r.fail(d, "The build failed: "+lastLines(msg, 12))
	case err != nil:
		return ctrl.Result{}, err
	case !done:
		r.to(d, cellv1.DeployBuild, "The platform builds the image of "+d.Spec.Start.Name+".")
		return ctrl.Result{}, nil
	}
	var out struct {
		Digest    string   `json:"digest"`
		Platforms []string `json:"platforms"`
		Ports     []int32  `json:"ports"`
	}
	if err := json.Unmarshal([]byte(msg), &out); err != nil || out.Digest == "" {
		return r.fail(d, "The build reported "+firstLine(msg))
	}
	archs, why, err := r.architectures(ctx, out.Platforms)
	if err != nil {
		return ctrl.Result{}, err
	}
	if why != "" {
		return r.fail(d, why)
	}
	version := "sha256-" + strings.TrimPrefix(out.Digest, "sha256:")[:12]
	if c := d.Status.Source.Commit; c != "" {
		version = c[:min(12, len(c))]
	}
	img := &cellv1.ImageSource{Repository: appRegistry + "/apps/" + d.Spec.Start.Name, Tag: d.Name}
	port := d.Status.Detected.Port
	if d.Status.Detected.Kind == "language" {
		img.Env = []corev1.EnvVar{{Name: "PORT", Value: strconv.Itoa(builtPort)}}
	} else if len(out.Ports) > 0 && !slices.Contains(out.Ports, port) {
		// The built image's ports win over a guess from the Dockerfile; a
		// port the person gave wins over both when the install is recorded.
		port = out.Ports[0]
	}
	spec := &cellv1.AppSpec{
		Title: or(d.Status.Name, d.Spec.Start.Name), Version: version,
		Digests:       map[string]cellv1.Digest{version: cellv1.Digest(out.Digest)},
		Source:        cellv1.Source{Image: img},
		Access:        cellv1.Access{Auth: cellv1.Auth{Mode: "proxy"}, Port: port},
		Architectures: archs,
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return ctrl.Result{}, err
	}
	return r.record(ctx, d, 0, raw)
}

// stopJobs ends a cancelled deploy's fetch and build.
func (r *DeployReconciler) stopJobs(ctx context.Context, d *cellv1.Deploy) error {
	for _, name := range []string{fetchJobName(d), buildJobName(d)} {
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: buildNamespace}}
		if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// lastLines is the end of a Job's log: where a build says why it failed.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > 1500 {
		out = "..." + strings.ToValidUTF8(out[len(out)-1500:], "")
	}
	return out
}
