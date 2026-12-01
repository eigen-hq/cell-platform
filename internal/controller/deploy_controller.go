package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	cellv1 "github.com/eigen-hq/cell-platform/api/v1alpha1"
	"github.com/eigen-hq/cell-platform/internal/cell"
	"github.com/eigen-hq/cell-platform/internal/oci"
)

// DeployReconciler carries a deploy from what a person dropped in the box
// to a running app (E-120). It reads the input and says what it found;
// once a person starts it, it records the install as a change, decided by
// policy for a personal deploy (E-124, E-130). A change that fails goes to
// the packer (E-121), whose manifests become the next revisions; the
// deploy follows each change to Ready or Failed.
type DeployReconciler struct {
	client.Client
	// Reader reads tasks and the cell config, which the manager does not
	// cache.
	Reader client.Reader
	// Resolve asks a registry about an image; nil: oci.Resolver over
	// public addresses only.
	Resolve func(context.Context, string) (*oci.Image, error)
	// Answer asks a new app's health path at url as host; nil: answers.
	Answer func(ctx context.Context, url, host string) error
	// Builder fetches and builds sources; nil: deploys from Git and
	// uploads fail (E-122).
	Builder *Builder
	Now     func() time.Time
}

const (
	// maxDeployHistory is how many stage changes a deploy keeps.
	maxDeployHistory = 50
	// maxDeployRevisions is how many manifests a deploy takes (E-121).
	maxDeployRevisions = 5
	// registryPatience is how long a registry may fail before the deploy
	// does.
	registryPatience = 5 * time.Minute
	// packerWait is how often a deploy looks at its packer's task, which
	// it does not watch.
	packerWait = 15 * time.Second
	// answerPatience is how long a new app may take to answer 2xx after
	// its change ended (E-120).
	answerPatience = 3 * time.Minute
)

func (r *DeployReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *DeployReconciler) resolve(ctx context.Context, ref string) (*oci.Image, error) {
	if r.Resolve != nil {
		return r.Resolve(ctx, ref)
	}
	return (&oci.Resolver{}).Resolve(ctx, ref)
}

func (r *DeployReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var d cellv1.Deploy
	if err := r.Get(ctx, req.NamespacedName, &d); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := d.Status.DeepCopy()
	res, err := r.step(ctx, &d)
	if err != nil || equality.Semantic.DeepEqual(before, &d.Status) {
		return res, err
	}
	return res, r.Status().Update(ctx, &d)
}

func (r *DeployReconciler) step(ctx context.Context, d *cellv1.Deploy) (ctrl.Result, error) {
	switch d.Status.Stage {
	case cellv1.DeployReady, cellv1.DeployFailed, cellv1.DeployCancelled:
		return ctrl.Result{}, nil
	}
	if d.Spec.Cancelled {
		return r.cancel(ctx, d)
	}
	switch d.Status.Stage {
	case "", cellv1.DeployQueued, cellv1.DeployReading:
		return r.read(ctx, d)
	case cellv1.DeployUnderstood:
		if d.Spec.Start == nil {
			return ctrl.Result{}, nil
		}
		return r.start(ctx, d)
	}
	return r.follow(ctx, d)
}

// to moves d to a stage with one sentence; a new stage goes in the history.
func (r *DeployReconciler) to(d *cellv1.Deploy, stage, summary string) {
	if d.Status.Stage != stage {
		d.Status.History = append(d.Status.History, cellv1.DeployEvent{Stage: stage, At: metav1.NewTime(r.now()), Note: summary})
		if n := len(d.Status.History); n > maxDeployHistory {
			d.Status.History = d.Status.History[n-maxDeployHistory:]
		}
	}
	if stage != cellv1.DeployWaitingForYou {
		d.Status.Question = ""
	}
	d.Status.Stage, d.Status.Summary = stage, summary
}

func (r *DeployReconciler) fail(d *cellv1.Deploy, summary string) (ctrl.Result, error) {
	r.to(d, cellv1.DeployFailed, summary)
	return ctrl.Result{}, nil
}

