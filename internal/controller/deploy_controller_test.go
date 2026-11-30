package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cellv1 "github.com/eigen-hq/cell-platform/api/v1alpha1"
	"github.com/eigen-hq/cell-platform/internal/oci"
)

// registry plays the image registries: reference -> *oci.Image.
var registry sync.Map

func fakeResolve(_ context.Context, ref string) (*oci.Image, error) {
	if img, ok := registry.Load(ref); ok {
		return img.(*oci.Image), nil
	}
	return nil, fmt.Errorf("%s: %w", ref, oci.ErrPermanent)
}

const testDigest = "sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func newDeploy(t *testing.T, name, image string) {
	t.Helper()
	registry.Store(image, &oci.Image{Repository: strings.SplitN(image, ":", 2)[0], Tag: "1.0", Digest: testDigest,
		Platforms: []string{"linux/amd64", "linux/arm64"}, Ports: []int32{8080}})
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cellv1.DeploySpec{
		Input:     cellv1.DeployInput{Kind: "image", URL: image},
		Requester: cellv1.Requester{Kind: "Human", Name: "ada"},
	}}
	if err := k8s.Create(context.Background(), d); err != nil {
		t.Fatal(err)
	}
}

func stage(t *testing.T, name, want string) *cellv1.Deploy {
	t.Helper()
	var d cellv1.Deploy
	eventually(t, func() error {
		if err := k8s.Get(context.Background(), client.ObjectKey{Name: name}, &d); err != nil {
			return err
		}
		if d.Status.Stage != want {
			return fmt.Errorf("stage %q (%s), want %q", d.Status.Stage, d.Status.Summary, want)
		}
		return nil
	})
	return &d
}

func startDeploy(t *testing.T, name string, start cellv1.DeployStart) {
	t.Helper()
	var d cellv1.Deploy
	if err := k8s.Get(context.Background(), client.ObjectKey{Name: name}, &d); err != nil {
		t.Fatal(err)
	}
	start.At = metav1.Now()
	d.Spec.Start = &start
	if err := k8s.Update(context.Background(), &d); err != nil {
		t.Fatal(err)
	}
}

// A person's own image: read by rules, installed as their decision,
// behind the cell login, ready at its address (E-120, E-124).
func TestDeployImagePersonal(t *testing.T) {
	ctx := context.Background()
	newDeploy(t, "dep-whoami", "ghcr.io/o/whoami:1.0")
	d := stage(t, "dep-whoami", cellv1.DeployUnderstood)
	if d.Status.Name != "whoami" || d.Status.Detected == nil || d.Status.Detected.Port != 8080 ||
		d.Status.Image != "ghcr.io/o/whoami:1.0@"+testDigest {
		t.Fatalf("understood %+v %+v %s", d.Status.Name, d.Status.Detected, d.Status.Image)
	}
	startDeploy(t, "dep-whoami", cellv1.DeployStart{By: "ada", Name: "whoami", Mode: "personal", Owner: "ada"})
	var cr cellv1.ChangeRequest
	eventually(t, func() error { return k8s.Get(ctx, client.ObjectKey{Name: "dep-whoami-r0"}, &cr) })
	if cr.Spec.Action != actionInstall || cr.Spec.Approval.By != cellv1.PolicyPersonal ||
		cr.Labels[cellv1.LabelDeploy] != "dep-whoami" || cr.Spec.Requester.Name != "ada" {
		t.Fatalf("change %+v %v", cr.Spec, cr.Labels)
	}
	outpostReady.Store(true)
	healthy.Store("whoami", true)
	kubelet(t, "app-whoami", "whoami")
	issued(t, "whoami", "whoami.cell.localhost")
	app := phase(t, "whoami", cellv1.PhaseReady)
	if app.Spec.Owner != "ada" || app.Spec.Access.Auth.Mode != "proxy" {
		t.Errorf("app %+v", app.Spec)
	}
	ident.mu.Lock()
	access := fmt.Sprint(ident.access["whoami"])
	ident.mu.Unlock()
	if access != "[user:ada]" {
		t.Errorf("personal app open to %s, want its owner alone", access)
	}
	changePhase(t, "dep-whoami-r0", cellv1.RunSucceeded)
	d = stage(t, "dep-whoami", cellv1.DeployReady)
	if d.Status.URL != "https://whoami.cell.localhost" || d.Status.App != "whoami" {
		t.Errorf("ready %s %s", d.Status.URL, d.Status.App)
	}

	// Removed, its namespace and data go with it (E-123).
	if err := k8s.Delete(ctx, app); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() error {
		var ns corev1.Namespace
		if err := k8s.Get(ctx, client.ObjectKey{Name: "app-whoami"}, &ns); err != nil {
			return err
		}
		if ns.DeletionTimestamp.IsZero() {
			return fmt.Errorf("namespace kept")
		}
		return nil
	})
}

