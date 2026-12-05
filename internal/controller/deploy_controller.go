package controller

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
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

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/oci"
)

// DeployReconciler carries a deploy from what a person dropped in the box
// to a running app (E-186). It reads the input and says what it found;
// once a person starts it, it records the install as a change, decided by
// policy for a personal deploy (E-190, E-196). A change that fails goes to
// the packer (E-187), whose manifests become the next revisions; the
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
	// uploads fail (E-188).
	Builder *Builder
	Now     func() time.Time
}

const (
	// maxDeployHistory is how many stage changes a deploy keeps.
	maxDeployHistory = 50
	// registryPatience is how long a registry may fail before the deploy
	// does.
	registryPatience = 5 * time.Minute
	// packerWait is how often a deploy looks at its packer's task, which
	// it does not watch.
	packerWait = 15 * time.Second
	// answerPatience is how long a new app may take to answer 2xx after
	// its change ended (E-186).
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
	res := &oci.Resolver{}
	if r.Builder != nil && r.Builder.Registry != nil {
		// An image the cell built is read where nodes pull it from.
		res.Mirrors = map[string]string{appRegistry: cmp.Or(r.Builder.Registry.URL, oci.RegistryURL)}
	}
	return res.Resolve(ctx, ref)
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
	if !ended(before.Stage) && ended(d.Status.Stage) {
		if err := r.dropCredentials(ctx, &d); err != nil {
			return ctrl.Result{}, err
		}
	}
	err = r.Status().Update(ctx, &d)
	if apierrors.IsRequestEntityTooLargeError(err) {
		// What the deploy holds does not fit in one object, as with the
		// packer's manifest and the one to install both near the limit: it
		// fails instead of trying again forever.
		d.Status = *before
		r.to(&d, cellv1.DeployFailed, "The deploy is larger than the cluster stores in one object: make its manifest smaller.")
		err = r.Status().Update(ctx, &d)
	}
	return res, err
}

func ended(s string) bool {
	return s == cellv1.DeployFailed || s == cellv1.DeployCancelled
}

// dropCredentials removes what people entered for a deploy that ends
// without its change (failed, rejected or cancelled): an install's whole
// store, so a later app of the name does not get it; for an update each
// value its app does not read, unless another deploy of the app is under way.
func (r *DeployReconciler) dropCredentials(ctx context.Context, d *cellv1.Deploy) error {
	st := d.Spec.Start
	if st == nil {
		return nil
	}
	store := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.CredentialsNamespace, Name: cell.CredentialStore(st.Name, st.Owner)}}
	// Another deploy of the app under way, as one adjusted (E-355), keeps
	// what was entered.
	var all cellv1.DeployList
	if err := r.List(ctx, &all); err != nil {
		return err
	}
	for _, e := range all.Items {
		if o := e.Spec.Start; o != nil && e.Name != d.Name && o.Name == st.Name && o.Owner == st.Owner && !e.Spec.Cancelled && e.Status.Stage != cellv1.DeployReady && !ended(e.Status.Stage) {
			return nil
		}
	}
	var app cellv1.App
	err := r.Get(ctx, client.ObjectKey{Name: st.Name}, &app)
	if apierrors.IsNotFound(err) && st.AppUID == "" {
		return client.IgnoreNotFound(r.Delete(ctx, store))
	}
	if err != nil || app.Spec.Owner != st.Owner {
		return client.IgnoreNotFound(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(store), store); err != nil {
		return client.IgnoreNotFound(err)
	}
	n := len(store.Data)
	for k := range store.Data {
		if !slices.ContainsFunc(app.Spec.Needs.Credentials, func(c cellv1.Credential) bool { return c.Name == k }) {
			delete(store.Data, k)
		}
	}
	if len(store.Data) == n {
		return nil
	}
	return r.Update(ctx, store)
}

func (r *DeployReconciler) step(ctx context.Context, d *cellv1.Deploy) (ctrl.Result, error) {
	switch d.Status.Stage {
	case cellv1.DeployReady, cellv1.DeployFailed, cellv1.DeployCancelled:
		return ctrl.Result{}, nil
	}
	// A deploy run again takes what to compare with from the one before
	// while that one's changes are as they ended, before its own run.
	if st := d.Spec.Start; st != nil && st.AppUID != "" && d.Status.From == nil {
		from, err := r.from(ctx, d)
		if err != nil {
			return ctrl.Result{}, err
		}
		d.Status.From = from
	}
	// A deploy runs for the account that started it (E-234): one that
	// names none ends as a cancelled one does.
	if st := d.Spec.Start; d.Spec.Cancelled || st != nil && st.ByID == "" {
		res, err := r.cancel(ctx, d)
		if err == nil && !d.Spec.Cancelled && d.Status.Stage == cellv1.DeployCancelled {
			r.to(d, cellv1.DeployCancelled, "Deploy "+d.Name+" names no account it runs for: start it again.")
		}
		return res, err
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
	// A manifest given while it waits names what it waits for, so a name
	// corrected is no longer asked for; one that does not read fails later.
	if d.Status.Stage == cellv1.DeployWaitingForYou && d.Spec.Revision > d.Status.Revision && d.Spec.Manifest != nil {
		var spec cellv1.AppSpec
		if json.Unmarshal(d.Spec.Manifest.Raw, &spec) == nil {
			d.Status.Credentials = asked(spec.Needs.Credentials, false)
		}
	}
	if d.Status.Stage == cellv1.DeployWaitingForYou && slices.ContainsFunc(d.Status.Credentials, func(c cellv1.DeployCredential) bool { return !c.Set }) {
		// Waiting for credentials: their store alone, not the pipeline
		// again, until all are there; then the step that asked for them.
		// A run again whose app is removed or replaced meanwhile ends, so it
		// does not wait forever nor hold the name.
		if st := d.Spec.Start; st.AppUID != "" {
			var app cellv1.App
			if err := r.Get(ctx, client.ObjectKey{Name: st.Name}, &app); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			} else if err != nil || string(app.UID) != st.AppUID {
				return r.fail(d, "App "+st.Name+" is removed or replaced: deploy it again.")
			}
		}
		if wait, err := r.askCredentials(ctx, d); err != nil || wait {
			return ctrl.Result{RequeueAfter: credentialsWait}, err
		}
		if d.Spec.Revision <= d.Status.Revision {
			r.to(d, cellv1.DeployUnderstood, "Credentials entered: the platform records the install.")
			return r.start(ctx, d)
		}
		r.to(d, cellv1.DeployStartStage, "Credentials entered: the platform records the manifest.")
	}
	return r.follow(ctx, d)
}

// credentialsWait is how often a deploy looks for credentials it waits for.
const credentialsWait = 5 * time.Second