// read finds out what the input is, by rules alone, and proposes a name
// and the manifest; nothing runs yet.
func (r *DeployReconciler) read(ctx context.Context, d *cellv1.Deploy) (ctrl.Result, error) {
	in := d.Spec.Input
	var (
		spec    *cellv1.AppSpec
		name    string
		summary string
		det     = &cellv1.DeployDetected{Kind: in.Kind}
	)
	switch in.Kind {
	case "image":
		img, err := r.resolve(ctx, in.URL)
		if err != nil {
			return r.registryTrouble(d, err)
		}
		archs, why, err := r.architectures(ctx, img.Platforms)
		if err != nil {
			return ctrl.Result{}, err
		}
		if why != "" {
			return r.fail(d, why)
		}
		version := img.Tag
		if version == "" {
			version = "sha256-" + strings.TrimPrefix(img.Digest, "sha256:")[:12]
		}
		title := img.Repository[strings.LastIndex(img.Repository, "/")+1:]
		spec = &cellv1.AppSpec{
			Title: title, Version: version, Digests: map[string]cellv1.Digest{version: cellv1.Digest(img.Digest)},
			Source:        cellv1.Source{Image: &cellv1.ImageSource{Repository: img.Repository}},
			Access:        cellv1.Access{Auth: cellv1.Auth{Mode: "proxy"}},
			Architectures: archs,
		}
		if len(img.Ports) > 0 {
			spec.Access.Port = img.Ports[0]
		}
		det.Kind, det.Port, det.Platforms = "image", spec.Access.Port, img.Platforms
		name = title
		summary = fmt.Sprintf("Image %s, version %s.", img.Repository, version)
		if det.Port == 0 {
			summary += " It names no port: say which one it listens on."
		}
	case "manifest", "catalog":
		s, metaName, err := parseManifest(in.Text)
		if err != nil {
			return r.fail(d, "The manifest is not an App: "+err.Error())
		}
		if why, res, err := r.pin(ctx, d, metaName, s); why != "" || err != nil || !res.IsZero() {
			return res, err
		}
		spec, name = s, metaName
		det.Port = s.Access.Port
		summary = fmt.Sprintf("An App manifest for %s, version %s.", or(s.Title, metaName), s.Version)
		if in.Kind == "catalog" {
			summary = fmt.Sprintf("%s %s from the catalog.", or(s.Title, in.Catalog), s.Version)
		}
	case "compose":
		services, project, err := composeServices(in.Text)
		if err != nil {
			return r.fail(d, "The Compose file does not read: "+err.Error())
		}
		det.Services = services
		name = project
		summary = fmt.Sprintf("A Compose file with %d services (%s): the packer turns it into an app once you start it.", len(services), strings.Join(services, ", "))
	case "app":
		var app cellv1.App
		if err := r.Get(ctx, client.ObjectKey{Name: in.App}, &app); err != nil {
			if apierrors.IsNotFound(err) {
				return r.fail(d, "App "+in.App+" is gone.")
			}
			return ctrl.Result{}, err
		}
		if app.Spec.Owner == "" {
			return r.fail(d, "App "+in.App+" is a company app already.")
		}
		s := app.Spec.DeepCopy()
		if img := unpinned(s); img != "" {
			return r.fail(d, "App "+in.App+" runs image "+img+" by tag, so what was tested is not known: update it from its image, then share it.")
		}
		s.Owner, s.Access.Groups = "", nil
		spec = s
		det.Port = s.Access.Port
		name = strings.TrimSuffix(app.Name, "-"+app.Spec.Owner)
		if name == app.Name {
			name += "-team"
		}
		summary = fmt.Sprintf("Personal app %s of %s, as tested: a company app once an admin approves it.", app.Name, app.Spec.Owner)
	case "git", "upload":
		return r.fetch(ctx, d)
	default:
		return r.fail(d, "The platform does not deploy from "+in.Kind+".")
	}
	if spec != nil {
		raw, err := json.Marshal(spec)
		if err != nil {
			return ctrl.Result{}, err
		}
		d.Status.Manifest = &apiextensionsv1.JSON{Raw: raw}
		d.Status.Image = imageOf(spec)
	}
	d.Status.Name, d.Status.Detected = appNameFrom(name), det
	r.to(d, cellv1.DeployUnderstood, summary)
	return ctrl.Result{}, nil
}

// registryTrouble fails the deploy for an answer asking again does not
// change, and asks again for a while otherwise.
func (r *DeployReconciler) registryTrouble(d *cellv1.Deploy, err error) (ctrl.Result, error) {
	if errors.Is(err, oci.ErrPermanent) || r.now().Sub(d.CreationTimestamp.Time) > registryPatience {
		return r.fail(d, "The image does not resolve: "+err.Error())
	}
	r.to(d, cellv1.DeployReading, "Asking the registry again: "+err.Error())
	return ctrl.Result{RequeueAfter: 20 * time.Second}, nil
}

// digest pins every image of an image manifest as the registry gives it
// now, so the app runs what was read (E-128): the app's by the digest of
// its version, a further container's by a digest after its tag. A tag may
// hold the app's placeholders ({{ .app.version }}); one the deploy cannot
// fill is an error asking again does not change.
func (r *DeployReconciler) digest(ctx context.Context, name string, s *cellv1.AppSpec) error {
	img := s.Source.Image
	if img == nil || img.Repository == "" {
		return nil
	}
	data := appData(name, s)
	fill := func(v string) (string, error) {
		out, err := render(v, data)
		if err != nil {
			return "", fmt.Errorf("%w %s: %v", oci.ErrPermanent, v, err)
		}
		return out, nil
	}
	tag, err := fill(or(img.Tag, s.Version))
	if err != nil {
		return err
	}
	if s.Digests == nil {
		s.Digests = map[string]cellv1.Digest{}
	}
	// A tag that pins the app's image hands its digest to Digests, where
	// the workload reads it, so the image is named by one digest only.
	if m := pinnedTag.FindString(tag); m != "" {
		dg := cellv1.Digest(m[1:])
		if have := s.Digests[s.Version]; have != "" && have != dg {
			return fmt.Errorf("%w tag %s names another image than digest %s", oci.ErrPermanent, tag, have)
		}
		tag = strings.TrimSuffix(tag, m)
		s.Digests[s.Version], img.Tag = dg, tag
	}
	if s.Digests[s.Version] == "" {
		repo, err := fill(img.Repository)
		if err != nil {
			return err
		}
		got, err := r.resolve(ctx, repo+":"+tag)
		if err != nil {
			return err
		}
		s.Digests[s.Version] = cellv1.Digest(got.Digest)
	}
	for i := range img.Containers {
		c := &img.Containers[i]
		if c.Tag == "" {
			continue // the app's image
		}
		tag, err := fill(c.Tag)
		if err != nil {
			return err
		}
		if pinnedTag.MatchString(tag) {
			c.Tag = tag
			continue
		}
		repo, err := fill(or(c.Repository, img.Repository))
		if err != nil {
			return err
		}
		got, err := r.resolve(ctx, repo+":"+tag)
		if err != nil {
			return err
		}
		c.Tag = tag + "@" + got.Digest
	}
	return nil
}