// A personal app never moves into a namespace another app left behind.
func TestPersonalAppForeignNamespace(t *testing.T) {
	ctx := context.Background()
	if err := k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-leftover"}}); err != nil {
		t.Fatal(err)
	}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "leftover"}, Spec: cellv1.AppSpec{
		Owner: "ada", Version: "1.0", Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "example/leftover"}},
		Access: cellv1.Access{Subdomain: "leftover", Port: 8080, Auth: cellv1.Auth{Mode: "proxy"}}}}
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Name: "leftover"}, app); err != nil {
			return err
		}
		for _, c := range app.Status.Conditions {
			if strings.Contains(c.Message, "left behind") {
				return nil
			}
		}
		return fmt.Errorf("conditions %+v", app.Status.Conditions)
	})
	var ns corev1.Namespace
	if err := k8s.Get(ctx, client.ObjectKey{Name: "app-leftover"}, &ns); err != nil || ns.Annotations[cellv1.AnnotationOwner] != "" {
		t.Errorf("the namespace was taken over: %v %v", err, ns.Annotations)
	}

	// Removing the app leaves the namespace it never owned.
	if err := k8s.Delete(ctx, app); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Name: "leftover"}, app); !apierrors.IsNotFound(err) {
			return fmt.Errorf("app still there: %v", err)
		}
		return nil
	})
	if err := k8s.Get(ctx, client.ObjectKey{Name: "app-leftover"}, &ns); err != nil || !ns.DeletionTimestamp.IsZero() {
		t.Errorf("the namespace another app left was deleted: %v", err)
	}
}

// A company deploy waits for an admin; cancelled, its change goes.
func TestDeployCompanyWaitsAndCancels(t *testing.T) {
	ctx := context.Background()
	newDeploy(t, "dep-board", "ghcr.io/o/board:1.0")
	stage(t, "dep-board", cellv1.DeployUnderstood)
	startDeploy(t, "dep-board", cellv1.DeployStart{By: "ada", Name: "board2", Mode: "company"})
	stage(t, "dep-board", cellv1.DeployWaitingForApproval)
	var cr cellv1.ChangeRequest
	if err := k8s.Get(ctx, client.ObjectKey{Name: "dep-board-r0"}, &cr); err != nil {
		t.Fatal(err)
	}
	if cr.Spec.Approval.Decision != "" || !cr.Spec.Approval.Required {
		t.Fatalf("company change decided: %+v", cr.Spec.Approval)
	}
	var d cellv1.Deploy
	if err := k8s.Get(ctx, client.ObjectKey{Name: "dep-board"}, &d); err != nil {
		t.Fatal(err)
	}
	d.Spec.Cancelled = true
	if err := k8s.Update(ctx, &d); err != nil {
		t.Fatal(err)
	}
	stage(t, "dep-board", cellv1.DeployCancelled)
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Name: "dep-board-r0"}, &cr); !apierrors.IsNotFound(err) {
			return fmt.Errorf("change still there: %v", err)
		}
		return nil
	})
}

// An image no registry knows fails with the registry's answer.
func TestDeployUnknownImage(t *testing.T) {
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-nowhere"}, Spec: cellv1.DeploySpec{
		Input:     cellv1.DeployInput{Kind: "image", URL: "ghcr.io/o/nowhere:1"},
		Requester: cellv1.Requester{Kind: "Human", Name: "ada"},
	}}
	if err := k8s.Create(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	stage(t, "dep-nowhere", cellv1.DeployFailed)
}