// askCredentials marks which of the deploy's credentials their store holds
// (E-199) and asks the person for the rest; it says whether one is missing.
func (r *DeployReconciler) askCredentials(ctx context.Context, d *cellv1.Deploy) (bool, error) {
	if len(d.Status.Credentials) == 0 {
		return false, nil
	}
	var store corev1.Secret
	err := r.Get(ctx, client.ObjectKey{Namespace: cell.CredentialsNamespace, Name: cell.CredentialStore(d.Spec.Start.Name, d.Spec.Start.Owner)}, &store)
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}
	var missing []string
	for i := range d.Status.Credentials {
		c := &d.Status.Credentials[i]
		c.Set = len(store.Data[c.Name]) > 0
		if !c.Set {
			missing = append(missing, c.Name)
		}
	}
	if len(missing) == 0 {
		return false, nil
	}
	r.to(d, cellv1.DeployWaitingForYou, "App "+d.Spec.Start.Name+" needs credentials only you know.")
	d.Status.Question = "Enter the credentials app " + d.Spec.Start.Name + " needs: " + strings.Join(missing, ", ") + "."
	return true, nil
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
			if ok, err := r.agentRuns(ctx); err != nil {
				return ctrl.Result{}, err
			} else if ok {
				summary += " It names no port: the packer looks it up."
			} else {
				summary += " It names no port: say which one it listens on."
			}
		}
		summary += udpPorts(spec, img.UDPPorts)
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
		summary = fmt.Sprintf("An App manifest for %s, version %s.", cmp.Or(s.Title, metaName), s.Version)
		if in.Kind == "catalog" {
			summary = fmt.Sprintf("%s %s from the catalog.", cmp.Or(s.Title, in.Catalog), s.Version)
		}
	case "compose":
		services, project, err := composeServices(in.Text)
		if err != nil {
			return r.fail(d, "The Compose file does not read: "+err.Error())
		}
		det.Services = services
		name = project
		summary = "A Compose file with " + servicesText(services) + ": the packer turns it into an app once you start it."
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
		if in.AppUID != "" && string(app.UID) != in.AppUID {
			return r.fail(d, "App "+in.App+" is another app than the one shared: share it anew.")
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
// now, so the app runs what was read (E-194): the app's by the digest of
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
	tag, err := fill(cmp.Or(img.Tag, s.Version))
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
		repo, err := fill(cmp.Or(c.Repository, img.Repository))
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
// again under it (E-194). A shared app's cannot be, as it would no longer
// run what was tested (E-193): that is why it fails.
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
			return cmp.Or(c.Repository, img.Repository) + ":" + c.Tag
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
	return nil, fmt.Sprintf("The image runs on %s; the cell's machines are %s.", cmp.Or(strings.Join(platforms, ", "), "no known platform"), strings.Join(machines, ", ")), nil
}

// start runs what the person started: the packer for a Compose file, the
// install of the found manifest otherwise.
func (r *DeployReconciler) start(ctx context.Context, d *cellv1.Deploy) (ctrl.Result, error) {
	if same, err := r.sameCommit(ctx, d); err != nil || same {
		if err != nil {
			return ctrl.Result{}, err
		}
		return r.unchanged(ctx, d, "Commit "+d.Status.Source.Commit[:min(12, len(d.Status.Source.Commit))]+" runs already.", nil)
	}
	if builds(d) {
		return r.build(ctx, d)
	}
	// The packer takes a Compose file, and a source rules could not place.
	unknown := d.Status.Detected != nil && d.Status.Detected.Kind == "unknown"
	if !compose(d) && !unknown {
		if d.Status.Manifest == nil {
			return r.fail(d, "Nothing to install.")
		}
		// A published image goes by the packer first when an agent runs
		// (E-355): it knows what the image needs that its config does not
		// say. Without one the rules' manifest installs, as before.
		if d.Spec.Input.Kind == "image" && d.Spec.Start.AppUID == "" {
			if ok, err := r.agentRuns(ctx); err != nil {
				return ctrl.Result{}, err
			} else if ok {
				return r.packImage(ctx, d)
			}
		}
		return r.recordFound(ctx, d)
	}
	if ok, err := r.agentRuns(ctx); err != nil || !ok {
		if err != nil {
			return ctrl.Result{}, err
		}
		return r.fail(d, "The agent packages this source, and this cell has no model provider: an admin sets one in Models, then deploy again.")
	}
	text, found := "", "the source of the scan below: rules found no "+manifestFile+", Compose file, Dockerfile or app the builder knows. Find how the app runs from its files, a published image its README or registry names for example, or answer why it cannot run"
	if compose(d) {
		var err error
		if text, err = r.detectedText(ctx, d); err != nil {
			r.to(d, d.Status.Stage, "Reading the Compose file again: "+err.Error())
			return ctrl.Result{RequeueAfter: 20 * time.Second}, nil
		}
		found = "the Compose file below"
		if d.Status.Source != nil {
			found = "the Compose file " + d.Status.Detected.Path + " below; images it builds need the platform's builder, so prefer published images"
		}
	}
	brief, err := packerBrief(d, found)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The packer's model reads no secret's value in the file (E-103): it
	// declares one as a credential the person enters.
	text = cell.WithholdText(text)
	if err := r.openPacker(ctx, d, brief, text); err != nil {
		return ctrl.Result{}, err
	}
	r.to(d, cellv1.DeployBuild, "The packer turns the source into an app.")
	return ctrl.Result{RequeueAfter: packerWait}, nil
}