// appData is what an image name's placeholders may hold of app name.
func appData(name string, s *cellv1.AppSpec) map[string]any {
	return map[string]any{"app": map[string]any{"name": name, "version": s.Version, "namespace": Namespace(name)}}
}

// imageNames renders the image names of s as app name runs them: the
// app's repository and tag, every further container's repository and tag.
func imageNames(name string, s *cellv1.AppSpec) ([]string, error) {
	img := s.Source.Image
	if img == nil {
		return nil, nil
	}
	names := []string{img.Repository, img.Tag}
	for _, c := range img.Containers {
		names = append(names, c.Repository, c.Tag)
	}
	data := appData(name, s)
	for i, v := range names {
		out, err := render(v, data)
		if err != nil {
			return nil, err
		}
		names[i] = out
	}
	return names, nil
}

// named is the read manifest as the start's name installs it. Read pinned
// its images under the name it found; an image name holding the app's
// name is another image under the start's, so the manifest is pinned
// again under it (E-128). A shared app's cannot be, as it would no longer
// run what was tested (E-127): that is why it fails.
func (r *DeployReconciler) named(ctx context.Context, d *cellv1.Deploy) (raw []byte, why string, err error) {
	in, name := d.Spec.Input, d.Spec.Start.Name
	s, was := &cellv1.AppSpec{}, in.App
	switch in.Kind {
	case "app":
		if err := json.Unmarshal(d.Status.Manifest.Raw, s); err != nil {
			return nil, "", err
		}
	case "manifest", "catalog", "git", "upload":
		if d.Status.Detected.Kind != "manifest" && (in.Kind == "git" || in.Kind == "upload") {
			return d.Status.Manifest.Raw, "", nil
		}
		text, err := r.detectedText(ctx, d)
		if err != nil {
			return nil, "", err
		}
		if s, was, err = parseManifest(text); err != nil {
			return nil, "The manifest is not an App: " + err.Error(), nil
		}
	default:
		return d.Status.Manifest.Raw, "", nil
	}
	before, err := imageNames(was, s)
	if err != nil {
		return nil, "An image name does not render: " + err.Error(), nil
	}
	after, err := imageNames(name, s)
	if err != nil {
		return nil, "An image name does not render: " + err.Error(), nil
	}
	if slices.Equal(before, after) {
		return d.Status.Manifest.Raw, "", nil
	}
	if in.Kind == "app" {
		return nil, "App " + in.App + " names its images by its own name, so as " + name + " it would run other images than were tested.", nil
	}
	if err := r.digest(ctx, name, s); err != nil {
		return nil, "", err
	}
	if raw, err = json.Marshal(s); err != nil {
		return nil, "", err
	}
	d.Status.Manifest, d.Status.Image = &apiextensionsv1.JSON{Raw: raw}, imageOf(s)
	return raw, "", nil
}

// pinnedTag is a container tag that names its image by digest.
var pinnedTag = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

// unpinned names an image of s that runs by tag, not by digest, or "".
func unpinned(s *cellv1.AppSpec) string {
	img := s.Source.Image
	if img == nil || img.Repository == "" {
		return ""
	}
	if s.Digests[s.Version] == "" {
		return img.Repository + " " + s.Version
	}
	for _, c := range img.Containers {
		if c.Tag != "" && !pinnedTag.MatchString(c.Tag) {
			return or(c.Repository, img.Repository) + ":" + c.Tag
		}
	}
	return ""
}

// pin is digest while the deploy reads its input. It returns why the
// deploy failed, or a result to wait with.
func (r *DeployReconciler) pin(ctx context.Context, d *cellv1.Deploy, name string, s *cellv1.AppSpec) (string, ctrl.Result, error) {
	if err := r.digest(ctx, name, s); err != nil {
		res, _ := r.registryTrouble(d, err)
		return d.Status.Summary, res, nil
	}
	return "", ctrl.Result{}, nil
}