func TestDeployHelpers(t *testing.T) {
	for in, want := range map[string]string{
		"My Cool App!": "my-cool-app", "cell-tools": "app-tools", "": "app", "123abc": "abc",
		strings.Repeat("a", 45): strings.Repeat("a", 40),
	} {
		if got := appNameFrom(in); got != want {
			t.Errorf("appNameFrom(%q) = %q, want %q", in, got, want)
		}
	}
	spec, name, err := parseManifest("metadata:\n  name: notes\nspec:\n  owner: eve\n  version: '2'\n  title: Notes\n")
	if err != nil || name != "notes" || spec.Owner != "" || spec.Version != "2" {
		t.Errorf("parseManifest: %v %q %+v", err, name, spec)
	}
	if _, _, err := parseManifest("version: '2'\nport: 80\n"); err == nil {
		t.Error("parseManifest took an unknown field")
	}
	services, project, err := composeServices("services:\n  web: {}\n  db: {}\n")
	if err != nil || project != "db" || strings.Join(services, ",") != "db,web" {
		t.Errorf("composeServices: %v %q %v", err, project, services)
	}
	if _, _, err := composeServices("name: x\n"); err == nil {
		t.Error("composeServices took a file without services")
	}
}

// Decisions by policy run only on a personal app, for its owner; an
// install's own app, which it holds while it runs, is no other app.
func TestByPolicy(t *testing.T) {
	now := time.Now()
	personal := func(action, by, requester string) *cellv1.ChangeRequest {
		cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "c"}, Spec: cellv1.ChangeRequestSpec{
			App: "notes", Action: action, Requester: cellv1.Requester{Kind: "Human", Name: requester},
			Approval: cellv1.Approval{Required: true, Decision: "Approved", By: by, At: ptr(metav1.NewTime(now)), AppUID: "u1"}}}
		if action == actionInstall {
			cr.Spec.Patch = rawJSON(t, cellv1.AppSpec{Owner: "ada"})
		}
		return cr
	}
	app := func(owner, lock string) *cellv1.App {
		return &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes", UID: "u1", Annotations: map[string]string{lockKey: lock}},
			Spec: cellv1.AppSpec{Owner: owner}}
	}
	stale := personal(actionRemove, cellv1.PolicyExpiry, "ada")
	stale.Spec.Approval.At = ptr(metav1.NewTime(now.Add(-time.Hour)))
	again := app("ada", "")
	again.UID = "u2"
	for _, c := range []struct {
		name string
		cr   *cellv1.ChangeRequest
		gone bool
		app  *cellv1.App
		deny string
	}{
		{"an admin's decision", personal("update", "bob", "ada"), false, app("ada", ""), ""},
		{"the owner's update", personal("update", cellv1.PolicyPersonal, "ada"), false, app("ada", ""), ""},
		{"another person's update", personal("update", cellv1.PolicyPersonal, "eve"), false, app("ada", ""), "belongs to ada"},
		{"a company app", personal("update", cellv1.PolicyPersonal, "ada"), false, app("", ""), "not personal"},
		{"the owner's install", personal(actionInstall, cellv1.PolicyPersonal, "ada"), true, nil, ""},
		{"the install holding its app", personal(actionInstall, cellv1.PolicyPersonal, "ada"), false, app("ada", "ChangeRequest/c"), ""},
		{"an install over another app", personal(actionInstall, cellv1.PolicyPersonal, "ada"), false, app("ada", ""), "exists already"},
		{"expiry removes", personal(actionRemove, cellv1.PolicyExpiry, "ada"), false, app("ada", ""), ""},
		{"expiry updates", personal("update", cellv1.PolicyExpiry, "ada"), false, app("ada", ""), "only removes"},
		{"expiry of a replaced app", personal(actionRemove, cellv1.PolicyExpiry, "ada"), false, again, "installed again"},
		{"expiry that waited", stale, false, app("ada", ""), "too long ago"},
	} {
		if got := byPolicy(c.cr, c.gone, c.app, now); c.deny == "" && got != "" || c.deny != "" && !strings.Contains(got, c.deny) {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}

// A later manifest never installs an image by tag alone (E-128): a
// registry that does not answer is asked again, one that refuses the
// image fails the deploy, and no change is recorded meanwhile.
func TestDeployFollowPinsImage(t *testing.T) {
	ctx := context.Background()
	manifest := `{"version":"2.0","source":{"image":{"repository":"ghcr.io/o/gone"}},"access":{"subdomain":"gone","port":8080}}`
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-gone"}, Spec: cellv1.DeploySpec{
		Revision: 1, Manifest: &apiextensionsv1.JSON{Raw: []byte(manifest)},
		Start: &cellv1.DeployStart{By: "ada", Name: "gone", Mode: "personal"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployWaitingForYou}}
	c := fakeClient(k8s.Scheme(), d)
	resolveErr := errors.New("registry unreachable")
	r := &DeployReconciler{Client: c, Reader: c, Now: time.Now,
		Resolve: func(context.Context, string) (*oci.Image, error) { return nil, resolveErr }}
	if res, err := r.follow(ctx, d); err != nil || res.RequeueAfter != 20*time.Second || d.Status.Stage != cellv1.DeployWaitingForYou {
		t.Errorf("no answer: %v %v %s", res, err, d.Status.Stage)
	}
	resolveErr = fmt.Errorf("ghcr.io/o/gone:2.0: %w", oci.ErrPermanent)
	if _, err := r.follow(ctx, d); err != nil || d.Status.Stage != cellv1.DeployFailed {
		t.Errorf("refused: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	var l cellv1.ChangeRequestList
	if err := c.List(ctx, &l); err != nil || len(l.Items) != 0 {
		t.Errorf("changes %v %d", err, len(l.Items))
	}
}

// A manifest's further containers run pinned images too, and a tag's
// placeholders are filled before the registry is asked (E-128).
func TestDeployDigestPinsEveryImage(t *testing.T) {
	asked := map[string]bool{}
	r := &DeployReconciler{Resolve: func(_ context.Context, ref string) (*oci.Image, error) {
		asked[ref] = true
		return &oci.Image{Digest: testDigest}, nil
	}}
	s := cellv1.AppSpec{Version: "2.0", Source: cellv1.Source{Image: &cellv1.ImageSource{
		Repository: "ghcr.io/o/app", Tag: "v{{ .app.version }}",
		Containers: []cellv1.Container{
			{Name: "worker"},
			{Name: "cron", Tag: "{{ .app.version }}-cron"},
			{Name: "cache", Repository: "docker.io/library/redis", Tag: "8"},
			{Name: "fixed", Repository: "docker.io/library/nginx", Tag: "1@" + testDigest},
			{Name: "sneaky", Repository: "docker.io/library/valkey", Tag: "8{{/* @ */}}"},
		}}}}
	if err := r.digest(context.Background(), "app", &s); err != nil {
		t.Fatal(err)
	}
	cs := s.Source.Image.Containers
	if s.Digests["2.0"] != testDigest || cs[0].Tag != "" || cs[1].Tag != "2.0-cron@"+testDigest ||
		cs[2].Tag != "8@"+testDigest || cs[3].Tag != "1@"+testDigest || cs[4].Tag != "8@"+testDigest {
		t.Errorf("pinned %v %+v", s.Digests, cs)
	}
	for _, ref := range []string{"ghcr.io/o/app:v2.0", "ghcr.io/o/app:2.0-cron", "docker.io/library/redis:8", "docker.io/library/valkey:8"} {
		if !asked[ref] {
			t.Errorf("not asked for %s: %v", ref, asked)
		}
	}
	bad := cellv1.AppSpec{Version: "1", Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "ghcr.io/o/app", Tag: "{{ .cell.domain }}"}}}
	if err := r.digest(context.Background(), "app", &bad); !errors.Is(err, oci.ErrPermanent) {
		t.Errorf("an unknown placeholder: %v", err)
	}
	// A tag that pins the app's image names it by one digest.
	asked = map[string]bool{}
	tagged := cellv1.AppSpec{Version: "1.0", Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "ghcr.io/o/app", Tag: "1.0@" + testDigest}}}
	if err := r.digest(context.Background(), "app", &tagged); err != nil || len(asked) != 0 ||
		imageOf(&tagged) != "ghcr.io/o/app:1.0@"+testDigest {
		t.Errorf("a pinned tag: %v %s, asked %v", err, imageOf(&tagged), asked)
	}
	tagged.Source.Image.Tag = "1.0@sha256:" + strings.Repeat("b", 64)
	if err := r.digest(context.Background(), "app", &tagged); !errors.Is(err, oci.ErrPermanent) {
		t.Errorf("a tag and digests naming two images: %v", err)
	}
}