// recordFound records the manifest the rules found, named for the start.
func (r *DeployReconciler) recordFound(ctx context.Context, d *cellv1.Deploy) (ctrl.Result, error) {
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

// packImage opens the packer for a published image (E-355): it adds what
// the image needs to the rules' manifest, or answers that it knows nothing
// to add, and the rules' manifest installs.
func (r *DeployReconciler) packImage(ctx context.Context, d *cellv1.Deploy) (ctrl.Result, error) {
	found := "image " + d.Status.Image + ". The rules made the manifest below from its config (version, port, platforms) and put it behind the cell's login. You cannot read the image's files: from what you know of this image and its documentation, add only what you are sure it needs to run, such as its database, cache or bucket wired into the variables it reads, its storage, the settings it must have, its secrets, and sign-in with cell accounts when it supports OpenID Connect. Keep source.image as it is. When you know nothing to add, answer so, and the platform installs the rules' manifest"
	if d.Spec.Start.Port == 0 && d.Status.Detected.Port == 0 {
		found += ". The image names no port: set access.port to the one its web interface listens on, from its documentation; without it the app does not install"
	}
	brief, err := packerBrief(d, found)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.openPacker(ctx, d, brief, "The rules' manifest:\n"+string(cell.WithholdJSON(d.Status.Manifest.Raw))); err != nil {
		return ctrl.Result{}, err
	}
	r.to(d, cellv1.DeployBuild, "The packer reads what the image needs.")
	return ctrl.Result{RequeueAfter: packerWait}, nil
}

// packerBrief tells the packer what it packages for d: what was found,
// the scan of the source (E-316) and the setup the person chose (E-255).
func packerBrief(d *cellv1.Deploy, found string) (string, error) {
	brief := fmt.Sprintf("Deploy %s: package app %s (%s) from %s. Write the manifest with setDeployManifest; the platform installs it and tells you how it went. Read the deploy with getDeploy.\n\n",
		d.Name, d.Spec.Start.Name, mode(d), found)
	if d.Spec.Start.AppUID != "" {
		brief += "The app runs already, from an earlier version of these files: read it with getApp, keep what it sets and change what the files change.\n\n"
	}
	if src := d.Status.Source; src != nil {
		brief += fmt.Sprintf("Read the files of source %s with listDeployFiles: its README, example settings and Compose files first.\n\n", src.Artifact)
	}
	if scan := d.Status.Detected.Scan; scan != nil {
		js, err := json.Marshal(scan)
		if err != nil {
			return "", err
		}
		brief += "The platform's scan of the source: files that say how the app runs, Compose services, the variables the source names with a class each, and what it needs. The classes are guesses by name: confirm them in the files. " + cell.WithholdText(string(js)) + "\n\n"
	}
	if set := d.Spec.Start.Setup; set != nil {
		chosen, err := json.Marshal(set)
		if err != nil {
			return "", err
		}
		brief += "The person chose this setup when they started it (E-255). The platform applies it to the manifest you write: a block switched on gets its need and its variable unless your manifest sets that variable, a block switched off loses both, and the ports, names, storage, settings and secrets are added or removed. Wire everything else the app reads as usual: " + cell.WithholdText(string(chosen)) + "\n\n"
	}
	return brief, nil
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
		input = "(Too long to quote here: read it with listDeployFiles, or with getDeploy for a pasted file.)"
	}
	t := &cellv1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: packerTask(d), Labels: map[string]string{cellv1.LabelDeploy: d.Name}},
		Spec: cellv1.TaskSpec{Kind: "package", App: d.Spec.Start.Name, Input: brief + input,
			Requester: cellv1.Requester{Kind: "Human", Name: d.Spec.Start.By, ID: d.Spec.Start.ByID}},
	}
	if err := r.Create(ctx, t); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	d.Status.Task = t.Name
	return nil
}