// architectures is what an image's platforms leave of the cell's
// machines: nil when it runs on every architecture the platform knows, or
// why it runs on none of the cell's machines.
func (r *DeployReconciler) architectures(ctx context.Context, platforms []string) ([]cellv1.Architecture, string, error) {
	var runs []cellv1.Architecture
	for _, a := range []cellv1.Architecture{"amd64", "arm64"} {
		if slices.Contains(platforms, "linux/"+string(a)) {
			runs = append(runs, a)
		}
	}
	var nodes corev1.NodeList
	if err := r.Reader.List(ctx, &nodes); err != nil {
		return nil, "", err
	}
	var machines []string
	for _, n := range nodes.Items {
		a := n.Status.NodeInfo.Architecture
		if slices.Contains(runs, cellv1.Architecture(a)) {
			if len(runs) == 2 {
				return nil, "", nil
			}
			return runs, "", nil
		}
		if a != "" && !slices.Contains(machines, a) {
			machines = append(machines, a)
		}
	}
	if len(nodes.Items) == 0 {
		return runs, "", nil
	}
	return nil, fmt.Sprintf("The image runs on %s; the cell's machines are %s.", or(strings.Join(platforms, ", "), "no known platform"), strings.Join(machines, ", ")), nil
}

// start runs what the person started: the packer for a Compose file, the
// install of the found manifest otherwise.
func (r *DeployReconciler) start(ctx context.Context, d *cellv1.Deploy) (ctrl.Result, error) {
	if builds(d) {
		return r.build(ctx, d)
	}
	if d.Status.Detected == nil || d.Status.Detected.Kind != "compose" {
		if d.Status.Manifest == nil {
			return r.fail(d, "Nothing to install.")
		}
		raw, why, err := r.named(ctx, d)
		switch {
		case why != "":
			return r.fail(d, why)
		case errors.Is(err, oci.ErrPermanent):
			return r.fail(d, "An image does not resolve under the name "+d.Spec.Start.Name+": "+err.Error())
		case err != nil:
			r.to(d, d.Status.Stage, "Asking the registry again for an image under the name "+d.Spec.Start.Name+": "+err.Error())
			return ctrl.Result{RequeueAfter: 20 * time.Second}, nil
		}
		return r.record(ctx, d, 0, raw)
	}
	text, err := r.detectedText(ctx, d)
	if err != nil {
		r.to(d, d.Status.Stage, "Reading the Compose file again: "+err.Error())
		return ctrl.Result{RequeueAfter: 20 * time.Second}, nil
	}
	brief := fmt.Sprintf("Deploy %s: package this Compose file as app %s (%s). Write the manifest with setDeployManifest; the platform installs it and tells you how it went. Read the deploy with getDeploy.\n\n",
		d.Name, d.Spec.Start.Name, mode(d))
	if src := d.Status.Source; src != nil {
		brief += fmt.Sprintf("It is %s in source %s: images it builds there need the platform's builder, so prefer published images.\n\n", d.Status.Detected.Path, src.Artifact)
	}
	if err := r.openPacker(ctx, d, brief, text); err != nil {
		return ctrl.Result{}, err
	}
	r.to(d, cellv1.DeployBuild, "The packer turns the Compose file into an app.")
	return ctrl.Result{RequeueAfter: packerWait}, nil
}

func mode(d *cellv1.Deploy) string {
	if d.Spec.Start.Mode == "personal" {
		return "a personal app of " + d.Spec.Start.Owner
	}
	return "a company app"
}

// openPacker opens the packer's task for d: brief, then what it works on
// if the task holds both. Only what the deploy holds (its text, its
// manifest) is ever too long, and getDeploy returns it; detection fails a
// longer fetched Compose file.
func (r *DeployReconciler) openPacker(ctx context.Context, d *cellv1.Deploy, brief, input string) error {
	if len(brief)+len(input) > maxPackerInput {
		input = "(Too long to quote here: read it with getDeploy.)"
	}
	t := &cellv1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: packerTask(d), Labels: map[string]string{cellv1.LabelDeploy: d.Name}},
		Spec: cellv1.TaskSpec{Kind: "package", App: d.Spec.Start.Name, Input: brief + input,
			Requester: cellv1.Requester{Kind: "Human", Name: d.Spec.Start.By}},
	}
	if err := r.Create(ctx, t); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	d.Status.Task = t.Name
	return nil
}