// A change just recorded may be missing from the cache: the deploy reads
// it past the cache instead of failing while its install goes on.
func TestDeployFollowsAChangeTheCacheMisses(t *testing.T) {
	ctx := context.Background()
	cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-new-r0", Labels: map[string]string{cellv1.LabelDeploy: "dep-new"}},
		Spec: cellv1.ChangeRequestSpec{App: "memo", Action: actionInstall}, Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunPending}}
	reader := fakeClient(k8s.Scheme(), cr)
	cl := interceptor.NewClient(reader.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
		if _, ok := o.(*cellv1.ChangeRequest); ok {
			return apierrors.NewNotFound(cellv1.GroupVersion.WithResource("changerequests").GroupResource(), key.Name)
		}
		return c.Get(ctx, key, o, opts...)
	}})
	r := &DeployReconciler{Client: cl, Reader: reader, Now: time.Now}
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-new"},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployStartStage, Change: "dep-new-r0"}}
	if _, err := r.follow(ctx, d); err != nil || d.Status.Stage != cellv1.DeployStartStage {
		t.Errorf("follow: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
}

// A person's later manifest needs no packer's task: the change is theirs,
// decided by the policy only for the deploy's owner (E-124).
func TestDeployHumanManifest(t *testing.T) {
	ctx := context.Background()
	manifest := `{"version":"2.0","source":{"image":{"repository":"ghcr.io/o/memo"}},"access":{"subdomain":"memo","port":8080}}`
	for _, c := range []struct{ by, decision string }{{"ada", "Approved"}, {"root", ""}} {
		d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-" + c.by}, Spec: cellv1.DeploySpec{
			Revision: 1, Manifest: &apiextensionsv1.JSON{Raw: []byte(manifest)},
			ManifestBy: &cellv1.Requester{Kind: "Human", Name: c.by},
			Start:      &cellv1.DeployStart{By: "ada", Name: "memo-" + c.by, Mode: "personal"}},
			Status: cellv1.DeployStatus{Stage: cellv1.DeployWaitingForYou}}
		cl := fakeClient(k8s.Scheme(), d)
		r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now,
			Resolve: func(context.Context, string) (*oci.Image, error) { return &oci.Image{Digest: testDigest}, nil }}
		if _, err := r.follow(ctx, d); err != nil || d.Status.Stage == cellv1.DeployFailed {
			t.Fatalf("%s: %v %s", c.by, err, d.Status.Summary)
		}
		var cr cellv1.ChangeRequest
		if err := cl.Get(ctx, client.ObjectKey{Name: d.Status.Change}, &cr); err != nil {
			t.Fatal(err)
		}
		if cr.Spec.Requester.Name != c.by || cr.Spec.Task != "" || cr.Spec.Approval.Decision != c.decision {
			t.Errorf("%s: %+v %+v", c.by, cr.Spec.Requester, cr.Spec.Approval)
		}
	}
}