// record records revision rev of the deploy's manifest as a change: the
// install, or an update of the app an earlier revision installed. A
// personal deploy's start decided it (E-190); a company deploy's waits for
// an admin (E-194).
func (r *DeployReconciler) record(ctx context.Context, d *cellv1.Deploy, rev int32, raw []byte) (ctrl.Result, error) {
	st := d.Spec.Start
	var spec cellv1.AppSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return r.fail(d, "The manifest does not read: "+err.Error())
	}
	// Only the API's copy makes a copy of an app (E-318).
	spec.CopyOf = nil
	// The person's setup goes into the found manifest and the packer's,
	// not into one a person wrote by hand, and before the personal profile
	// (E-255).
	if by := d.Spec.ManifestBy; rev == 0 || by == nil || by.Kind != "Human" {
		// What the scan says for sure goes into the rules' manifest of a
		// build's install first, so the person sees and changes it (E-355).
		if rev == 0 && builds(d) && st.AppUID == "" {
			d.Status.Detected.Scan.Setup().Apply(&spec)
		}
		st.Setup.Apply(&spec)
	}
	st.Settle(&spec)
	// The port the start names goes into the first manifest: the found
	// one, or for a Compose file the packer's first.
	if st.Port != 0 && (rev == 0 || rev == 1 && d.Status.Task != "") {
		spec.Access.Port = st.Port
	}
	if spec.Access.Port == 0 && st.AppUID != "" {
		// A new version that names no port, as an image without EXPOSE,
		// keeps the app's.
		var app cellv1.App
		if err := r.Get(ctx, client.ObjectKey{Name: st.Name}, &app); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		} else if err == nil && string(app.UID) == st.AppUID {
			spec.Access.Port = app.Spec.Access.Port
		}
	}
	err := r.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: st.Name}, Spec: spec}, client.DryRunAll)
	switch {
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return r.fail(d, "The manifest does not make an app: "+err.Error())
	case err != nil && !apierrors.IsAlreadyExists(err):
		return ctrl.Result{}, err
	}
	// Credentials only the person knows come before the change (E-199).
	d.Status.Credentials = asked(spec.Needs.Credentials, false)
	if wait, err := r.askCredentials(ctx, d); err != nil || wait {
		return ctrl.Result{RequeueAfter: credentialsWait}, err
	}
	desired, err := json.Marshal(spec)
	if err != nil {
		return ctrl.Result{}, err
	}
	// What an update holds in one object of the cluster's store: the
	// manifest, its patch, the app's spec before it and the whole spec when
	// it writes one. Measured as the store writes it, where <, > and & take
	// six characters each.
	held := len(desired)
	cr := &cellv1.ChangeRequest{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-r%d", d.Name, rev), Labels: map[string]string{cellv1.LabelDeploy: d.Name}},
		Spec: cellv1.ChangeRequestSpec{
			App: st.Name, Action: actionInstall, Patch: &apiextensionsv1.JSON{Raw: desired},
			Requester: cellv1.Requester{Kind: "Human", Name: st.By, ID: st.ByID},
			Reason:    fmt.Sprintf("Deploy %s (%s): %s", d.Name, d.Spec.Input.Kind, cmp.Or(d.Status.Summary, "install")),
			Risk:      "high",
			Approval:  cellv1.Approval{Required: true},
		},
	}
	if d.Spec.Input.Kind == "catalog" && st.Setup == nil {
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
	// The ports the app holds after the change, and before it.
	newAccess, oldAccess := spec.Access, cellv1.Access{}
	var app cellv1.App
	err = r.Get(ctx, client.ObjectKey{Name: st.Name}, &app)
	switch {
	case apierrors.IsNotFound(err) && st.AppUID != "":
		return r.fail(d, "App "+st.Name+" is gone: run the deploy again to install it.")
	case apierrors.IsNotFound(err):
	case err != nil:
		return ctrl.Result{}, err
	default:
		ours, err := r.installedApp(ctx, d, &app)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ours && (st.AppUID == "" || st.AppUID != string(app.UID)) {
			return r.fail(d, "App "+st.Name+" exists already, and this deploy did not install it.")
		}
		if app.Spec.Owner != st.Owner {
			return r.fail(d, "App "+st.Name+" belongs to "+cmp.Or(app.Spec.Owner, "the company")+" now.")
		}
		live, err := json.Marshal(app.Spec)
		if err != nil {
			return ctrl.Result{}, err
		}
		oldAccess = app.Spec.Access
		from := live
		again := st.AppUID != ""
		if again {
			// Run again: only what changed since the manifest last put in
			// place, d's own or the app's last deploy's, so what people set
			// on the app since stays (E-195).
			base, err := r.base(ctx, d)
			if err != nil {
				return ctrl.Result{}, err
			}
			if base == nil {
				return r.fail(d, "No earlier deploy of app "+st.Name+" put it in place to compare with: change the app itself, or remove it and deploy again.")
			}
			from = base
		}
		// A port people opened on the app by hand stays theirs when the
		// source now brings one of its name or number: both would clash.
		// One the source had before is the source's to change.
		var was cellv1.AppSpec
		if err := json.Unmarshal(from, &was); err != nil {
			return ctrl.Result{}, err
		}
		clashes := func(ports []cellv1.Port, p cellv1.Port) bool {
			return slices.ContainsFunc(ports, func(h cellv1.Port) bool { return h.Name == p.Name || portKey(h) == portKey(p) })
		}
		kept := slices.DeleteFunc(slices.Clone(spec.Access.Ports), func(p cellv1.Port) bool {
			return clashes(oldAccess.Ports, p) && !clashes(was.Access.Ports, p)
		})
		if len(kept) != len(spec.Access.Ports) {
			spec.Access.Ports = kept
			newAccess = spec.Access
			if desired, err = json.Marshal(spec); err != nil {
				return ctrl.Result{}, err
			}
		}
		patch, err := jsonpatch.CreateMergePatch(from, desired)
		if err != nil {
			return ctrl.Result{}, err
		}
		if again && string(patch) == "{}" {
			return r.unchanged(ctx, d, "Nothing changed.", desired)
		}
		if again {
			merged, why, err := keepEdits(from, live, desired)
			if err != nil {
				return ctrl.Result{}, err
			}
			if why != "" {
				return r.fail(d, "App "+st.Name+": "+why+". Change the app itself, or remove it and deploy again.")
			}
			// The merge can make what neither side had, so the cluster
			// checks it before anyone approves.
			check := app.DeepCopy()
			check.Spec = cellv1.AppSpec{}
			if err := json.Unmarshal(merged, &check.Spec); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.Update(ctx, check, client.DryRunAll); apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
				return r.fail(d, "App "+st.Name+" with its changes and the new source does not make an app: "+err.Error())
			} else if err != nil {
				return ctrl.Result{}, err
			}
			newAccess = check.Spec.Access
			if patch, err = jsonpatch.CreateMergePatch(live, merged); err != nil {
				return ctrl.Result{}, err
			}
			// A merge patch removes what it sets to null: an update with a
			// null the source sets writes the whole spec.
			got, err := jsonpatch.MergePatch(live, patch)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !sameJSON(got, merged) {
				cr.Spec.Replace = &apiextensionsv1.JSON{Raw: merged}
				held += len(merged)
			}
			if string(patch) == "{}" {
				return r.unchanged(ctx, d, "The app has these changes already.", desired)
			}
		}
		cr.Spec.Action, cr.Spec.Patch.Raw = actionUpdate, patch
		held += len(live) + len(patch)
		cr.Spec.Manifest = &apiextensionsv1.JSON{Raw: desired}
		cr.Spec.Approval.AppUID = string(app.UID)
		// The patch is against the app as it is now: the change fails when
		// the app changed before it runs, as while it waits for an admin.
		cr.Annotations = map[string]string{cellv1.AnnotationAppGeneration: strconv.FormatInt(app.Generation, 10), cellv1.AnnotationAppUID: string(app.UID)}
	}
	// An install holds the manifest once, which detection and the API read
	// at most 1 MiB of; an update holds it with the app as it is and more.
	const maxHeld = 1 << 20
	if held > maxHeld && cr.Spec.Action == actionUpdate {
		return r.fail(d, fmt.Sprintf("The update is larger than %d MiB as the cluster stores it, where each <, > and & takes six characters: the manifest, the app as it is and the patch, together.", maxHeld>>20))
	}
	// The deploy then holds the manifest too: one that would not fit fails
	// before its change exists, which could run without it.
	after := d.DeepCopy()
	after.Status.Manifest = &apiextensionsv1.JSON{Raw: desired}
	if b, err := json.Marshal(after); err != nil {
		return ctrl.Result{}, err
	} else if len(b) > maxHeld {
		return r.fail(d, fmt.Sprintf("The deploy with its manifest is larger than %d MiB: make the manifest smaller.", maxHeld>>20))
	}
	// Another person's manifest for a personal deploy (an admin's) waits
	// for an admin.
	if st.Mode == "personal" && (cr.Spec.Requester.Kind != "Human" || cr.Spec.Requester.Name == st.By) {
		cr.Spec.Approval = cellv1.Approval{Required: true, Decision: "Approved", By: cellv1.PolicyPersonal,
			At: ptr(metav1.NewTime(r.now())), AppUID: cr.Spec.Approval.AppUID}
	}
	// A subdomain another app serves fails here rather than after the
	// approval, on the access the change writes, as the API refuses it for
	// an app's own change (E-228).
	var apps cellv1.AppList
	if err := r.List(ctx, &apps); err != nil {
		return ctrl.Result{}, err
	}
	for _, a := range apps.Items {
		for _, sub := range a.Spec.Access.Subdomains() {
			if a.Name != st.Name && slices.Contains(newAccess.Subdomains(), sub) {
				return r.fail(d, fmt.Sprintf("Subdomain %s is taken by app %s.", sub, a.Name))
			}
		}
	}
	cr.Spec.Reason += portsNote(st.Name, oldAccess, newAccess)
	if err := r.Create(ctx, cr); err != nil && !apierrors.IsAlreadyExists(err) {
		if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsRequestEntityTooLargeError(err) {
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
	r.to(d, cellv1.DeployStartStage, "Change "+cr.Name+" "+does(cr)+" the app.")
	return ctrl.Result{}, nil
}

func compose(d *cellv1.Deploy) bool {
	return d.Status.Detected != nil && d.Status.Detected.Kind == "compose"
}

// asked is the deploy status entry for each credential of cs, set or not;
// nil for none.
func asked(cs []cellv1.Credential, set bool) []cellv1.DeployCredential {
	var out []cellv1.DeployCredential
	for _, c := range cs {
		out = append(out, cellv1.DeployCredential{Name: c.Name, Description: c.Description, Set: set})
	}
	return out
}

// does is what change cr of a deploy does to its app.
func does(cr *cellv1.ChangeRequest) string {
	if cr.Spec.Action == actionUpdate {
		return "updates"
	}
	return "installs"
}

// sameCommit says whether d, run again, fetched the commit the deploy it
// follows made the app of: nothing to build, and the app stays. Only when
// that one ended with its rules' change, the packer's for a Compose file,
// or none: a fix after the rules' change may have put an older manifest
// back, and the rules' change of the commit then still has to run.
func (r *DeployReconciler) sameCommit(ctx context.Context, d *cellv1.Deploy) (bool, error) {
	st, src := d.Spec.Start, d.Status.Source
	if st.Follows == "" || st.AppUID == "" || src == nil || src.Commit == "" {
		return false, nil
	}
	var f cellv1.Deploy
	if err := r.Get(ctx, client.ObjectKey{Name: st.Follows}, &f); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if f.Status.Stage != cellv1.DeployReady || f.Status.Source == nil || f.Status.Source.Commit != src.Commit {
		return false, nil
	}
	if f.Status.Change != "" {
		// Its last change must be the one in place: a packer's manifest that
		// changed nothing after a rolled-back change leaves Change on that one.
		cr, _, err := r.inPlace(ctx, &f, st.AppUID)
		if err != nil || cr == nil || cr.Name != f.Status.Change {
			return false, err
		}
		if !compose(&f) && cr.Name != f.Name+"-r0" {
			return false, nil
		}
	}
	// The image the commit built must still be in the cell's registry: a
	// lost one, or a registry that does not answer, builds again. d carries
	// it on, so the next run checks it as well.
	if builds(d) {
		if f.Status.Image == "" {
			return false, nil
		}
		if _, err := r.resolve(ctx, f.Status.Image); err != nil {
			return false, nil
		}
	}
	d.Status.Image = f.Status.Image
	return true, nil
}

// unchanged ends d run again with nothing to change: its app runs what it
// would install.
// Given desired, the manifest the app has, d holds it for the next run to
// compare with; else d names on what it compared with.
func (r *DeployReconciler) unchanged(ctx context.Context, d *cellv1.Deploy, why string, desired []byte) (ctrl.Result, error) {
	st := d.Spec.Start
	name := st.Name
	var app cellv1.App
	if err := r.Get(ctx, client.ObjectKey{Name: name}, &app); err != nil {
		if apierrors.IsNotFound(err) {
			return r.fail(d, "App "+name+" is gone: run the deploy again to install it.")
		}
		return ctrl.Result{}, err
	}
	if st.AppUID != "" && string(app.UID) != st.AppUID {
		return r.fail(d, "App "+name+" is not the one deploy "+st.Follows+" made.")
	}
	// As an install would, it ends with the app healthy: one that failed
	// its check fails it, one that starts or changes still is waited for.
	if !appReadyAt(&app, app.Generation) {
		if app.Status.Phase == cellv1.PhaseNeedsAttention {
			return r.fail(d, "App "+name+" runs what this deploy installs, but it is not healthy: fix the app, or remove it and deploy again.")
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	// It has run healthy already: one that does not answer 2xx now, as a
	// deploy's check asks, fails it at once.
	if path, err := r.probe(ctx, &app); err != nil {
		return r.fail(d, "App "+name+" runs what this deploy installs, but "+path+" does not answer 2xx: "+err.Error()+". Fix the app or set its health path, then run the deploy again.")
	}
	// It takes the app's credentials as an install would, so its page can
	// enter them anew.
	d.Status.Credentials = asked(app.Spec.Needs.Credentials, false)
	if wait, err := r.askCredentials(ctx, d); err != nil || wait {
		return ctrl.Result{RequeueAfter: credentialsWait}, err
	}
	if desired != nil {
		d.Status.Manifest, d.Status.From = &apiextensionsv1.JSON{Raw: desired}, &cellv1.DeployBase{Deploy: d.Name}
	}
	d.Status.App, d.Status.AppUID, d.Status.URL = name, string(app.UID), app.Status.URL
	r.to(d, cellv1.DeployReady, why+" App "+name+" stays as it is.")
	return ctrl.Result{}, nil
}

// base is the manifest a revision of d compares with: that of d's latest
// change still in place, else what the deploy d follows left (from).
func (r *DeployReconciler) base(ctx context.Context, d *cellv1.Deploy) ([]byte, error) {
	if cr, _, err := r.inPlace(ctx, d, d.Spec.Start.AppUID); err != nil || cr != nil {
		return manifestOf(cr), err
	}
	from := d.Status.From
	if from == nil {
		var err error
		if from, err = r.from(ctx, d); err != nil {
			return nil, err
		}
	}
	return r.held(ctx, from)
}

// from names what holds the manifest the deploy d runs again left on d's
// app to compare with; nil when not known. One with a change still in
// place left the rules' manifest when the rules' change took effect, so
// later fixes count as edits on top; else, and always for a Compose file,
// which the rules do not read, the manifest of that change. One that
// changed nothing names itself in its status.from, its status.manifest
// being what the app has, and one whose change did not take effect carries
// on there what it took from the deploy before it, so a row of failed runs
// does not lose it. Only deploys of d's app count: not another app's, nor
// an install of an app gone since.
func (r *DeployReconciler) from(ctx context.Context, d *cellv1.Deploy) (*cellv1.DeployBase, error) {
	uid, name := d.Spec.Start.AppUID, d.Spec.Start.Follows
	if uid == "" || name == "" {
		return nil, nil
	}
	var f cellv1.Deploy
	if err := r.Get(ctx, client.ObjectKey{Name: name}, &f); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if f.Spec.Start == nil || f.Spec.Start.AppUID != "" && f.Spec.Start.AppUID != uid {
		return nil, nil
	}
	cr, rules, err := r.inPlace(ctx, &f, uid)
	switch {
	case err != nil:
		return nil, err
	case cr != nil && rules != nil && !compose(&f):
		return &cellv1.DeployBase{Change: rules.Name}, nil
	case cr != nil:
		return &cellv1.DeployBase{Change: cr.Name}, nil
	case f.Spec.Start.AppUID == "":
		// An install that put nothing in place on d's app.
		return nil, nil
	case f.Status.From != nil:
		return f.Status.From.DeepCopy(), nil
	}
	return nil, nil
}

// held is the manifest what b names holds; nil when it is gone, which
// fails the run that compares with it.
func (r *DeployReconciler) held(ctx context.Context, b *cellv1.DeployBase) ([]byte, error) {
	switch {
	case b == nil:
	case b.Change != "":
		var cr cellv1.ChangeRequest
		if err := r.Get(ctx, client.ObjectKey{Name: b.Change}, &cr); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		return manifestOf(&cr), nil
	case b.Deploy != "":
		var f cellv1.Deploy
		if err := r.Get(ctx, client.ObjectKey{Name: b.Deploy}, &f); err != nil || f.Status.Manifest == nil {
			return nil, client.IgnoreNotFound(err)
		}
		return f.Status.Manifest.Raw, nil
	}
	return nil, nil
}

// inPlace is the latest revision's change of f still in place on app uid,
// and the rules' change (revision 0) when it took effect on it. A change
// took effect when it succeeded, or as an install that failed after it
// applied, which leaves the app as installed for diagnosis. An update that
// failed rolled the spec back.
func (r *DeployReconciler) inPlace(ctx context.Context, f *cellv1.Deploy, uid string) (*cellv1.ChangeRequest, *cellv1.ChangeRequest, error) {
	changes, err := r.changes(ctx, f)
	if err != nil {
		return nil, nil, err
	}
	var out, rules *cellv1.ChangeRequest
	latest := int64(-1)
	for i, cr := range changes {
		put := cr.Status.Phase == cellv1.RunSucceeded ||
			cr.Spec.Action == actionInstall && cr.Status.Phase == cellv1.RunFailed && cr.Status.AppliedAt != nil
		rev, err := strconv.ParseInt(cr.Name[strings.LastIndex(cr.Name, "-r")+2:], 10, 32)
		if !put || cr.Status.AppUID != uid || err != nil {
			continue
		}
		if rev == 0 {
			rules = &changes[i]
		}
		if rev > latest {
			out, latest = &changes[i], rev
		}
	}
	return out, rules, nil
}

// manifestOf is the manifest change cr of a deploy put in place, nil when
// not known. Every update a deploy records carries its manifest: deploys and
// the field reach cells in one release, so no older change lacks it.
func manifestOf(cr *cellv1.ChangeRequest) []byte {
	switch {
	case cr == nil:
	case cr.Spec.Action == actionInstall && cr.Spec.Patch != nil:
		return cr.Spec.Patch.Raw
	case cr.Spec.Manifest != nil:
		return cr.Spec.Manifest.Raw
	}
	return nil
}

// take sets keys of to as from has them: absent where from lacks them.
// Nil maps take nothing.
func take(to, from map[string]any, keys ...string) {
	if to == nil || from == nil {
		return
	}
	for _, k := range keys {
		if v, ok := from[k]; ok {
			to[k] = v
		} else {
			delete(to, k)
		}
	}
}

// keepEdits puts what the source changed from base to desired onto live,
// the app as it is, so what people set on it since its last deploy stays
// (E-195); why says what both changed where neither can win.
func keepEdits(base, live, desired []byte) (out []byte, why string, err error) {
	// Numbers stay as written: a float would round a large integer.
	decode := func(raw []byte, v *any) error {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		return dec.Decode(v)
	}
	var b, l, d any
	if err := errors.Join(decode(base, &b), decode(live, &l), decode(desired, &d)); err != nil {
		return nil, "", err
	}
	// The app's image is one setting: a repository people moved, as to a
	// mirror, with another version from the source could pull a release
	// the repository lacks.
	ref := func(v any) []any {
		m, _ := v.(map[string]any)
		src, _ := m["source"].(map[string]any)
		img, _ := src["image"].(map[string]any)
		return []any{img["repository"], img["tag"], m["version"], m["digests"]}
	}
	same := equality.Semantic.DeepEqual
	rb, rl, rd := ref(b), ref(l), ref(d)
	if !same(rl[0], rb[0]) && !same(rb, rd) && !same(rl[0], rd[0]) {
		return nil, "source.image.repository changed on the app since its last deploy, and the new source brings another image", nil
	}
	// So does a container without a repository of its own: it pulls the
	// tag the source gives it from the app's moved repository.
	if !same(rl[0], rb[0]) && !same(ownTags(b), ownTags(d)) {
		return nil, "source.image.repository changed on the app since its last deploy, and the new source changes a container of the app's image", nil
	}
	if !same(rb, rl) && !same(rb, rd) {
		// Both changed the image: the source's comes whole, so a version
		// never meets another repository. Only the chosen version's pin
		// comes with it; pins people added for others merge as usual.
		lm, _ := l.(map[string]any)
		dm, _ := d.(map[string]any)
		take(lm, dm, "version")
		v, _ := dm["version"].(string)
		dd, _ := dm["digests"].(map[string]any)
		if ld, _ := lm["digests"].(map[string]any); ld != nil || dd[v] != nil {
			if ld == nil {
				ld = map[string]any{}
				lm["digests"] = ld
			}
			if dg, ok := dd[v]; ok {
				ld[v] = dg
			} else {
				delete(ld, v)
			}
		}
		ls, _ := lm["source"].(map[string]any)
		ds, _ := dm["source"].(map[string]any)
		li, _ := ls["image"].(map[string]any)
		di, _ := ds["image"].(map[string]any)
		take(li, di, "repository", "tag")
	}
	merged, why := merge3(b, l, d, "")
	if why != "" {
		return nil, why, nil
	}
	out, err = json.Marshal(merged)
	return out, "", err
}

// ownTags is the tags of an app's containers that pull from its repository,
// by name.
func ownTags(app any) map[string]any {
	out := map[string]any{}
	m, _ := app.(map[string]any)
	src, _ := m["source"].(map[string]any)
	img, _ := src["image"].(map[string]any)
	cs, _ := img["containers"].([]any)
	for _, c := range cs {
		if c, _ := c.(map[string]any); c["repository"] == nil {
			out[fmt.Sprint(c["name"])] = c["tag"]
		}
	}
	return out
}

// absent is a key a side does not have, unlike one set to null.
type missing struct{}

var absent any = missing{}

// merge3 is the three-way merge of one value at path at: a value the
// source kept takes live's, one people kept takes the source's. Maps
// merge by key, and lists by each item's name or path, down to what both
// changed: there the source wins, but a list without such keys that both
// changed is a conflict, as is a value both changed differently where one
// side takes it from a reference (valueFrom).
// A key set to null stays, unlike one absent.
func merge3(base, live, desired any, at string) (any, string) {
	same := equality.Semantic.DeepEqual
	switch {
	case same(base, desired):
		return live, ""
	case same(base, live), same(live, desired):
		return desired, ""
	}
	if _, obj := base.(map[string]any); obj && desired == absent {
		// The source removed an object: all of it goes, what people added
		// inside too, as a part of it alone may not hold. A list's items
		// are whole, so those people added stay.
		return absent, ""
	}
	if _, obj := base.(map[string]any); obj && live == absent {
		// People removed an object the source changed: it comes back
		// whole, as the source has it.
		return desired, ""
	}
	if m, ok := asEach[map[string]any](base, live, desired); ok {
		get := func(m map[string]any, k string) any {
			if v, ok := m[k]; ok {
				return v
			}
			return absent
		}
		// A value and a valueFrom are one setting: both sides changed it,
		// one of them to a reference, is a conflict (a merged reference
		// could name a Secret and a ConfigMap at once).
		one := func(m map[string]any) []any { return []any{get(m, "value"), get(m, "valueFrom")} }
		from := func(p []any) bool { return p[1] != absent && p[1] != nil }
		if b, l, d := one(m[0]), one(m[1]), one(m[2]); !same(b, l) && !same(b, d) && !same(l, d) && (from(l) || from(d)) {
			return nil, at + " changed on the app since its last deploy, and the new source changes it too"
		}
		// So are a container's repository and tag, as for the app's image.
		img := func(m map[string]any) []any { return []any{get(m, "repository"), get(m, "tag")} }
		if b, l, d := img(m[0]), img(m[1]), img(m[2]); !same(l[0], b[0]) && !same(b, d) && !same(l[0], d[0]) {
			return nil, at + " changed on the app since its last deploy, and the new source changes it too"
		} else if !same(b, l) && !same(b, d) {
			take(m[1], m[2], "repository", "tag")
		}
		out := map[string]any{}
		for _, side := range m[1:] {
			for k := range side {
				if _, done := out[k]; done {
					continue
				}
				v, why := merge3(get(m[0], k), get(m[1], k), get(m[2], k), join(at, k))
				if why != "" {
					return nil, why
				}
				if v != absent {
					out[k] = v
				}
			}
		}
		return out, ""
	}
	if l, ok := asEach[[]any](base, live, desired); ok {
		return mergeList(l[0], l[1], l[2], at)
	}
	return desired, ""
}

// mergeList merges lists by each item's name or path: the source drops,
// changes and adds items, and what people added stays. An item people
// removed stays removed unless the source changed it. The order is the
// source's, or people's when only they moved items all three have; an item
// only the other side has goes after the item before it there. Both moving
// those items differently is a conflict, as is a key two items share.
func mergeList(base, live, desired []any, at string) (any, string) {
	index := func(list []any) (map[string]any, bool) {
		out := map[string]any{}
		for _, v := range list {
			k := itemKey(v)
			if _, dup := out[k]; k == "" || dup {
				return nil, false
			}
			out[k] = v
		}
		return out, true
	}
	b, okB := index(base)
	l, okL := index(live)
	d, okD := index(desired)
	if !okB || !okL || !okD {
		return nil, at + " changed on the app since its last deploy, and the new source changes it too"
	}
	keep := map[string]any{}
	for _, v := range live {
		k := itemKey(v)
		was, inBase := b[k]
		if !inBase {
			was = absent
		}
		now, inDesired := d[k]
		switch {
		case inDesired:
			m, why := merge3(was, v, now, at+"["+k+"]")
			if why != "" {
				return nil, why
			}
			keep[k] = m
		case !inBase:
			keep[k] = v
		}
	}
	for _, v := range desired {
		k := itemKey(v)
		was, inBase := b[k]
		if _, inLive := l[k]; !inLive && (!inBase || !equality.Semantic.DeepEqual(was, v)) {
			keep[k] = v
		}
	}
	shared := func(list []any) []string {
		var out []string
		for _, v := range list {
			k := itemKey(v)
			_, inB := b[k]
			_, inL := l[k]
			_, inD := d[k]
			if inB && inL && inD {
				out = append(out, k)
			}
		}
		return out
	}
	first, second, in := desired, live, d
	if sb, sl, sd := shared(base), shared(live), shared(desired); !slices.Equal(sl, sb) {
		if !slices.Equal(sd, sb) && !slices.Equal(sd, sl) {
			return nil, "the order of " + at + " changed on the app since its last deploy, and the new source changes it too"
		}
		first, second, in = live, desired, l
	}
	after, prev := map[string][]string{}, ""
	for _, v := range second {
		k := itemKey(v)
		if _, ok := in[k]; ok {
			prev = k
			continue
		}
		after[prev] = append(after[prev], k)
	}
	out := []any{}
	take := func(keys ...string) {
		for _, k := range keys {
			if v, ok := keep[k]; ok {
				out = append(out, v)
				delete(keep, k)
			}
		}
	}
	take(after[""]...)
	for _, v := range first {
		k := itemKey(v)
		take(k)
		take(after[k]...)
	}
	if len(out) == 0 && desired == nil {
		return absent, ""
	}
	return out, ""
}

// asEach gives vs as Ts, a missing value as the zero T; false unless each
// is a T or missing, and one is a T. A null is a value of its own: where
// one side has it, the source wins, and a null the source sets fails the
// update loudly (record).
func asEach[T any](vs ...any) ([]T, bool) {
	out, some := make([]T, len(vs)), false
	for i, v := range vs {
		if v == absent {
			continue
		}
		t, ok := v.(T)
		if !ok {
			return nil, false
		}
		out[i], some = t, true
	}
	return out, some
}

func join(at, k string) string {
	if at == "" {
		return k
	}
	return at + "." + k
}

func itemKey(v any) string {
	m, _ := v.(map[string]any)
	for _, f := range []string{"name", "path"} {
		if s, ok := m[f].(string); ok && s != "" {
			return f + "=" + s
		}
	}
	return ""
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
	// Built once: the packer's task holds the deploy after the build.
	if d.Status.Change == "" && builds(d) && d.Status.Task == "" {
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
		if why, err := r.builtImage(ctx, d, &spec); err != nil || why != "" {
			if err != nil {
				return ctrl.Result{}, err
			}
			return r.fail(d, why)
		}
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
	// The app a change put in place is the deploy's from then on, also one
	// that fails its check and stays for diagnosis: its page links here. A
	// repair that installs it again puts a new one in place.
	if cr.Status.AppliedAt != nil && d.Status.AppUID != cr.Status.AppUID {
		var app cellv1.App
		if err := r.Get(ctx, client.ObjectKey{Name: cr.Spec.App}, &app); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		} else if err == nil && string(app.UID) == cr.Status.AppUID {
			d.Status.AppUID = string(app.UID)
		}
	}
	switch cr.Status.Phase {
	case "", cellv1.RunPending:
		r.to(d, cellv1.DeployStartStage, "Change "+cr.Name+" waits to run: "+cmp.Or(cr.Status.Message, "it starts soon")+".")
	case cellv1.RunWaitingForApproval:
		// The person's one look (E-355): what the app gets, then Install.
		r.to(d, cellv1.DeployWaitingForApproval, "App "+cr.Spec.App+" is ready to install: look at what it gets, then install it.")
	case cellv1.RunRunning:
		if cr.Status.AppliedAt == nil {
			r.to(d, cellv1.DeployStartStage, "Change "+cr.Name+" "+does(cr)+" the app.")
		} else {
			r.to(d, cellv1.DeployCheck, "The app starts; the platform checks that it answers.")
		}
	case cellv1.RunSucceeded:
		return r.ready(ctx, d, cr)
	case cellv1.RunRejected:
		return r.fail(d, "An admin rejected change "+cr.Name+": "+cr.Status.Message+".")
	case cellv1.RunFailed, cellv1.RunRolledBack:
		failure := fmt.Sprintf("Change %s ended %s: %s.", cr.Name, cr.Status.Phase, cr.Status.Message)
		// One that failed before it touched the app (the app moved on, a
		// backup failed) is nothing a new manifest fixes.
		if cr.Status.Phase == cellv1.RunFailed && cr.Status.PreviousSpec == nil && cr.Status.AppliedAt == nil {
			return r.fail(d, failure+" Run the deploy again.")
		}
		if d.Status.Revision >= cellv1.MaxDeployRevisions {
			return r.fail(d, failure+" That was the last of five manifests.")
		}
		if d.Status.Task == "" {
			// The packer's model reads it: its secrets stay back (E-103), and
			// setDeployManifest puts them back from this manifest.
			manifest := ""
			if d.Status.Manifest != nil {
				manifest = string(cell.WithholdJSON(d.Status.Manifest.Raw))
			}
			brief := fmt.Sprintf("Deploy %s: the platform installed app %s (%s) from what it found, and it does not run. %s Find out why from the app's state and logs (and the source's files with listDeployFiles, if it has any), then write a manifest that runs with setDeployManifest, or answer why it cannot run.\n\nThe manifest it installed:\n",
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
// through its service (E-186); the change's health check takes any answer
// below 400, as for running apps.
func (r *DeployReconciler) ready(ctx context.Context, d *cellv1.Deploy, cr *cellv1.ChangeRequest) (ctrl.Result, error) {
	var app cellv1.App
	if err := r.Get(ctx, client.ObjectKey{Name: cr.Spec.App}, &app); err != nil {
		if apierrors.IsNotFound(err) {
			return r.fail(d, "App "+cr.Spec.App+" is gone.")
		}
		return ctrl.Result{}, err
	}
	if cr.Status.AppUID != "" && string(app.UID) != cr.Status.AppUID {
		return r.fail(d, "App "+app.Name+" was removed and installed anew while the platform checked it.")
	}
	if path, err := r.probe(ctx, &app); err != nil {
		if cr.Status.FinishedAt != nil && r.now().Sub(cr.Status.FinishedAt.Time) > answerPatience {
			return r.fail(d, "App "+app.Name+" runs, but "+path+" does not answer 2xx: "+err.Error()+". The app stays installed for diagnosis; remove it or set its health path.")
		}
		r.to(d, cellv1.DeployCheck, "The app runs; the platform waits for "+path+" to answer 2xx ("+err.Error()+").")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	d.Status.AppUID, d.Status.URL = string(app.UID), app.Status.URL
	// Its page changes what the app reads now, also a credential an earlier
	// manifest added and the update kept (E-199); the app runs, so each is set.
	d.Status.Credentials = asked(app.Spec.Needs.Credentials, true)
	r.to(d, cellv1.DeployReady, "App "+app.Name+" runs.")
	return ctrl.Result{}, nil
}

// probe asks app's health path through its service for 2xx; the path it
// asked.
func (r *DeployReconciler) probe(ctx context.Context, app *cellv1.App) (string, error) {
	host := strings.TrimPrefix(app.Status.URL, "https://")
	path := cmp.Or(app.Spec.Health.Path, "/")
	svc := app.Name
	var err error
	if app.Spec.Access.Service != "" {
		data := map[string]any{
			"app":    map[string]any{"name": app.Name, "version": app.Spec.Version, "digest": versionDigest(app), "namespace": Namespace(app.Name)},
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
	return path, err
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
		// An image the packer added nothing to installs as the rules
		// found it (E-355).
		if !news && cr == nil && d.Spec.Input.Kind == "image" && d.Spec.Revision == 0 {
			if d.Spec.Start.Port == 0 && d.Status.Detected.Port == 0 {
				return r.fail(d, "Nobody found the port image "+d.Status.Image+" listens on. Deploy it again and give the port: its documentation names it, often 80, 3000 or 8080.")
			}
			return r.recordFound(ctx, d)
		}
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
			// The app it installed stays the deploy's, while it is that one.
			var app cellv1.App
			if err := r.Get(ctx, client.ObjectKey{Name: cr.Spec.App}, &app); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			} else if err == nil && cr.Status.AppUID != "" && string(app.UID) == cr.Status.AppUID {
				d.Status.AppUID = cr.Status.AppUID
			}
			r.to(d, cellv1.DeployCancelled, "Cancelled after change "+cr.Name+" installed app "+cr.Spec.App+": it stays installed; remove it if it is not wanted.")
			return ctrl.Result{}, nil
		}
	}
	for _, cr := range changes {
		if cr.Spec.Action == actionUpdate && cr.Status.Phase == cellv1.RunSucceeded {
			r.to(d, cellv1.DeployCancelled, "Cancelled after change "+cr.Name+" updated app "+cr.Spec.App+": the new version stays.")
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
	by := cmp.Or(d.Spec.CancelledBy, "the operator")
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
	}
	if err := json.Unmarshal(js, &doc); err != nil {
		return nil, "", err
	}
	if js, err = cell.AppSpecJSON(js); err != nil {
		return nil, "", err
	}
	var spec cellv1.AppSpec
	dec := json.NewDecoder(bytes.NewReader(js))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return nil, "", err
	}
	spec.Owner = ""
	return &spec, cmp.Or(doc.Metadata.Name, spec.Title), nil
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
	return services, cmp.Or(doc.Name, services[0]), nil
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
	img := s.Source.Image.Repository + ":" + cmp.Or(s.Source.Image.Tag, s.Version)
	if dg := s.Digests[s.Version]; dg != "" {
		img += "@" + string(dg)
	}
	return img
}

// udpPorts puts the UDP ports an image declares into the plan as ports of
// the cell's address (E-214) and says which ones it leaves out.
func udpPorts(spec *cellv1.AppSpec, ports []int32) string {
	// An app holds at most 16 ports; more is a range, which the cell does
	// not open yet.
	if len(ports) > 16 {
		return fmt.Sprintf(" It declares %d UDP ports, a range: open the ones it needs on the app's page.", len(ports))
	}
	note := ""
	for _, n := range ports {
		if n == cell.TurnPort {
			// A TURN server of its own: the cell's shared one serves calls
			// in its place (E-252).
			spec.Needs.Turn = true
			note += fmt.Sprintf(" It listens on UDP %d, TURN for calls: it gets the cell's TURN server instead (needs.turn); point it there with {{ .turn.iceServers }} and the secret {{ .turn.secretName }}.", n)
			continue
		}
		if cellv1.CellPort("UDP", n) {
			note += fmt.Sprintf(" It listens on UDP %d, which the cell keeps for itself: open it on another port on the app's page.", n)
			continue
		}
		spec.Access.Ports = append(spec.Access.Ports, cellv1.Port{Name: fmt.Sprintf("udp-%d", n), Port: n, Protocol: "UDP", Description: "UDP port the image declares"})
	}
	return note
}

// portsNote names the ports a change opens or moves, as the approval
// rules see them, so whoever approves sees the exposure without reading
// the manifest.
func portsNote(app string, before, after cellv1.Access) string {
	var list []string
	for _, p := range after.Ports {
		if !cellv1.OpensPorts(app, before, cellv1.Access{Ports: []cellv1.Port{p}, Service: after.Service}) {
			continue
		}
		to := portKey(p)
		if p.Target() != p.Port {
			to += fmt.Sprintf(" to port %d", p.Target())
		}
		if svc := cmp.Or(p.Service, after.Service); svc != "" {
			if name, err := cellv1.ServiceName(svc, app); err == nil {
				svc = name
			}
			to += " of " + svc
		}
		list = append(list, to)
	}
	for _, h := range after.Hosts {
		if cellv1.OpensPorts(app, before, cellv1.Access{Hosts: []cellv1.Host{h}, Service: after.Service, Port: after.Port}) {
			list = append(list, "host "+h.Subdomain)
		}
	}
	if len(list) == 0 {
		return ""
	}
	return " Opens " + strings.Join(list, ", ") + " on the cell's address."
}

func portKey(p cellv1.Port) string {
	return fmt.Sprintf("%s %d", cmp.Or(string(p.Protocol), "TCP"), p.Port)
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 300 {
		s = strings.ToValidUTF8(s[:300], "") + "..."
	}
	return s
}