// record records revision rev of the deploy's manifest as a change: the
// install, or an update of the app an earlier revision installed. A
// personal deploy's start decided it (E-124); a company deploy's waits for
// an admin (E-128).
func (r *DeployReconciler) record(ctx context.Context, d *cellv1.Deploy, rev int32, raw []byte) (ctrl.Result, error) {
	st := d.Spec.Start
	var spec cellv1.AppSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return r.fail(d, "The manifest does not read: "+err.Error())
	}
	st.Settle(&spec)
	if st.Port != 0 && rev == 0 {
		spec.Access.Port = st.Port
	}
	err := r.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: st.Name}, Spec: spec}, client.DryRunAll)
	switch {
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return r.fail(d, "The manifest does not make an app: "+err.Error())
	case err != nil && !apierrors.IsAlreadyExists(err):
		return ctrl.Result{}, err
	}
	desired, err := json.Marshal(spec)
	if err != nil {
		return ctrl.Result{}, err
	}
	cr := &cellv1.ChangeRequest{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-r%d", d.Name, rev), Labels: map[string]string{cellv1.LabelDeploy: d.Name}},
		Spec: cellv1.ChangeRequestSpec{
			App: st.Name, Action: actionInstall, Patch: &apiextensionsv1.JSON{Raw: desired},
			Requester: cellv1.Requester{Kind: "Human", Name: st.By},
			Reason:    fmt.Sprintf("Deploy %s (%s): %s", d.Name, d.Spec.Input.Kind, or(d.Status.Summary, "install")),
			Risk:      "high",
			Approval:  cellv1.Approval{Required: true},
		},
	}
	if d.Spec.Input.Kind == "catalog" {
		cr.Spec.Risk = "low"
	}
	if by := d.Spec.ManifestBy; rev > 0 && by != nil && by.Kind == "Human" {
		cr.Spec.Requester = *by
		cr.Spec.Reason = fmt.Sprintf("Deploy %s: manifest %d by %s", d.Name, rev, by.Name)
	} else if rev > 0 {
		// The packer's manifest: the packer proposes it in its task, which
		// hears how it went (E-109).
		var t cellv1.Task
		if err := r.Reader.Get(ctx, client.ObjectKey{Name: d.Status.Task}, &t); err != nil {
			if apierrors.IsNotFound(err) {
				return r.fail(d, "The packer's task is gone.")
			}
			return ctrl.Result{}, err
		}
		agent, _, ok := cell.AgentOf(t.Status.Assignee)
		if !ok {
			return r.fail(d, "Manifest "+fmt.Sprint(rev)+" came from no agent's task.")
		}
		cr.Spec.Requester = cellv1.Requester{Kind: "Agent", Name: agent}
		cr.Spec.Task = t.Name
		cr.Spec.Reason = fmt.Sprintf("Deploy %s: manifest %d by the packer", d.Name, rev)
	}
	// A change recorded before the deploy's status write failed stands: it
	// may have created the app already, so it comes before the app.
	var have cellv1.ChangeRequest
	err = r.Reader.Get(ctx, client.ObjectKeyFromObject(cr), &have)
	switch {
	case err == nil:
		if have.Labels[cellv1.LabelDeploy] != d.Name || have.Spec.App != st.Name {
			return r.fail(d, "Change "+have.Name+" belongs to another deploy.")
		}
		return r.recorded(d, &have, rev, &spec, desired)
	case !apierrors.IsNotFound(err):
		return ctrl.Result{}, err
	}
	var app cellv1.App
	err = r.Get(ctx, client.ObjectKey{Name: st.Name}, &app)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return ctrl.Result{}, err
	default:
		ours, err := r.installedApp(ctx, d, &app)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ours {
			return r.fail(d, "App "+st.Name+" exists already, and this deploy did not install it.")
		}
		current, err := json.Marshal(app.Spec)
		if err != nil {
			return ctrl.Result{}, err
		}
		patch, err := jsonpatch.CreateMergePatch(current, desired)
		if err != nil {
			return ctrl.Result{}, err
		}
		cr.Spec.Action, cr.Spec.Patch.Raw = actionUpdate, patch
	}
	// Another person's manifest for a personal deploy (an admin's) waits
	// for an admin.
	if st.Mode == "personal" && (cr.Spec.Requester.Kind != "Human" || cr.Spec.Requester.Name == st.By) {
		cr.Spec.Approval = cellv1.Approval{Required: true, Decision: "Approved", By: cellv1.PolicyPersonal, At: ptr(metav1.NewTime(r.now()))}
	}
	if err := r.Create(ctx, cr); err != nil && !apierrors.IsAlreadyExists(err) {
		if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
			return r.fail(d, "The platform refused the change: "+err.Error())
		}
		return ctrl.Result{}, err
	}
	return r.recorded(d, cr, rev, &spec, desired)
}

// recorded notes change cr of revision rev in the deploy's status.
func (r *DeployReconciler) recorded(d *cellv1.Deploy, cr *cellv1.ChangeRequest, rev int32, spec *cellv1.AppSpec, desired []byte) (ctrl.Result, error) {
	d.Status.Change, d.Status.Revision, d.Status.App = cr.Name, rev, cr.Spec.App
	if cr.Spec.Action == actionInstall && cr.Spec.Patch != nil {
		d.Status.Manifest = &apiextensionsv1.JSON{Raw: cr.Spec.Patch.Raw}
	} else {
		d.Status.Manifest = &apiextensionsv1.JSON{Raw: desired}
	}
	d.Status.Image = imageOf(spec)
	r.to(d, cellv1.DeployStartStage, "Change "+cr.Name+" installs the app.")
	return ctrl.Result{}, nil
}