// Removing a personal app with its data never deletes a namespace another
// app left, even one marked as retained data (E-123).
func TestPersonalRemovalKeepsForeignData(t *testing.T) {
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-gone", Labels: map[string]string{cellv1.LabelRetained: "true"}}}
	cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "expire-gone"},
		Spec:   cellv1.ChangeRequestSpec{App: "gone", Action: actionRemove, DeleteData: true},
		Status: cellv1.ChangeRequestStatus{PreviousSpec: rawJSON(t, cellv1.AppSpec{Owner: "ada"})}}
	c := fakeClient(k8s.Scheme(), ns)
	r := &ChangeReconciler{Client: c}
	var phase cellv1.RunPhase
	set := func(p cellv1.RunPhase, _ string, _ time.Duration) (ctrl.Result, error) {
		phase = p
		return ctrl.Result{}, nil
	}
	end := func(p cellv1.RunPhase, _ string) (ctrl.Result, error) { phase = p; return ctrl.Result{}, nil }
	if _, err := r.deleteData(ctx, cr, set, end); err != nil || phase != cellv1.RunSucceeded {
		t.Errorf("personal removal: %v %s", err, phase)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "app-gone"}, ns); err != nil {
		t.Errorf("the namespace another app left went: %v", err)
	}
	cr.Status.PreviousSpec = rawJSON(t, cellv1.AppSpec{})
	if _, err := r.deleteData(ctx, cr, set, end); err != nil || phase != cellv1.RunRunning {
		t.Errorf("company removal: %v %s", err, phase)
	}
}