// installedApp says whether one of d's changes installed app: an app
// under the same name from elsewhere is not the deploy's to update.
func (r *DeployReconciler) installedApp(ctx context.Context, d *cellv1.Deploy, app *cellv1.App) (bool, error) {
	changes, err := r.changes(ctx, d)
	if err != nil {
		return false, err
	}
	for _, cr := range changes {
		if cr.Spec.Action == actionInstall && cr.Status.AppUID == string(app.UID) {
			return true, nil
		}
	}
	return false, nil
}

// changes lists d's changes past the cache: one recorded before a failed
// status write may not be in the cache yet, and a cancel must see it.
func (r *DeployReconciler) changes(ctx context.Context, d *cellv1.Deploy) ([]cellv1.ChangeRequest, error) {
	var list cellv1.ChangeRequestList
	if err := r.Reader.List(ctx, &list, client.MatchingLabels{cellv1.LabelDeploy: d.Name}); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// follow follows the deploy's latest change, records a new manifest once
// that change ended, and hands a failure to the packer.
func (r *DeployReconciler) follow(ctx context.Context, d *cellv1.Deploy) (ctrl.Result, error) {
	if d.Status.Change == "" && builds(d) {
		return r.build(ctx, d)
	}
	var cr *cellv1.ChangeRequest
	if d.Status.Change != "" {
		// Past the cache: a change just recorded may not be in it yet.
		cr = &cellv1.ChangeRequest{}
		if err := r.Reader.Get(ctx, client.ObjectKey{Name: d.Status.Change}, cr); err != nil {
			if apierrors.IsNotFound(err) {
				return r.fail(d, "Change "+d.Status.Change+" is gone.")
			}
			return ctrl.Result{}, err
		}
	}
	if d.Spec.Revision > d.Status.Revision && (cr == nil || finished(cr.Status.Phase)) {
		if d.Spec.Manifest == nil {
			return r.fail(d, "Manifest "+fmt.Sprint(d.Spec.Revision)+" is empty.")
		}
		var spec cellv1.AppSpec
		if err := json.Unmarshal(d.Spec.Manifest.Raw, &spec); err != nil {
			return r.fail(d, "Manifest "+fmt.Sprint(d.Spec.Revision)+" does not read: "+err.Error())
		}
		// Never an image by tag alone: a registry that refuses the image
		// fails the deploy, one that does not answer is asked again.
		// ponytail: asked forever while it does not answer; the person can
		// cancel the deploy.
		if err := r.digest(ctx, d.Spec.Start.Name, &spec); err != nil {
			if errors.Is(err, oci.ErrPermanent) {
				return r.fail(d, fmt.Sprintf("An image of manifest %d does not resolve: %v", d.Spec.Revision, err))
			}
			r.to(d, d.Status.Stage, "Asking the registry again for the image of manifest "+fmt.Sprint(d.Spec.Revision)+": "+err.Error())
			return ctrl.Result{RequeueAfter: 20 * time.Second}, nil
		}
		raw, err := json.Marshal(spec)
		if err != nil {
			return ctrl.Result{}, err
		}
		return r.record(ctx, d, d.Spec.Revision, raw)
	}
	if cr == nil {
		return r.packer(ctx, d, nil)
	}
	switch cr.Status.Phase {
	case "", cellv1.RunPending:
		r.to(d, cellv1.DeployStartStage, "Change "+cr.Name+" waits to run: "+or(cr.Status.Message, "it starts soon")+".")
	case cellv1.RunWaitingForApproval:
		r.to(d, cellv1.DeployWaitingForApproval, "An admin decides on change "+cr.Name+".")
	case cellv1.RunRunning:
		if cr.Status.AppliedAt == nil {
			r.to(d, cellv1.DeployStartStage, "Change "+cr.Name+" installs the app.")
		} else {
			r.to(d, cellv1.DeployCheck, "The app starts; the platform checks that it answers.")
		}
	case cellv1.RunSucceeded:
		return r.ready(ctx, d, cr)
	case cellv1.RunRejected:
		return r.fail(d, "An admin rejected change "+cr.Name+": "+cr.Status.Message+".")
	case cellv1.RunFailed, cellv1.RunRolledBack:
		failure := fmt.Sprintf("Change %s ended %s: %s.", cr.Name, cr.Status.Phase, cr.Status.Message)
		if d.Status.Revision >= maxDeployRevisions {
			return r.fail(d, failure+" That was the last of five manifests.")
		}
		if d.Status.Task == "" {
			manifest := ""
			if d.Status.Manifest != nil {
				manifest = string(d.Status.Manifest.Raw)
			}
			brief := fmt.Sprintf("Deploy %s: the platform installed app %s (%s) from what it found, and it does not run. %s Find out why from the app's state and logs, then write a manifest that runs with setDeployManifest, or answer why it cannot run.\n\nThe manifest it installed:\n",
				d.Name, d.Spec.Start.Name, mode(d), failure)
			if err := r.openPacker(ctx, d, brief, manifest); err != nil {
				return ctrl.Result{}, err
			}
			r.to(d, cellv1.DeployBuild, failure+" The packer looks into it.")
			return ctrl.Result{RequeueAfter: packerWait}, nil
		}
		return r.packer(ctx, d, cr)
	}
	return ctrl.Result{}, nil
}

// ready makes the deploy ready once its app answers 2xx at its health path
// through its service (E-120); the change's health check takes any answer
// below 400, as for running apps.
func (r *DeployReconciler) ready(ctx context.Context, d *cellv1.Deploy, cr *cellv1.ChangeRequest) (ctrl.Result, error) {
	var app cellv1.App
	if err := r.Get(ctx, client.ObjectKey{Name: cr.Spec.App}, &app); err != nil {
		if apierrors.IsNotFound(err) {
			return r.fail(d, "App "+cr.Spec.App+" is gone.")
		}
		return ctrl.Result{}, err
	}
	host := strings.TrimPrefix(app.Status.URL, "https://")
	path := or(app.Spec.Health.Path, "/")
	svc := app.Name
	var err error
	if app.Spec.Access.Service != "" {
		data := map[string]any{
			"app":    map[string]any{"name": app.Name, "version": app.Spec.Version, "digest": versionDigest(&app), "namespace": Namespace(app.Name)},
			"access": map[string]any{"host": host, "url": app.Status.URL},
		}
		svc, err = render(app.Spec.Access.Service, data)
	}
	if err == nil && host == "" {
		err = errors.New("the app has no address yet")
	}
	if err == nil {
		url := fmt.Sprintf("http://%s.%s.svc.cluster.local:%d%s", svc, Namespace(app.Name), app.Spec.Access.Port, path)
		if r.Answer != nil {
			err = r.Answer(ctx, url, host)
		} else {
			err = answers(ctx, url, host)
		}
	}
	if err != nil {
		if cr.Status.FinishedAt != nil && r.now().Sub(cr.Status.FinishedAt.Time) > answerPatience {
			return r.fail(d, "App "+app.Name+" runs, but "+path+" does not answer 2xx: "+err.Error()+". The app stays installed for diagnosis; remove it or set its health path.")
		}
		r.to(d, cellv1.DeployCheck, "The app runs; the platform waits for "+path+" to answer 2xx ("+err.Error()+").")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	d.Status.URL = app.Status.URL
	r.to(d, cellv1.DeployReady, "App "+app.Name+" runs.")
	return ctrl.Result{}, nil
}

// answers asks url as host, following the app's redirects on its own host
// (at most 10). A 2xx answer counts, and so does a redirect to another
// host, such as the sign-in.
// ponytail: no cookies across redirects; an app that loops on a cookie
// check needs a health path.
func answers(ctx context.Context, url, host string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Host = host
	req.Header.Set("X-Forwarded-Proto", "https")
	svc, elsewhere := req.URL.Host, false
	hc := &http.Client{CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("more than 10 redirects")
		}
		if next.URL.Hostname() != host && next.URL.Host != svc {
			elsewhere = true
			return http.ErrUseLastResponse
		}
		next.URL.Scheme, next.URL.Host, next.Host = "http", svc, host
		return nil
	}}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 == 2 || resp.StatusCode/100 == 3 && elsewhere {
		return nil
	}
	return fmt.Errorf("HTTP %d", resp.StatusCode)
}