// Sharing a personal app copies it as tested: an image it runs by tag
// could have moved since, so the deploy fails instead (E-127).
func TestDeployShareNeedsPinnedImages(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		digests map[string]cellv1.Digest
		tag     string
		stage   string
	}{
		{"version by tag", nil, "", cellv1.DeployFailed},
		{"container by tag", map[string]cellv1.Digest{"1.0": testDigest}, "8", cellv1.DeployFailed},
		{"pinned", map[string]cellv1.Digest{"1.0": testDigest}, "8@" + testDigest, cellv1.DeployUnderstood},
	} {
		app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes-ada"}, Spec: cellv1.AppSpec{
			Owner: "ada", Version: "1.0", Digests: c.digests, Access: cellv1.Access{Port: 80},
			Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "ghcr.io/o/notes",
				Containers: []cellv1.Container{{Name: "cache", Repository: "docker.io/library/redis", Tag: c.tag}}}}}}
		d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-share"},
			Spec: cellv1.DeploySpec{Input: cellv1.DeployInput{Kind: "app", App: "notes-ada"}}}
		cl := fakeClient(k8s.Scheme(), app)
		r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now,
			Resolve: func(context.Context, string) (*oci.Image, error) { return nil, errors.New("asked the registry") }}
		if _, err := r.read(ctx, d); err != nil || d.Status.Stage != c.stage {
			t.Errorf("%s: %v %s %s", c.name, err, d.Status.Stage, d.Status.Summary)
		}
	}
}

// A cancelled deploy counts as cancelled only once its packer stopped: a
// failed stop is tried again (E-121). A packer task and a waiting change
// made before a failed status write, the change not yet in the cache, are
// found and stopped or taken back too.
func TestDeployCancelStopsPacker(t *testing.T) {
	ctx := context.Background()
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-pack"},
		Spec:   cellv1.DeploySpec{Cancelled: true, CancelledBy: "ada"},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployBuild}}
	task := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "dep-pack-package", Labels: map[string]string{cellv1.LabelDeploy: "dep-pack"}},
		Status: cellv1.TaskStatus{Phase: cellv1.RunRunning}}
	waiting := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-pack-r1", Labels: map[string]string{cellv1.LabelDeploy: "dep-pack"}},
		Spec: cellv1.ChangeRequestSpec{App: "pack", Action: actionInstall}}
	broken := true
	reader := fake.NewClientBuilder().WithScheme(k8s.Scheme()).WithObjects(d.DeepCopy(), task, waiting).
		WithStatusSubresource(&cellv1.Task{}, &cellv1.Deploy{}, &cellv1.ChangeRequest{}).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object, opts ...client.SubResourceUpdateOption) error {
			if _, ok := o.(*cellv1.Task); ok && broken {
				return errors.New("the API server is away")
			}
			return c.SubResource(sub).Update(ctx, o, opts...)
		}}).Build()
	// The cache does not show the change yet.
	cl := interceptor.NewClient(reader, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*cellv1.ChangeRequestList); ok {
			return nil
		}
		return c.List(ctx, list, opts...)
	}})
	r := &DeployReconciler{Client: cl, Reader: reader, Now: time.Now}
	if _, err := r.step(ctx, d); err == nil || d.Status.Stage == cellv1.DeployCancelled {
		t.Fatalf("cancelled while the packer runs: %v %s", err, d.Status.Stage)
	}
	broken = false
	if _, err := r.step(ctx, d); err != nil || d.Status.Stage != cellv1.DeployCancelled {
		t.Fatalf("cancel: %v %s", err, d.Status.Stage)
	}
	if err := cl.Get(ctx, client.ObjectKey{Name: task.Name}, task); err != nil {
		t.Fatal(err)
	}
	if task.Status.Phase != cellv1.RunFailed || task.Status.Stopped == nil || task.Status.Stopped.By != "ada" {
		t.Errorf("packer of a cancelled deploy: %+v", task.Status)
	}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(waiting), waiting); !apierrors.IsNotFound(err) {
		t.Errorf("the waiting change of a cancelled deploy stays: %v", err)
	}
}