// packer follows the packer's task while it writes the next manifest: a
// question goes to the person, an end without a manifest fails the
// deploy. The task's news of cr (E-109) comes first.
func (r *DeployReconciler) packer(ctx context.Context, d *cellv1.Deploy, cr *cellv1.ChangeRequest) (ctrl.Result, error) {
	var t cellv1.Task
	if err := r.Reader.Get(ctx, client.ObjectKey{Name: d.Status.Task}, &t); err != nil {
		if apierrors.IsNotFound(err) {
			return r.fail(d, "The packer's task is gone.")
		}
		return ctrl.Result{}, err
	}
	news := cr != nil && cr.Status.FollowedBy == followTask && cr.Status.Answered == ""
	switch t.Status.Phase {
	case cellv1.RunWaitingForInput:
		r.to(d, cellv1.DeployWaitingForYou, "The packer asks you something.")
		d.Status.Question = t.Status.Result
		return ctrl.Result{RequeueAfter: packerWait}, nil
	case cellv1.RunSucceeded, cellv1.RunFailed, cellv1.RunCompleted:
		if !news {
			return r.fail(d, "The packer ended without a manifest that runs: "+firstLine(t.Status.Result))
		}
	}
	summary := "The packer works on it."
	if cr != nil {
		summary = fmt.Sprintf("Change %s ended %s: the packer works on the next manifest.", cr.Name, cr.Status.Phase)
	}
	r.to(d, cellv1.DeployBuild, summary)
	return ctrl.Result{RequeueAfter: packerWait}, nil
}