// An expiry that resumes after an outage removes nothing: the owner may
// have opened the app meanwhile (E-126).
func TestExpiryRecheckedBeforeRemoval(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		decided time.Duration
		stays   bool
	}{{"resumed late", time.Hour, true}, {"right after", time.Second, false}} {
		now := time.Now()
		app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "memo", UID: "u1"}, Spec: cellv1.AppSpec{Owner: "ada"}}
		cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "expire-memo"},
			Spec: cellv1.ChangeRequestSpec{App: "memo", Action: actionRemove, DeleteData: true,
				Approval: cellv1.Approval{Required: true, Decision: "Approved", By: cellv1.PolicyExpiry, AppUID: "u1",
					At: ptr(metav1.NewTime(now.Add(-c.decided)))}},
			Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRunning, AppliedAt: ptr(metav1.NewTime(now))}}
		cl := fakeClient(k8s.Scheme(), app)
		r := &ChangeReconciler{Client: cl, Now: func() time.Time { return now }}
		var phase cellv1.RunPhase
		set := func(p cellv1.RunPhase, _ string, _ time.Duration) (ctrl.Result, error) {
			phase = p
			return ctrl.Result{}, nil
		}
		end := func(p cellv1.RunPhase, _ string) (ctrl.Result, error) { phase = p; return ctrl.Result{}, nil }
		if _, err := r.removeApp(ctx, cr, app, set, end); err != nil {
			t.Fatal(err)
		}
		err := cl.Get(ctx, client.ObjectKey{Name: "memo"}, &cellv1.App{})
		if stays := err == nil; stays != c.stays || c.stays && phase != cellv1.RunFailed {
			t.Errorf("%s: stays %v (%v), phase %s", c.name, stays, err, phase)
		}
	}
}

// A change recorded before the deploy's status write failed is found
// again by its name, before the app it may have created; one another
// deploy recorded under that name is not taken.
func TestDeployRecordFindsItsChange(t *testing.T) {
	ctx := context.Background()
	spec := plainSpec("memo")
	for _, c := range []struct{ owner, stage string }{{"deploy-x", cellv1.DeployStartStage}, {"deploy-y", cellv1.DeployFailed}} {
		d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "deploy-x"}, Spec: cellv1.DeploySpec{
			Input: cellv1.DeployInput{Kind: "image", URL: "example/memo:1.0"},
			Start: &cellv1.DeployStart{By: "ada", Name: "memo", Mode: "personal", Owner: "ada"}}}
		have := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "deploy-x-r0", Labels: map[string]string{cellv1.LabelDeploy: c.owner}},
			Spec:   cellv1.ChangeRequestSpec{App: "memo", Action: actionInstall, Patch: rawJSON(t, spec)},
			Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRunning}}
		app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "memo", Annotations: map[string]string{lockKey: "ChangeRequest/deploy-x-r0"}}, Spec: spec}
		cl := fakeClient(k8s.Scheme(), have, app)
		r := &DeployReconciler{Client: cl, Reader: cl}
		if _, err := r.record(ctx, d, 0, rawJSON(t, spec).Raw); err != nil {
			t.Fatal(err)
		}
		if d.Status.Stage != c.stage || c.stage == cellv1.DeployStartStage && d.Status.Change != "deploy-x-r0" {
			t.Errorf("change of %s: %s %q (%s)", c.owner, d.Status.Stage, d.Status.Summary, d.Status.Change)
		}
	}
}

// answers follows an app's redirects on its own host, takes a redirect to
// another host as an answer, and takes nothing else but 2xx.
func TestAnswers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "app.example" {
			http.Error(w, "host "+r.Host, http.StatusMisdirectedRequest)
			return
		}
		switch r.URL.Path {
		case "/":
			http.Redirect(w, r, "https://app.example/login", http.StatusFound)
		case "/login":
			w.WriteHeader(http.StatusOK)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/sso":
			http.Redirect(w, r, "https://auth.example/x", http.StatusFound)
		case "/bare":
			w.WriteHeader(http.StatusFound)
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	for path, ok := range map[string]bool{"/": true, "/loop": false, "/sso": true, "/err": false, "/bare": false} {
		if err := answers(context.Background(), srv.URL+path, "app.example"); (err == nil) != ok {
			t.Errorf("%s: %v, want an answer: %v", path, err, ok)
		}
	}
}