// cancel takes back the deploy's changes that did not start; a running
// one ends first.
func (r *DeployReconciler) cancel(ctx context.Context, d *cellv1.Deploy) (ctrl.Result, error) {
	changes, err := r.changes(ctx, d)
	if err != nil {
		return ctrl.Result{}, err
	}
	for i := range changes {
		cr := &changes[i]
		switch cr.Status.Phase {
		case "", cellv1.RunPending, cellv1.RunWaitingForApproval:
			uid, rv := cr.UID, cr.ResourceVersion
			if err := r.Delete(ctx, cr, client.Preconditions{UID: &uid, ResourceVersion: &rv}); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
		case cellv1.RunRunning:
			r.to(d, d.Status.Stage, "Cancelling: change "+cr.Name+" ends first.")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}
	if err := r.stopPacker(ctx, d); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.stopJobs(ctx, d); err != nil {
		return ctrl.Result{}, err
	}
	for _, cr := range changes {
		if cr.Spec.Action == actionInstall && cr.Status.AppliedAt != nil && finished(cr.Status.Phase) {
			r.to(d, cellv1.DeployCancelled, "Cancelled after change "+cr.Name+" installed app "+cr.Spec.App+": it stays installed; remove it if it is not wanted.")
			return ctrl.Result{}, nil
		}
	}
	r.to(d, cellv1.DeployCancelled, "Cancelled.")
	return ctrl.Result{}, nil
}

// packerTask names d's packer task; one per deploy.
func packerTask(d *cellv1.Deploy) string { return d.Name + "-package" }

// stopPacker stops the packer's task of a cancelled deploy, as stopTask
// stops a task, if it still waits or runs. It finds the task by its name,
// since one opened before a failed status write is not recorded.
func (r *DeployReconciler) stopPacker(ctx context.Context, d *cellv1.Deploy) error {
	var t cellv1.Task
	if err := r.Reader.Get(ctx, client.ObjectKey{Name: packerTask(d)}, &t); err != nil {
		return client.IgnoreNotFound(err)
	}
	if t.Labels[cellv1.LabelDeploy] != d.Name {
		return nil
	}
	switch t.Status.Phase {
	case "", cellv1.RunPending, cellv1.RunRunning, cellv1.RunWaitingForInput:
	default:
		return nil
	}
	by := or(d.Spec.CancelledBy, "the operator")
	now := metav1.NewTime(r.now())
	t.Status.Phase, t.Status.FinishedAt, t.Status.Answer = cellv1.RunFailed, &now, nil
	t.Status.Result = "Stopped by " + by + ": deploy " + d.Name + " was cancelled."
	t.Status.Stopped = &cellv1.TaskStop{By: by, At: now}
	return r.Status().Update(ctx, &t)
}

func (r *DeployReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toDeploy := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		if name := o.GetLabels()[cellv1.LabelDeploy]; name != "" {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
		}
		return nil
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("deploy").
		For(&cellv1.Deploy{}).
		Watches(&cellv1.ChangeRequest{}, toDeploy).
		Watches(&batchv1.Job{}, toDeploy).
		Complete(r)
}

// parseManifest reads an App file, or a bare App spec, strictly: a field
// the App does not know is a mistake to show, not to drop. The owner is
// the deploy's to set.
func parseManifest(text string) (*cellv1.AppSpec, string, error) {
	js, err := yaml.YAMLToJSON([]byte(text))
	if err != nil {
		return nil, "", err
	}
	var doc struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec json.RawMessage `json:"spec"`
	}
	if err := json.Unmarshal(js, &doc); err != nil {
		return nil, "", err
	}
	if len(doc.Spec) > 0 {
		js = doc.Spec
	}
	var spec cellv1.AppSpec
	dec := json.NewDecoder(bytes.NewReader(js))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return nil, "", err
	}
	spec.Owner = ""
	return &spec, or(doc.Metadata.Name, spec.Title), nil
}

// composeServices lists a Compose file's services and its project name:
// its name, else its first service.
func composeServices(text string) ([]string, string, error) {
	var doc struct {
		Name     string         `json:"name"`
		Services map[string]any `json:"services"`
	}
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, "", err
	}
	if len(doc.Services) == 0 {
		return nil, "", errors.New("it has no services")
	}
	services := make([]string, 0, len(doc.Services))
	for s := range doc.Services {
		services = append(services, s)
	}
	sort.Strings(services)
	return services, or(doc.Name, services[0]), nil
}

var notName = regexp.MustCompile(`[^a-z0-9-]+`)

// appNameFrom makes a proposed app name of s: lowercase letters, digits
// and dashes, starting with a letter, at most 40.
func appNameFrom(s string) string {
	s = strings.Trim(notName.ReplaceAllString(strings.ToLower(s), "-"), "-")
	s = strings.TrimLeft(s, "0123456789-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	if strings.HasPrefix(s, "cell-") || s == "" {
		s = "app-" + strings.TrimPrefix(s, "cell-")
	}
	return strings.TrimRight(s, "-")
}

// imageOf is the image an app runs, repository:tag@digest, or "".
func imageOf(s *cellv1.AppSpec) string {
	if s.Source.Image == nil || s.Source.Image.Repository == "" {
		return ""
	}
	img := s.Source.Image.Repository + ":" + or(s.Source.Image.Tag, s.Version)
	if dg := s.Digests[s.Version]; dg != "" {
		img += "@" + string(dg)
	}
	return img
}

func or(s, otherwise string) string {
	if s != "" {
		return s
	}
	return otherwise
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 300 {
		s = strings.ToValidUTF8(s[:300], "") + "..."
	}
	return s
}