// A new deploy is ready only once its health path answers 2xx through its
// service; one that does not within the patience fails, its app stays.
func TestDeployReadyWaitsFor2xx(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "memo"}, Spec: plainSpec("memo"),
		Status: cellv1.AppStatus{URL: "https://memo.cell.example"}}
	cl := fakeClient(k8s.Scheme(), app)
	var asked string
	var reply error
	r := &DeployReconciler{Client: cl, Reader: cl, Now: func() time.Time { return now },
		Answer: func(_ context.Context, url, host string) error { asked = url + " as " + host; return reply }}
	for _, c := range []struct {
		name  string
		ago   time.Duration
		reply error
		stage string
	}{
		{"just installed", 0, errors.New("HTTP 404"), cellv1.DeployCheck},
		{"past the patience", 4 * time.Minute, errors.New("HTTP 404"), cellv1.DeployFailed},
		{"answers", 4 * time.Minute, nil, cellv1.DeployReady},
	} {
		reply = c.reply
		d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "deploy-x"}}
		cr := &cellv1.ChangeRequest{Spec: cellv1.ChangeRequestSpec{App: "memo"},
			Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, FinishedAt: ptr(metav1.NewTime(now.Add(-c.ago)))}}
		if _, err := r.ready(ctx, d, cr); err != nil {
			t.Fatal(err)
		}
		if d.Status.Stage != c.stage || (c.stage == cellv1.DeployReady) != (d.Status.URL == app.Status.URL) {
			t.Errorf("%s: %s %q url %q", c.name, d.Status.Stage, d.Status.Summary, d.Status.URL)
		}
	}
	if want := "http://memo.app-memo.svc.cluster.local:80/ as memo.cell.example"; asked != want {
		t.Errorf("asked %q, want %q", asked, want)
	}
}

// An image name holding the app's name is pinned again under the name the
// deploy starts with; a shared app's cannot be, so its share fails (E-127,
// E-128).
func TestDeployStartPinsUnderItsName(t *testing.T) {
	ctx := context.Background()
	other := "sha256:" + strings.Repeat("b", 64)
	digests := map[string]string{"ghcr.io/o/foo:1.0": testDigest, "ghcr.io/o/bar:1.0": other}
	cl := fakeClient(k8s.Scheme())
	r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now,
		Resolve: func(_ context.Context, ref string) (*oci.Image, error) {
			if dg, ok := digests[ref]; ok {
				return &oci.Image{Digest: dg}, nil
			}
			return nil, fmt.Errorf("%s: %w", ref, oci.ErrPermanent)
		}}
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-foo"}, Spec: cellv1.DeploySpec{Input: cellv1.DeployInput{Kind: "manifest",
		Text: `{"metadata":{"name":"foo"},"spec":{"version":"1.0","source":{"image":{"repository":"ghcr.io/o/{{ .app.name }}"}},"access":{"port":8080}}}`}}}
	if _, err := r.read(ctx, d); err != nil || d.Status.Stage != cellv1.DeployUnderstood {
		t.Fatalf("read: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	d.Spec.Start = &cellv1.DeployStart{By: "ada", Name: "bar", Mode: "personal", Owner: "ada"}
	if _, err := r.start(ctx, d); err != nil || d.Status.Stage == cellv1.DeployFailed {
		t.Fatalf("start: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	var cr cellv1.ChangeRequest
	if err := cl.Get(ctx, client.ObjectKey{Name: "dep-foo-r0"}, &cr); err != nil {
		t.Fatal(err)
	}
	var spec cellv1.AppSpec
	if err := json.Unmarshal(cr.Spec.Patch.Raw, &spec); err != nil || spec.Digests["1.0"] != cellv1.Digest(other) {
		t.Errorf("bar installs %v (%v), want %s", spec.Digests, err, other)
	}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes-ada"}, Spec: cellv1.AppSpec{
		Owner: "ada", Version: "1.0", Digests: map[string]cellv1.Digest{"1.0": testDigest}, Access: cellv1.Access{Port: 80},
		Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "ghcr.io/o/{{ .app.name }}"}}}}
	if err := cl.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	share := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-share"},
		Spec: cellv1.DeploySpec{Input: cellv1.DeployInput{Kind: "app", App: "notes-ada"}}}
	if _, err := r.read(ctx, share); err != nil || share.Status.Stage != cellv1.DeployUnderstood {
		t.Fatalf("read the share: %v %s %s", err, share.Status.Stage, share.Status.Summary)
	}
	share.Spec.Start = &cellv1.DeployStart{By: "root", Name: "notes", Mode: "company"}
	if _, err := r.start(ctx, share); err != nil || share.Status.Stage != cellv1.DeployFailed {
		t.Errorf("share under another name: %v %s %s", err, share.Status.Stage, share.Status.Summary)
	}
}
