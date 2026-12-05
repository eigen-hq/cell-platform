package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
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

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/oci"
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
// behind the cell login, ready at its address (E-186, E-190).
func TestDeployImagePersonal(t *testing.T) {
	ctx := context.Background()
	newDeploy(t, "dep-whoami", "ghcr.io/o/whoami:1.0")
	d := stage(t, "dep-whoami", cellv1.DeployUnderstood)
	if d.Status.Name != "whoami" || d.Status.Detected == nil || d.Status.Detected.Port != 8080 ||
		d.Status.Image != "ghcr.io/o/whoami:1.0@"+testDigest {
		t.Fatalf("understood %+v %+v %s", d.Status.Name, d.Status.Detected, d.Status.Image)
	}
	startDeploy(t, "dep-whoami", cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "whoami", Mode: "personal", Owner: "ada"})
	var cr cellv1.ChangeRequest
	eventually(t, func() error { return k8s.Get(ctx, client.ObjectKey{Name: "dep-whoami-r0"}, &cr) })
	if cr.Spec.Action != actionInstall || cr.Spec.Approval.By != cellv1.PolicyPersonal ||
		cr.Labels[cellv1.LabelDeploy] != "dep-whoami" || cr.Spec.Requester.Name != "ada" {
		t.Fatalf("change %+v %v", cr.Spec, cr.Labels)
	}
	healthy.Store("whoami", true)
	kubelet(t, "app-whoami", "whoami")
	kubelet(t, "app-whoami", loginProxy)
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

	// Removed, its namespace and data go with it (E-189).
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

// The UDP ports an image declares come into the plan as ports of the
// cell's address; one the cell keeps for itself stays out, and the summary
// says so.
func TestDeployImageUDPPorts(t *testing.T) {
	ctx := context.Background()
	registry.Store("ghcr.io/o/media:1.0", &oci.Image{Repository: "ghcr.io/o/media", Tag: "1.0", Digest: testDigest,
		Platforms: []string{"linux/amd64", "linux/arm64"}, Ports: []int32{7880}, UDPPorts: []int32{3478, 7882}})
	if err := k8s.Create(ctx, &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-media"}, Spec: cellv1.DeploySpec{
		Input: cellv1.DeployInput{Kind: "image", URL: "ghcr.io/o/media:1.0"}, Requester: cellv1.Requester{Kind: "Human", Name: "ada"}}}); err != nil {
		t.Fatal(err)
	}
	if d := stage(t, "dep-media", cellv1.DeployUnderstood); !strings.Contains(d.Status.Summary, "UDP 3478, TURN for calls: it gets the cell's TURN server instead (needs.turn)") {
		t.Errorf("summary %q", d.Status.Summary)
	}
	startDeploy(t, "dep-media", cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "media", Mode: "company"})
	var cr cellv1.ChangeRequest
	eventually(t, func() error { return k8s.Get(ctx, client.ObjectKey{Name: "dep-media-r0"}, &cr) })
	if !strings.Contains(cr.Spec.Reason, "Opens UDP 7882 on the cell's address.") {
		t.Errorf("reason %q", cr.Spec.Reason)
	}
	var spec cellv1.AppSpec
	if err := json.Unmarshal(cr.Spec.Patch.Raw, &spec); err != nil {
		t.Fatal(err)
	}
	if want := []cellv1.Port{{Name: "udp-7882", Port: 7882, Protocol: "UDP", Description: "UDP port the image declares"}}; !reflect.DeepEqual(spec.Access.Ports, want) {
		t.Errorf("ports %+v, want %+v", spec.Access.Ports, want)
	}

	// Just for its owner, the app opens no port: only they reach it,
	// through the cell login.
	if err := k8s.Create(ctx, &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-media-own"}, Spec: cellv1.DeploySpec{
		Input: cellv1.DeployInput{Kind: "image", URL: "ghcr.io/o/media:1.0"}, Requester: cellv1.Requester{Kind: "Human", Name: "ada"}}}); err != nil {
		t.Fatal(err)
	}
	stage(t, "dep-media-own", cellv1.DeployUnderstood)
	startDeploy(t, "dep-media-own", cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "media-own", Mode: "personal", Owner: "ada"})
	eventually(t, func() error { return k8s.Get(ctx, client.ObjectKey{Name: "dep-media-own-r0"}, &cr) })
	spec = cellv1.AppSpec{}
	if err := json.Unmarshal(cr.Spec.Patch.Raw, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Access.Ports != nil {
		t.Errorf("a personal app opens ports %+v", spec.Access.Ports)
	}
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

	// Removing the app leaves the namespace it never owned, and its bucket.
	block := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: bucketBlock}, Data: map[string][]byte{"adminToken": []byte("t")}}
	if err := k8s.Create(ctx, block); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	if err := store.EnsureBucket(ctx, "t", "app-leftover-bbbbbb", "GKleft", strings.Repeat("s", 64), nil); err != nil {
		t.Fatal(err)
	}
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
	if store.key("app-leftover-bbbbbb") == "" {
		t.Error("the bucket of the namespace another app left went")
	}
}

// A company deploy waits for an admin; cancelled, its change goes.
func TestDeployCompanyWaitsAndCancels(t *testing.T) {
	ctx := context.Background()
	newDeploy(t, "dep-board", "ghcr.io/o/board:1.0")
	stage(t, "dep-board", cellv1.DeployUnderstood)
	startDeploy(t, "dep-board", cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "board2", Mode: "company"})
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

// A deploy that names no account it runs for ends as a cancelled one,
// before it builds or records a change (E-234).
func TestDeployWithoutAccount(t *testing.T) {
	newDeploy(t, "dep-noone", "ghcr.io/o/whoami:1.0")
	stage(t, "dep-noone", cellv1.DeployUnderstood)
	startDeploy(t, "dep-noone", cellv1.DeployStart{By: "ada", Name: "noone", Mode: "personal", Owner: "ada"})
	if d := stage(t, "dep-noone", cellv1.DeployCancelled); !strings.Contains(d.Status.Summary, "names no account") {
		t.Errorf("summary %q", d.Status.Summary)
	}
	var cr cellv1.ChangeRequest
	if err := k8s.Get(context.Background(), client.ObjectKey{Name: "dep-noone-r0"}, &cr); !apierrors.IsNotFound(err) {
		t.Errorf("a change was recorded: %v", err)
	}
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
	if _, _, err := parseManifest("spec:\n  version: '2'\naccess:\n  groups: [admins]\n"); err == nil {
		t.Error("parseManifest dropped a field outside spec")
	}
	if _, _, err := parseManifest("spec:\n  version: '2'\nstatus:\n  phase: Ready\n"); err != nil {
		t.Errorf("parseManifest refused an exported App: %v", err)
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
// A rollback restores the backup, unless the change applied itself: then
// a person decides on the data (E-205).
func TestRollbackRestore(t *testing.T) {
	cr := func(backup, by string) *cellv1.ChangeRequest {
		return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "c"},
			Spec: cellv1.ChangeRequestSpec{Approval: cellv1.Approval{By: by}}, Status: cellv1.ChangeRequestStatus{Backup: backup}}
	}
	for _, c := range []struct {
		cr   *cellv1.ChangeRequest
		want string
	}{{cr("b", "bob"), "c-rollback"}, {cr("none", "bob"), "none"}, {cr("b", cellv1.PolicyAutonomy), "none"}} {
		if got := rollbackRestore(c.cr); got != c.want {
			t.Errorf("backup %s by %s: %s", c.cr.Status.Backup, c.cr.Spec.Approval.By, got)
		}
	}
}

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
	auto := func(action, patch string) *cellv1.ChangeRequest {
		cr := personal(action, cellv1.PolicyAutonomy, "ops")
		cr.Spec.Requester.Kind = "Agent"
		if patch != "" {
			cr.Spec.Patch = &apiextensionsv1.JSON{Raw: []byte(patch)}
		}
		return cr
	}
	safeEnv := app("", "")
	safeEnv.Spec.SafeConfig.Env = []string{"A"}
	byPerson := auto(actionRestart, "")
	byPerson.Spec.Requester.Kind = "Human"
	ofDeploy := auto("update", `{"version":"2"}`)
	ofDeploy.Labels = map[string]string{cellv1.LabelDeploy: "d"}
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
		{"a run again of a replaced app", personal("update", cellv1.PolicyPersonal, "ada"), false, again, "installed again"},
		{"expiry that waited", stale, false, app("ada", ""), "too long ago"},
		{"an agent's restart", auto(actionRestart, ""), false, app("", ""), ""},
		{"an agent's new version", auto("update", `{"version":"2","source":{"image":{"tag":"2"}}}`), false, app("", ""), ""},
		{"an agent's resources", auto("update", `{"source":{"image":{"resources":{"limits":{"memory":"1Gi"}}}}}`), false, app("", ""), ""},
		{"an agent's values", auto("update", `{"source":{"helm":{"values":{"replicas":2}}}}`), false, app("", ""), "does not apply itself"},
		{"an agent's env", auto("update", `{"source":{"image":{"env":[{"name":"A","value":"1"}]}}}`), false, app("", ""), "a setting it does not name safe"},
		{"an agent's safe env", auto("update", `{"source":{"image":{"env":[{"name":"A","value":"1"}]}}}`), false, safeEnv, ""},
		{"an agent's catalog install", auto(actionInstall, `{"title":"Notes"}`), true, nil, ""},
		{"an agent's health check", auto("update", `{"health":{"path":"/login"}}`), false, app("", ""), "does not apply itself"},
		{"an agent's update with checks", func() *cellv1.ChangeRequest {
			cr := auto("update", `{"version":"2"}`)
			cr.Spec.Checks = []cellv1.Check{{Kind: "noRestarts"}}
			return cr
		}(), false, app("", ""), "does not apply itself"},
		{"an agent's new image", auto("update", `{"source":{"image":{"repository":"evil/x"}}}`), false, app("", ""), "does not apply itself"},
		{"an agent's access", auto("update", `{"access":{"groups":["all"]}}`), false, app("", ""), "does not apply itself"},
		{"an agent's dropped source", auto("update", `{"source":null}`), false, app("", ""), "does not apply itself"},
		{"an agent's removal", auto(actionRemove, ""), false, app("", ""), "does not apply itself"},
		{"a person's change by autonomy", byPerson, false, app("", ""), "does not apply itself"},
		{"a deploy's update by autonomy", ofDeploy, false, app("", ""), "does not apply itself"},
		{"an agent's update of a personal app", auto("update", `{"version":"2"}`), false, app("ada", ""), "has no backups"},
		{"an agent's restart of a personal app", auto(actionRestart, ""), false, app("ada", ""), ""},
		{"an agent's restart on latest", auto(actionRestart, ""), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Version = "latest"
			a.Spec.Source.Image = &cellv1.ImageSource{Repository: "example/notes"}
			return a
		}(), "unpinned latest"},
		{"an agent's update to latest", auto("update", `{"version":"latest"}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Version = "1.0"
			a.Spec.Source.Image = &cellv1.ImageSource{Repository: "example/notes"}
			return a
		}(), "unpinned latest"},
		{"an agent's update to latest through the tag template", auto("update", `{"version":"latest"}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Version = "1.0"
			a.Spec.Source.Image = &cellv1.ImageSource{Repository: "example/notes", Tag: "{{ .app.version }}"}
			return a
		}(), "unpinned latest"},
		{"an agent's update to latest through a trimmed tag template", auto("update", `{"version":"latest"}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Version = "1.0"
			a.Spec.Source.Image = &cellv1.ImageSource{Repository: "example/notes", Tag: "{{ .app.version -}}\n"}
			return a
		}(), "unpinned latest"},
		{"an agent's update of a chart", auto("update", `{"source":{"helm":{"version":"1.1.0"}}}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Source = cellv1.Source{Helm: &cellv1.HelmSource{Repo: "https://charts.example.org", Chart: "notes", Version: "1.0.0"}}
			return a
		}(), "unpinned latest"},
		{"an agent's update of a templated repository", auto("update", `{"version":"1.1"}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Version = "1.0"
			a.Spec.Source.Image = &cellv1.ImageSource{Repository: "example/notes", Tag: "1.0",
				Containers: []cellv1.Container{{Name: "side", Repository: "example/side-{{ .app.version }}", Tag: "1"}}}
			return a
		}(), "unpinned latest"},
		{"an agent's update of a templated tag", auto("update", `{"version":"1.1"}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Version = "1.0"
			a.Spec.Source.Image = &cellv1.ImageSource{Repository: "example/notes", Tag: "v{{ .app.version }}"}
			return a
		}(), ""},
		{"an agent's new version of an app with data", auto("update", `{"version":"2","source":{"image":{"tag":"2"}}}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Needs.Volumes = []cellv1.Volume{{Name: "data", MountPath: "/data"}}
			return a
		}(), "new version on its data"},
		{"an agent's new version of an app whose env reads it", auto("update", `{"version":"2"}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Version = "1"
			a.Spec.Source.Image = &cellv1.ImageSource{Repository: "example/notes", Tag: "{{ .app.version }}",
				Env: []corev1.EnvVar{{Name: "RELEASE", Value: "{{ .app.version }}"}}}
			return a
		}(), "reads the version"},
		{"an agent's new version of an app whose file reads it indirectly", auto("update", `{"version":"2"}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Version = "1"
			a.Spec.Source.Image = &cellv1.ImageSource{Repository: "example/notes", Tag: "{{ .app.version }}",
				Env: []corev1.EnvVar{{Name: "HOST", Value: "{{ .database.host }}"}, {Name: "RELEASE", Value: "{{ with .app }}{{ .version }}{{ end }}"}}}
			return a
		}(), "reads the version"},
		{"an agent's new version beside plain fields", auto("update", `{"version":"2"}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Version = "1"
			a.Spec.Source.Image = &cellv1.ImageSource{Repository: "example/notes", Tag: "{{ .app.version }}",
				Env: []corev1.EnvVar{{Name: "HOST", Value: "{{- .database.host -}}:{{ .app.name }}"}}}
			return a
		}(), ""},
		{"an agent's restart of a chart app", auto(actionRestart, ""), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Source = cellv1.Source{Helm: &cellv1.HelmSource{Repo: "https://charts.example.org", Chart: "notes", Version: "1.0.0"}}
			return a
		}(), "a chart"},
		{"an agent's resources of an app with data", auto("update", `{"source":{"image":{"resources":{"limits":{"memory":"1Gi"}}}}}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.Needs.Volumes = []cellv1.Volume{{Name: "data", MountPath: "/data"}}
			return a
		}(), ""},
		// A copy is there to try changes on (E-319): its removal and an
		// update of what any update may patch apply themselves, a chart's
		// and with checks too; its access waits for a person.
		{"an agent's new version of a copy with data", func() *cellv1.ChangeRequest {
			cr := auto("update", `{"version":"2"}`)
			cr.Spec.Checks = []cellv1.Check{{Kind: "noRestarts", For: 600}}
			return cr
		}(), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.CopyOf = &cellv1.CopyOf{App: "other", Backup: "b"}
			a.Spec.Needs.Volumes = []cellv1.Volume{{Name: "data", MountPath: "/data"}}
			a.Spec.Source = cellv1.Source{Helm: &cellv1.HelmSource{Repo: "https://charts.example.org", Chart: "notes", Version: "1.0.0"}}
			return a
		}(), ""},
		{"an agent's groups of a copy", auto("update", `{"access":{"groups":[]}}`), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.CopyOf = &cellv1.CopyOf{App: "other", Backup: "b"}
			a.Spec.Access.Groups = []string{"team"}
			return a
		}(), "does not apply itself"},
		{"an agent's removal of a copy", auto("remove", ""), false, func() *cellv1.App {
			a := app("", "")
			a.Spec.CopyOf = &cellv1.CopyOf{App: "other", Backup: "b"}
			return a
		}(), ""},
		{"an agent's removal of an app", auto("remove", ""), false, app("", ""), "does not apply itself"},
	} {
		if got := byPolicy(c.cr, c.gone, c.app, now); c.deny == "" && got != "" || c.deny != "" && !strings.Contains(got, c.deny) {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}

// A later manifest never installs an image by tag alone (E-194): a
// registry that does not answer is asked again, one that refuses the
// image fails the deploy, and no change is recorded meanwhile.
func TestDeployFollowPinsImage(t *testing.T) {
	ctx := context.Background()
	manifest := `{"version":"2.0","source":{"image":{"repository":"ghcr.io/o/gone"}},"access":{"subdomain":"gone","port":8080}}`
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-gone"}, Spec: cellv1.DeploySpec{
		Revision: 1, Manifest: &apiextensionsv1.JSON{Raw: []byte(manifest)},
		Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "gone", Mode: "personal"}},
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
// placeholders are filled before the registry is asked (E-194).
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
// decided by the policy only for the deploy's owner (E-190).
func TestDeployHumanManifest(t *testing.T) {
	ctx := context.Background()
	manifest := `{"version":"2.0","source":{"image":{"repository":"ghcr.io/o/memo"}},"access":{"subdomain":"memo","port":8080}}`
	for _, c := range []struct{ by, decision string }{{"ada", "Approved"}, {"root", ""}} {
		d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-" + c.by}, Spec: cellv1.DeploySpec{
			Revision: 1, Manifest: &apiextensionsv1.JSON{Raw: []byte(manifest)},
			ManifestBy: &cellv1.Requester{Kind: "Human", Name: c.by},
			Start:      &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "memo-" + c.by, Mode: "personal"}},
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

// A manifest with a host another app serves fails before an admin
// approves it, not at install (E-228).
func TestDeploySubdomainTaken(t *testing.T) {
	ctx := context.Background()
	manifest := `{"version":"2.0","source":{"image":{"repository":"ghcr.io/o/memo"}},"access":{"subdomain":"memo","port":8080,"hosts":[{"name":"call","subdomain":"call"}]}}`
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-taken"}, Spec: cellv1.DeploySpec{
		Revision: 1, Manifest: &apiextensionsv1.JSON{Raw: []byte(manifest)},
		ManifestBy: &cellv1.Requester{Kind: "Human", Name: "ada"},
		Start:      &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "memo"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployWaitingForYou}}
	chat := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "chat"}, Spec: cellv1.AppSpec{
		Access: cellv1.Access{Subdomain: "chat", Hosts: []cellv1.Host{{Name: "rtc", Subdomain: "call"}}}}}
	cl := fakeClient(k8s.Scheme(), d, chat)
	r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now,
		Resolve: func(context.Context, string) (*oci.Image, error) { return &oci.Image{Digest: testDigest}, nil }}
	if _, err := r.follow(ctx, d); err != nil || d.Status.Stage != cellv1.DeployFailed || !strings.Contains(d.Status.Summary, "call is taken by app chat") {
		t.Fatalf("%v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
}

// A manifest that asks for credentials waits for the person and records
// its change once they are entered (E-199).
func TestDeployWaitsForCredentials(t *testing.T) {
	ctx := context.Background()
	manifest := `{"version":"2.0","source":{"image":{"repository":"ghcr.io/o/mail"}},"access":{"subdomain":"mail","port":8080},` +
		`"needs":{"credentials":[{"name":"API_KEY","description":"The mail service's key."}]}}`
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-mail"}, Spec: cellv1.DeploySpec{
		Revision: 1, Manifest: &apiextensionsv1.JSON{Raw: []byte(manifest)},
		ManifestBy: &cellv1.Requester{Kind: "Human", Name: "ada"},
		Start:      &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "mail", Mode: "personal", Owner: "ada"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployWaitingForYou}}
	cl := fakeClient(k8s.Scheme(), d)
	r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now,
		Resolve: func(context.Context, string) (*oci.Image, error) { return &oci.Image{Digest: testDigest}, nil }}
	for range 2 {
		if _, err := r.step(ctx, d); err != nil || d.Status.Stage != cellv1.DeployWaitingForYou || d.Status.Change != "" ||
			!strings.Contains(d.Status.Question, "API_KEY") || len(d.Status.Credentials) != 1 || d.Status.Credentials[0].Set {
			t.Fatalf("waits: %v %s %q %+v", err, d.Status.Stage, d.Status.Question, d.Status.Credentials)
		}
	}
	store := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.CredentialsNamespace, Name: cell.CredentialStore("mail", "ada")},
		Data: map[string][]byte{"API_KEY": []byte("k")}}
	if err := cl.Create(ctx, store); err != nil {
		t.Fatal(err)
	}
	if _, err := r.step(ctx, d); err != nil || d.Status.Change == "" || d.Status.Question != "" || !d.Status.Credentials[0].Set {
		t.Fatalf("records: %v %s %s %+v", err, d.Status.Stage, d.Status.Summary, d.Status.Credentials)
	}
	// A manifest given while it waits names what it waits for: a name
	// corrected is no longer asked for.
	typo := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-post"}, Spec: cellv1.DeploySpec{
		Revision: 1, Manifest: &apiextensionsv1.JSON{Raw: []byte(manifest)}, ManifestBy: &cellv1.Requester{Kind: "Human", Name: "ada"},
		Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "post", Mode: "personal", Owner: "ada"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployWaitingForYou, Credentials: []cellv1.DeployCredential{{Name: "API_KY"}}}}
	if err := cl.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.CredentialsNamespace, Name: cell.CredentialStore("post", "ada")},
		Data: map[string][]byte{"API_KEY": []byte("k")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.step(ctx, typo); err != nil || typo.Status.Change == "" || len(typo.Status.Credentials) != 1 || typo.Status.Credentials[0].Name != "API_KEY" {
		t.Fatalf("corrected name: %v %s %s %+v", err, typo.Status.Stage, typo.Status.Summary, typo.Status.Credentials)
	}
	// A run again whose app is removed while it waits ends.
	again := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-mail-2"}, Spec: cellv1.DeploySpec{
		Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "gone", Mode: "personal", Owner: "ada", AppUID: "u-gone"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployWaitingForYou, Credentials: []cellv1.DeployCredential{{Name: "API_KEY"}}}}
	if _, err := r.step(ctx, again); err != nil || again.Status.Stage != cellv1.DeployFailed {
		t.Fatalf("removed app: %v %s %s", err, again.Status.Stage, again.Status.Summary)
	}
	// An update that ends without its change drops the new values its app
	// does not read, and keeps those it does.
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "mail", UID: "u-mail"}, Spec: cellv1.AppSpec{Owner: "ada",
		Needs: cellv1.Needs{Credentials: []cellv1.Credential{{Name: "API_KEY"}}}}}
	kept := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.CredentialsNamespace, Name: cell.CredentialStore("mail", "ada")},
		Data: map[string][]byte{"API_KEY": []byte("k"), "NEW_KEY": []byte("n")}}
	cl2 := fakeClient(k8s.Scheme(), app, kept)
	upd := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-mail-3"}, Spec: cellv1.DeploySpec{
		Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "mail", Mode: "personal", Owner: "ada", AppUID: "u-mail"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployFailed}}
	if err := (&DeployReconciler{Client: cl2, Reader: cl2}).dropCredentials(ctx, upd); err != nil {
		t.Fatal(err)
	}
	if err := cl2.Get(ctx, client.ObjectKeyFromObject(kept), kept); err != nil || len(kept.Data) != 1 || kept.Data["API_KEY"] == nil {
		t.Fatalf("pruned store: %v %v", err, kept.Data)
	}
}

// A deploy run again updates only what changed since the app's last
// deploy, so what people set on the app since stays; it updates only the
// app it names (E-195).
func TestDeployRunAgain(t *testing.T) {
	ctx := context.Background()
	manifest := func(version string) cellv1.AppSpec {
		return cellv1.AppSpec{Version: version, Owner: "ada",
			Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "ghcr.io/o/fu"}},
			Access: cellv1.Access{Subdomain: "fu", Port: 8080, Auth: cellv1.Auth{Mode: "proxy"}}}
	}
	set := manifest("1.0")
	set.Source.Image.Env = []corev1.EnvVar{{Name: "MODE", Value: "set since"}}
	prev := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-prev"},
		Spec:   cellv1.DeploySpec{Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "fu", Mode: "personal", Owner: "ada"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployReady, Change: "dep-prev-r0"}}
	ran := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-prev-r0", Labels: map[string]string{cellv1.LabelDeploy: "dep-prev"}},
		Spec:   cellv1.ChangeRequestSpec{Action: actionInstall, Patch: rawJSON(t, manifest("1.0"))},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, AppUID: "u1"}}
	var reply error
	answer := func(context.Context, string, string) error { return reply }
	run := func(uid, version string, rev int32, objs ...client.Object) (*cellv1.Deploy, client.Client) {
		t.Helper()
		d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-again"}, Spec: cellv1.DeploySpec{
			Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "fu", Mode: "personal", Owner: "ada", Follows: "dep-prev", AppUID: uid}}}
		if rev > 0 {
			// A Compose file's manifest, which the rules do not make.
			d.Spec.ManifestBy = &cellv1.Requester{Kind: "Human", Name: "ada"}
			d.Status.Detected = &cellv1.DeployDetected{Kind: "compose"}
		}
		c := fakeClient(k8s.Scheme(), append(objs, prev.DeepCopy(), ran.DeepCopy(), d)...)
		r := &DeployReconciler{Client: c, Reader: c, Now: time.Now, Answer: answer}
		if _, err := r.record(ctx, d, rev, rawJSON(t, manifest(version)).Raw); err != nil {
			t.Fatal(err)
		}
		return d, c
	}
	app := func() *cellv1.App {
		a := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "fu", UID: "u1", Generation: 1}, Spec: *set.DeepCopy()}
		a.Status.ObservedGeneration = 1
		a.Status.Conditions = []metav1.Condition{{Type: condReady, Status: metav1.ConditionTrue, ObservedGeneration: 1}}
		a.Status.URL = "https://fu.example"
		return a
	}
	sick := func(phase cellv1.Phase) *cellv1.App {
		a := app()
		a.Status.Phase, a.Status.Conditions = phase, nil
		return a
	}

	for _, rev := range []int32{0, 1} {
		d, c := run("u1", "2.0", rev, app())
		var cr cellv1.ChangeRequest
		if err := c.Get(ctx, client.ObjectKey{Name: d.Status.Change}, &cr); err != nil {
			t.Fatalf("%d: %v: %s %s", rev, err, d.Status.Stage, d.Status.Summary)
		}
		var live cellv1.App
		if err := c.Get(ctx, client.ObjectKey{Name: "fu"}, &live); err != nil {
			t.Fatal(err)
		}
		if cr.Spec.Action != actionUpdate || string(cr.Spec.Patch.Raw) != `{"version":"2.0"}` ||
			cr.Spec.Approval.AppUID != "u1" || cr.Spec.Approval.By != cellv1.PolicyPersonal ||
			cr.Annotations[cellv1.AnnotationAppGeneration] != strconv.FormatInt(live.Generation, 10) || cr.Annotations[cellv1.AnnotationAppUID] != "u1" {
			t.Errorf("update %d: %s %s %+v", rev, cr.Spec.Action, cr.Spec.Patch.Raw, cr.Spec.Approval)
		}
		// The change carries the manifest; the status holds no copy.
		if d.Status.From != nil || cr.Spec.Manifest == nil || !strings.Contains(string(cr.Spec.Manifest.Raw), `"version":"2.0"`) {
			t.Errorf("base %d: %v", rev, d.Status.From)
		}
	}
	for _, c := range []struct {
		name, uid, version string
		app                *cellv1.App
		stage, summary     string
	}{
		{"nothing new", "u1", "1.0", app(), cellv1.DeployReady, "Nothing changed"},
		{"nothing new on an app that failed its check", "u1", "1.0", sick(cellv1.PhaseNeedsAttention), cellv1.DeployFailed, "not healthy"},
		{"nothing new on an app that starts still", "u1", "1.0", sick(cellv1.PhaseInstalling), "", ""},
		{"nothing new on an app whose check is from before its last change", "u1", "1.0", func() *cellv1.App { a := app(); a.Generation = 2; return a }(), "", ""},
		{"nothing new on an app that does not answer 2xx", "u1", "1.0", app(), cellv1.DeployFailed, "does not answer 2xx"},
		{"people made the change already", "u1", "1.0-set", func() *cellv1.App { a := app(); a.Spec.Version = "1.0-set"; return a }(), cellv1.DeployReady, "has these changes already"},
		{"the app is gone", "u1", "2.0", nil, cellv1.DeployFailed, "is gone"},
		{"another app", "u9", "2.0", app(), cellv1.DeployFailed, "exists already"},
	} {
		var objs []client.Object
		if c.app != nil {
			objs = append(objs, c.app)
		}
		reply = nil
		if strings.Contains(c.name, "2xx") {
			reply = errors.New("HTTP 500")
		}
		d, cl := run(c.uid, c.version, 0, objs...)
		var l cellv1.ChangeRequestList
		if err := cl.List(ctx, &l, client.MatchingLabels{cellv1.LabelDeploy: "dep-again"}); err != nil || len(l.Items) != 0 || d.Status.Stage != c.stage || !strings.Contains(d.Status.Summary, c.summary) {
			t.Errorf("%s: %v %d %s %s", c.name, err, len(l.Items), d.Status.Stage, d.Status.Summary)
		}
	}

	// The same commit as before, but another app under the name now.
	same := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-same"}, Spec: cellv1.DeploySpec{
		Start: &cellv1.DeployStart{ByID: "uid-ada", Name: "fu", Follows: "dep-prev", AppUID: "u9"}}}
	reply = nil
	cl := fakeClient(k8s.Scheme(), app())
	r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now, Answer: answer}
	if _, err := r.unchanged(ctx, same, "Same commit.", nil); err != nil || same.Status.Stage != cellv1.DeployFailed {
		t.Errorf("unchanged, another app: %v %s %s", err, same.Status.Stage, same.Status.Summary)
	}
	// The same commit, ending Ready, carries on the base it named as it
	// started.
	same.Spec.Start.AppUID, same.Status = "u1", cellv1.DeployStatus{}
	cl = fakeClient(k8s.Scheme(), app(), prev.DeepCopy(), ran.DeepCopy())
	r = &DeployReconciler{Client: cl, Reader: cl, Now: time.Now, Answer: answer}
	from, err := r.from(ctx, same)
	if err != nil || from == nil || from.Change != ran.Name {
		t.Fatalf("the base of the same commit: %v %v", err, from)
	}
	same.Status.From = from
	if _, err := r.unchanged(ctx, same, "Same commit.", nil); err != nil || same.Status.Stage != cellv1.DeployReady ||
		same.Status.From == nil || same.Status.From.Change != ran.Name {
		t.Errorf("unchanged carries the base: %v %s %v", err, same.Status.Stage, same.Status.From)
	}
	// One with nothing to change holds what the app has, which the next
	// compares with.
	nothing := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-nothing"}, Spec: cellv1.DeploySpec{
		Start: &cellv1.DeployStart{ByID: "uid-ada", Name: "fu", Follows: "dep-prev", AppUID: "u1"}}}
	has := rawJSON(t, manifest("3.0")).Raw
	if _, err := r.unchanged(ctx, nothing, "Nothing changed.", has); err != nil || nothing.Status.Stage != cellv1.DeployReady ||
		nothing.Status.From == nil || nothing.Status.From.Deploy != "dep-nothing" {
		t.Fatalf("nothing changed: %v %s %v", err, nothing.Status.Stage, nothing.Status.From)
	}
	if err := cl.Create(ctx, nothing); err != nil {
		t.Fatal(err)
	}
	next := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-next"}, Spec: cellv1.DeploySpec{
		Start: &cellv1.DeployStart{ByID: "uid-ada", Name: "fu", Follows: "dep-nothing", AppUID: "u1"}}}
	if base, err := r.base(ctx, next); err != nil || string(base) != string(has) {
		t.Errorf("the next compares with what the app has: %v %s", err, base)
	}

	// One whose change ran put its app in place, though its app did not
	// answer or it was cancelled after.
	for _, stage := range []string{cellv1.DeployFailed, cellv1.DeployCancelled} {
		prev.Status.Stage = stage
		if d, _ := run("u1", "2.0", 0, app()); d.Status.Change == "" {
			t.Errorf("%s after its change ran: %s %s", stage, d.Status.Stage, d.Status.Summary)
		}
	}

	// No earlier deploy put it in place: nothing tells what people set since.
	ran.Status.Phase = cellv1.RunRolledBack
	if d, _ := run("u1", "2.0", 0, app()); d.Status.Stage != cellv1.DeployFailed || !strings.Contains(d.Status.Summary, "compare") {
		t.Errorf("no base: %s %s", d.Status.Stage, d.Status.Summary)
	}
	// An install that failed its health check left its app in place; an
	// update that failed after it applied rolled its spec back.
	ran.Spec.Action, ran.Status.Phase, ran.Status.AppliedAt = actionInstall, cellv1.RunFailed, ptr(metav1.Now())
	prev.Status.Stage = cellv1.DeployFailed
	if d, _ := run("u1", "2.0", 0, app()); d.Status.Change == "" {
		t.Errorf("failed install as base: %s %s", d.Status.Stage, d.Status.Summary)
	}
	ran.Spec.Action, prev.Spec.Start.AppUID = actionUpdate, "u1"
	if d, _ := run("u1", "2.0", 0, app()); d.Status.Stage != cellv1.DeployFailed || !strings.Contains(d.Status.Summary, "compare") {
		t.Errorf("failed update as base: %s %s", d.Status.Stage, d.Status.Summary)
	}
	ran.Spec.Action, ran.Status.AppliedAt, prev.Spec.Start.AppUID = "", nil, ""
	// Nor does a deploy of another app under the name: one that installed
	// an app removed since, or that updated another.
	ran.Status.Phase, ran.Status.AppUID, prev.Status.Stage = cellv1.RunSucceeded, "u0", cellv1.DeployReady
	if d, _ := run("u1", "2.0", 0, app()); d.Status.Stage != cellv1.DeployFailed || !strings.Contains(d.Status.Summary, "compare") {
		t.Errorf("an earlier app's install: %s %s", d.Status.Stage, d.Status.Summary)
	}
	ran.Status.AppUID, prev.Spec.Start.AppUID = "u1", "u0"
	if d, _ := run("u1", "2.0", 0, app()); d.Status.Stage != cellv1.DeployFailed || !strings.Contains(d.Status.Summary, "compare") {
		t.Errorf("an earlier app's update: %s %s", d.Status.Stage, d.Status.Summary)
	}
	prev.Spec.Start.AppUID = ""
	// Nor does a manifest read before a start that changed nothing.
	prev.Status = cellv1.DeployStatus{Stage: cellv1.DeployReady, Manifest: rawJSON(t, manifest("1.0"))}
	if d, _ := run("u1", "2.0", 0, app()); d.Status.Stage != cellv1.DeployFailed || !strings.Contains(d.Status.Summary, "compare") {
		t.Errorf("read manifest as base: %s %s", d.Status.Stage, d.Status.Summary)
	}

	// A revision after one of d's that ran compares with what that one put
	// in place, not with the deploy before: going back is a change.
	prev.Status = cellv1.DeployStatus{Stage: cellv1.DeployReady, Change: "dep-prev-r0"}
	two := rawJSON(t, manifest("2.0"))
	own := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-again-r0", Labels: map[string]string{cellv1.LabelDeploy: "dep-again"}},
		Spec:   cellv1.ChangeRequestSpec{Action: actionUpdate, Manifest: two},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, AppUID: "u1"}}
	moved := app()
	moved.Spec.Version = "2.0"
	d, cl := run("u1", "1.0", 1, moved, own)
	var back cellv1.ChangeRequest
	if err := cl.Get(ctx, client.ObjectKey{Name: d.Status.Change}, &back); err != nil || string(back.Spec.Patch.Raw) != `{"version":"1.0"}` ||
		back.Spec.Manifest == nil || string(back.Spec.Manifest.Raw) != string(rawJSON(t, manifest("1.0")).Raw) {
		t.Errorf("back after a revision ran: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}

	// A Compose install that failed its health check left its manifest in
	// place, though a repair after it rolled back.
	prev.Status = cellv1.DeployStatus{Stage: cellv1.DeployFailed, Change: "dep-prev-r1", From: &cellv1.DeployBase{Change: "dep-gone"},
		Detected: &cellv1.DeployDetected{Kind: "compose"}}
	ran.Spec.Action, ran.Status.Phase, ran.Status.AppliedAt = actionInstall, cellv1.RunFailed, ptr(metav1.Now())
	ran.Spec.Patch = rawJSON(t, manifest("1.0"))
	repair := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-prev-r1", Labels: map[string]string{cellv1.LabelDeploy: "dep-prev"}},
		Spec: cellv1.ChangeRequestSpec{Action: actionUpdate}, Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRolledBack, AppUID: "u1"}}
	d, cl = run("u1", "2.0", 0, app(), repair)
	if err := cl.Get(ctx, client.ObjectKey{Name: d.Status.Change}, &back); err != nil || string(back.Spec.Patch.Raw) != `{"version":"2.0"}` {
		t.Errorf("after a failed Compose install: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}

	// The rules' update that rolled back left nothing in place, the repair
	// after it did: 2.0 is still new.
	prev.Spec.Start.AppUID = "u1"
	prev.Status = cellv1.DeployStatus{Stage: cellv1.DeployReady, Change: "dep-prev-r1", From: &cellv1.DeployBase{Change: "dep-gone"}}
	ran.Spec.Action, ran.Status.Phase, ran.Status.AppliedAt = actionUpdate, cellv1.RunRolledBack, nil
	repair.Spec.Manifest, repair.Status.Phase = rawJSON(t, manifest("1.0")), cellv1.RunSucceeded
	d, cl = run("u1", "2.0", 0, app(), repair)
	if err := cl.Get(ctx, client.ObjectKey{Name: d.Status.Change}, &back); err != nil || string(back.Spec.Patch.Raw) != `{"version":"2.0"}` {
		t.Errorf("after a revision that rolled back: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}

	// A null the new source sets, which a merge patch removes, goes with
	// the whole spec.
	helm := manifest("1.0")
	helm.Source = cellv1.Source{Helm: &cellv1.HelmSource{Repo: "https://charts.example.org", Chart: "fu", Version: "1.0.0",
		Values: &apiextensionsv1.JSON{Raw: []byte(`{"a":1}`)}}}
	withNull := *helm.DeepCopy()
	withNull.Source.Helm.Values = &apiextensionsv1.JSON{Raw: []byte(`{"a":1,"k":null}`)}
	prev.Spec.Start.AppUID = ""
	prev.Status = cellv1.DeployStatus{Stage: cellv1.DeployReady, Change: "dep-prev-r0"}
	ran.Spec.Action, ran.Spec.Patch, ran.Status.Phase = actionInstall, rawJSON(t, helm), cellv1.RunSucceeded
	nulled := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-null"}, Spec: cellv1.DeploySpec{
		Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "fu", Mode: "personal", Owner: "ada", Follows: "dep-prev", AppUID: "u1"}}}
	cl = fakeClient(k8s.Scheme(), prev.DeepCopy(), ran.DeepCopy(), nulled, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "fu", UID: "u1"}, Spec: helm})
	r = &DeployReconciler{Client: cl, Reader: cl, Now: time.Now}
	if _, err := r.record(ctx, nulled, 0, rawJSON(t, withNull).Raw); err != nil || nulled.Status.Stage != cellv1.DeployStartStage {
		t.Fatalf("a null from the source: %v %s %s", err, nulled.Status.Stage, nulled.Status.Summary)
	}
	if err := cl.Get(ctx, client.ObjectKey{Name: nulled.Status.Change}, &back); err != nil || back.Spec.Replace == nil ||
		!sameJSON(back.Spec.Replace.Raw, rawJSON(t, withNull).Raw) {
		t.Errorf("the whole spec with the null: %v %+v", err, back.Spec.Replace)
	}
}

// Runs again that failed before their change carry the base on, however
// many; the same commit counts only after the rules' change of it.
func TestDeployRunAgainChain(t *testing.T) {
	ctx := context.Background()
	one := rawJSON(t, cellv1.AppSpec{Version: "1.0"})
	prev := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-0"},
		Spec:   cellv1.DeploySpec{Start: &cellv1.DeployStart{ByID: "uid-ada", Name: "fu"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployReady, Change: "dep-0-r0", Source: &cellv1.DeploySource{Commit: "c1"}}}
	ran := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-0-r0", Labels: map[string]string{cellv1.LabelDeploy: "dep-0"}},
		Spec: cellv1.ChangeRequestSpec{Action: actionInstall, Patch: one}, Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, AppUID: "u1"}}
	objs := []client.Object{prev, ran}
	for i := 1; i <= 12; i++ {
		objs = append(objs, &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("dep-%d", i)},
			Spec: cellv1.DeploySpec{Cancelled: true, Start: &cellv1.DeployStart{ByID: "uid-ada", Name: "fu", Follows: fmt.Sprintf("dep-%d", i-1), AppUID: "u1"}}})
	}
	c := fakeClient(k8s.Scheme(), objs...)
	r := &DeployReconciler{Client: c, Reader: c, Now: time.Now}
	for i := 1; i <= 12; i++ {
		var d cellv1.Deploy
		if err := c.Get(ctx, client.ObjectKey{Name: fmt.Sprintf("dep-%d", i)}, &d); err != nil {
			t.Fatal(err)
		}
		if _, err := r.step(ctx, &d); err != nil {
			t.Fatal(err)
		}
		// The fake client keeps no status apart.
		if err := c.Update(ctx, &d); err != nil {
			t.Fatal(err)
		}
	}
	var last cellv1.Deploy
	if err := c.Get(ctx, client.ObjectKey{Name: "dep-12"}, &last); err != nil || last.Status.Stage != cellv1.DeployCancelled ||
		last.Status.From == nil || last.Status.From.Change != "dep-0-r0" {
		t.Errorf("base after twelve cancelled runs: %v %s %v", err, last.Status.Stage, last.Status.From)
	}

	fix := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-0-r1", Labels: map[string]string{cellv1.LabelDeploy: "dep-0"}},
		Spec: cellv1.ChangeRequestSpec{Action: actionUpdate}, Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, AppUID: "u1"}}
	same := func(f *cellv1.Deploy) bool {
		t.Helper()
		d := &cellv1.Deploy{Spec: cellv1.DeploySpec{Start: &cellv1.DeployStart{ByID: "uid-ada", Name: "fu", Follows: f.Name, AppUID: "u1"}},
			Status: cellv1.DeployStatus{Source: &cellv1.DeploySource{Commit: "c1"}}}
		cl := fakeClient(k8s.Scheme(), f, ran.DeepCopy(), fix.DeepCopy())
		ok, err := (&DeployReconciler{Client: cl, Reader: cl}).sameCommit(ctx, d)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	// The rules' change, with a later fix that is not in place.
	fix.Status.Phase = cellv1.RunRolledBack
	if !same(prev.DeepCopy()) {
		t.Error("the rules' change of the commit")
	}
	// Change names a rolled-back one: the packer's fix changed nothing.
	rolled := prev.DeepCopy()
	rolled.Status.Change = "dep-0-r1"
	if same(rolled) {
		t.Error("a rolled-back change counts as the commit")
	}
	fix.Status.Phase = cellv1.RunSucceeded
	fixed := prev.DeepCopy()
	fixed.Status.Change = "dep-0-r1"
	if same(fixed) {
		t.Error("a fix after the rules' change counts as the commit")
	}
	fixed.Status.Detected = &cellv1.DeployDetected{Kind: "compose"}
	if !same(fixed) {
		t.Error("the packer's manifest of a Compose file")
	}
	fixed.Status.Detected, fixed.Status.Change = nil, ""
	if !same(fixed) {
		t.Error("one that changed nothing")
	}

	// A built commit whose image the registry lost builds again.
	fix.Status.Phase = cellv1.RunRolledBack
	built := prev.DeepCopy()
	built.Status.Image = "registry.cell/app-fu:c1@sha256:aa"
	for _, lost := range []bool{false, true} {
		d := &cellv1.Deploy{Spec: cellv1.DeploySpec{Start: &cellv1.DeployStart{ByID: "uid-ada", Name: "fu", Follows: built.Name, AppUID: "u1"}},
			Status: cellv1.DeployStatus{Source: &cellv1.DeploySource{Commit: "c1"}, Detected: &cellv1.DeployDetected{Kind: "dockerfile"}}}
		cl := fakeClient(k8s.Scheme(), built.DeepCopy(), ran.DeepCopy(), fix.DeepCopy())
		r := &DeployReconciler{Client: cl, Reader: cl, Resolve: func(_ context.Context, ref string) (*oci.Image, error) {
			if lost {
				return nil, fmt.Errorf("%w: manifest unknown", oci.ErrPermanent)
			}
			return &oci.Image{}, nil
		}}
		if ok, err := r.sameCommit(ctx, d); err != nil || ok == lost || ok && d.Status.Image != built.Status.Image {
			t.Errorf("image lost %v: same %v, %v, carried %q", lost, ok, err, d.Status.Image)
		}
	}
}

// The size cap counts what a change holds: an install its manifest, an
// update also the app as it is and the patch.
func TestDeployChangeSize(t *testing.T) {
	ctx := context.Background()
	big := func(version string) cellv1.AppSpec {
		return cellv1.AppSpec{Version: version, Owner: "ada",
			Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "ghcr.io/o/fu",
				Env: []corev1.EnvVar{{Name: "BIG", Value: strings.Repeat("x", 600<<10)}}}},
			Access: cellv1.Access{Subdomain: "fu", Port: 8080, Auth: cellv1.Auth{Mode: "proxy"}}}
	}
	start := &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "fu", Mode: "personal", Owner: "ada"}
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-big"}, Spec: cellv1.DeploySpec{Start: start}}
	c := fakeClient(k8s.Scheme(), d)
	r := &DeployReconciler{Client: c, Reader: c, Now: time.Now}
	if _, err := r.record(ctx, d, 0, rawJSON(t, big("1.0")).Raw); err != nil || d.Status.Change == "" {
		t.Errorf("a large install: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	ran := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-big-r0", Labels: map[string]string{cellv1.LabelDeploy: "dep-big"}},
		Spec: cellv1.ChangeRequestSpec{Action: actionInstall, Patch: rawJSON(t, big("1.0"))}, Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, AppUID: "u1"}}
	again := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-big2"}, Spec: cellv1.DeploySpec{Start: start.DeepCopy()}}
	again.Spec.Start.Follows, again.Spec.Start.AppUID = "dep-big", "u1"
	prev := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-big"}, Spec: cellv1.DeploySpec{Start: start},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployReady, Change: "dep-big-r0"}}
	c = fakeClient(k8s.Scheme(), prev, ran, again, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "fu", UID: "u1"}, Spec: big("1.0")})
	r = &DeployReconciler{Client: c, Reader: c, Now: time.Now}
	if _, err := r.record(ctx, again, 0, rawJSON(t, big("2.0")).Raw); err != nil || again.Status.Stage != cellv1.DeployFailed ||
		!strings.Contains(again.Status.Summary, "larger than 1 MiB") {
		t.Errorf("a large update: %v %s %s", err, again.Status.Stage, again.Status.Summary)
	}

	// A status the cluster refuses as too large fails the deploy instead
	// of trying again forever.
	huge := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-huge"}, Spec: cellv1.DeploySpec{Cancelled: true}}
	c = fake.NewClientBuilder().WithScheme(k8s.Scheme()).WithObjects(huge).WithStatusSubresource(&cellv1.Deploy{}).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object, opts ...client.SubResourceUpdateOption) error {
			if o.(*cellv1.Deploy).Status.Stage != cellv1.DeployFailed {
				return apierrors.NewRequestEntityTooLargeError("limit is 3145728")
			}
			return c.SubResource(sub).Update(ctx, o, opts...)
		}}).Build()
	r = &DeployReconciler{Client: c, Reader: c, Now: time.Now}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "dep-huge"}})
	var got cellv1.Deploy
	if gerr := c.Get(ctx, client.ObjectKey{Name: "dep-huge"}, &got); err != nil || gerr != nil || got.Status.Stage != cellv1.DeployFailed ||
		!strings.Contains(got.Status.Summary, "larger than the cluster stores") {
		t.Errorf("a status too large: %v %v %s %s", err, gerr, got.Status.Stage, got.Status.Summary)
	}
}

// A run again puts what the source changed in a list onto the list as it
// is now: what people added since stays (E-195).
func TestKeepEdits(t *testing.T) {
	base := `{"version":"1","source":{"image":{"env":[{"name":"A","value":"1"},{"name":"GONE","value":"x"}]}},"access":{"groups":["a"]}}`
	live := `{"version":"1","source":{"image":{"env":[{"name":"A","value":"1"},{"name":"GONE","value":"x"},{"name":"MINE","value":"set since"}]}},"access":{"groups":["a","b"]}}`
	for _, c := range []struct{ name, base, live, desired, want, why string }{
		{"keyed", base, live,
			`{"version":"2","source":{"image":{"env":[{"name":"A","value":"2"},{"name":"NEW","value":"y"}]}},"access":{"groups":["a"]}}`,
			`{"access":{"groups":["a","b"]},"source":{"image":{"env":[{"name":"A","value":"2"},{"name":"MINE","value":"set since"},{"name":"NEW","value":"y"}]}},"version":"2"}`, ""},
		{"the source drops the list", base, live, `{"version":"1","source":{"image":{}},"access":{"groups":["a"]}}`,
			`{"access":{"groups":["a","b"]},"source":{"image":{"env":[{"name":"MINE","value":"set since"}]}},"version":"1"}`, ""},
		{"people take a value from a secret, the source changes it", `{"env":[{"name":"A","value":"1"}]}`,
			`{"env":[{"name":"A","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]}`,
			`{"env":[{"name":"A","value":"2"}]}`, "", "env[name=A] changed on the app"},
		{"people change a value, the source takes it from a secret", `{"env":[{"name":"A","value":"1"}]}`,
			`{"env":[{"name":"A","value":"3"}]}`,
			`{"env":[{"name":"A","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]}`, "", "env[name=A] changed on the app"},
		{"people take a value from a secret, the source from a config map", `{"env":[{"name":"A","value":"1"}]}`,
			`{"env":[{"name":"A","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]}`,
			`{"env":[{"name":"A","valueFrom":{"configMapKeyRef":{"name":"c","key":"k"}}}]}`, "", "env[name=A] changed on the app"},
		{"people move the image to a mirror, the source brings a new version", `{"version":"1","source":{"image":{"repository":"r"}}}`,
			`{"version":"1","source":{"image":{"repository":"m"}}}`, `{"version":"2","source":{"image":{"repository":"r"}}}`, "",
			"source.image.repository changed on the app"},
		{"people pin a version, the source moves to another registry", `{"version":"2","source":{"image":{"repository":"r"}}}`,
			`{"version":"1","source":{"image":{"repository":"r","tag":"1","env":[{"name":"A","value":"1"}]}}}`, `{"source":{"image":{"repository":"n"}}}`,
			`{"source":{"image":{"env":[{"name":"A","value":"1"}],"repository":"n"}}}`, ""},
		{"people move the image to a mirror, the source retags a container of it",
			`{"version":"1","source":{"image":{"repository":"r","containers":[{"name":"w","tag":"1"}]}}}`,
			`{"version":"1","source":{"image":{"repository":"m","containers":[{"name":"w","tag":"1"}]}}}`,
			`{"version":"1","source":{"image":{"repository":"r","containers":[{"name":"w","tag":"2"}]}}}`, "",
			"a container of the app's image"},
		// Both change the image: pins people added for other versions stay.
		{"people pin another version, the source brings a new one",
			`{"version":"1","digests":{"1":"a"},"source":{"image":{"repository":"r"}}}`,
			`{"version":"0","digests":{"0":"z","1":"a"},"source":{"image":{"repository":"r"}}}`,
			`{"version":"2","digests":{"2":"b"},"source":{"image":{"repository":"r"}}}`,
			`{"digests":{"0":"z","2":"b"},"source":{"image":{"repository":"r"}},"version":"2"}`, ""},
		{"people pin a container's tag, the source moves it", `{"containers":[{"name":"w","repository":"r","tag":"2"}]}`,
			`{"containers":[{"name":"w","repository":"r","tag":"1"}]}`, `{"containers":[{"name":"w","repository":"n"}]}`,
			`{"containers":[{"name":"w","repository":"n"}]}`, ""},
		{"people move a container to a mirror, the source changes its tag", `{"containers":[{"name":"w","repository":"r","tag":"1"}]}`,
			`{"containers":[{"name":"w","repository":"m","tag":"1"}]}`, `{"containers":[{"name":"w","repository":"r","tag":"2"}]}`, "",
			"containers[name=w] changed on the app"},
		{"people remove an object the source changes", `{"needs":{"database":{"engine":"postgres","size":"1Gi"}}}`,
			`{"needs":{}}`, `{"needs":{"database":{"engine":"postgres","size":"2Gi"}}}`,
			`{"needs":{"database":{"engine":"postgres","size":"2Gi"}}}`, ""},
		{"both change a value", `{"env":[{"name":"A","value":"1"}]}`, `{"env":[{"name":"A","value":"3"}]}`,
			`{"env":[{"name":"A","value":"2"}]}`, `{"env":[{"name":"A","value":"2"}]}`, ""},
		{"people take a value from a secret", `{"env":[{"name":"A","value":"1"}],"v":"1"}`,
			`{"env":[{"name":"A","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}],"v":"1"}`,
			`{"env":[{"name":"A","value":"1"}],"v":"2"}`,
			`{"env":[{"name":"A","valueFrom":{"secretKeyRef":{"key":"k","name":"s"}}}],"v":"2"}`, ""},
		{"both add an item of one name", `{"env":[{"name":"A","value":"1"}]}`,
			`{"env":[{"name":"A","value":"1"},{"name":"N","value":"1","mine":"x"}]}`,
			`{"env":[{"name":"A","value":"1"},{"name":"N","value":"2"}]}`,
			`{"env":[{"name":"A","value":"1"},{"mine":"x","name":"N","value":"2"}]}`, ""},
		{"a list without keys both changed", base, live,
			`{"version":"2","source":{"image":{"env":[{"name":"A","value":"1"},{"name":"GONE","value":"x"}]}},"access":{"groups":["a","c"]}}`,
			"", "access.groups changed"},
		// An item both changed merges down to its values; a value both
		// changed takes the source's.
		{"a container both changed",
			`{"version":"1","containers":[{"name":"web","image":"w1"},{"name":"side","image":"s1"}]}`,
			`{"version":"1.5","containers":[{"name":"web","image":"w1","env":[{"name":"MINE","value":"m"}]},{"name":"side","image":"s1"}]}`,
			`{"version":"2","containers":[{"name":"web","image":"w2"},{"name":"side","image":"s1"}]}`,
			`{"containers":[{"env":[{"name":"MINE","value":"m"}],"image":"w2","name":"web"},{"image":"s1","name":"side"}],"version":"2"}`, ""},
		// An item people removed comes back only when the source changed it.
		{"people removed an item", base,
			`{"version":"1","source":{"image":{"env":[{"name":"MINE","value":"set since"}]}},"access":{"groups":["a"]}}`,
			`{"version":"1","source":{"image":{"env":[{"name":"A","value":"2"},{"name":"GONE","value":"x"}]}},"access":{"groups":["a"]}}`,
			`{"access":{"groups":["a"]},"source":{"image":{"env":[{"name":"MINE","value":"set since"},{"name":"A","value":"2"}]}},"version":"1"}`, ""},
		{"the source removes an object people added to", `{"v":"1","ingress":{"host":"a"}}`, `{"v":"1","ingress":{"host":"a","annotations":{"x":"y"}}}`,
			`{"v":"2"}`, `{"v":"2"}`, ""},
		{"numbers stay exact", `{"n":12345678901234567891,"v":"1"}`, `{"n":12345678901234567891,"v":"1"}`, `{"n":12345678901234567891,"v":"2"}`,
			`{"n":12345678901234567891,"v":"2"}`, ""},
		// The order is the source's, or people's when only they moved
		// items; what only one side has goes after the item before it.
		{"the source reorders", `{"r":[{"name":"a"},{"name":"b"}]}`, `{"r":[{"name":"a"},{"name":"b"},{"name":"c"}]}`,
			`{"r":[{"name":"b"},{"name":"a"}]}`, `{"r":[{"name":"b"},{"name":"c"},{"name":"a"}]}`, ""},
		{"people reorder", `{"r":[{"name":"a"},{"name":"b"}]}`, `{"r":[{"name":"b"},{"name":"a"}]}`,
			`{"r":[{"name":"a"},{"name":"b"},{"name":"n"}]}`, `{"r":[{"name":"b"},{"name":"n"},{"name":"a"}]}`, ""},
		{"both reorder", `{"r":[{"name":"a"},{"name":"b"},{"name":"c"}]}`, `{"r":[{"name":"b"},{"name":"a"},{"name":"c"}]}`,
			`{"r":[{"name":"a"},{"name":"c"},{"name":"b"}]}`, "", "order of r"},
		// Two items under one key are no key: both changing the list fails.
		{"a key twice", `{"r":[{"name":"a","v":1},{"name":"a","v":2}]}`, `{"r":[{"name":"a","v":1},{"name":"a","v":3}]}`,
			`{"r":[{"name":"a","v":5},{"name":"a","v":2}]}`, "", "r changed"},
		// A key set to null is not an absent one.
		{"a null people set stays", `{"v":{"a":1}}`, `{"v":{"a":1,"k":null}}`, `{"v":{"a":2}}`, `{"v":{"a":2,"k":null}}`, ""},
		{"a null the source sets", `{"v":{"a":1}}`, `{"v":{"a":1,"m":1}}`, `{"v":{"a":1,"k":null}}`, `{"v":{"a":1,"k":null,"m":1}}`, ""},
		// A null is no empty object: the source's null wins, and record
		// refuses to write it.
		{"the source sets an object to null", `{"v":{"a":1}}`, `{"v":{"a":1,"m":1}}`, `{"v":null}`, `{"v":null}`, ""},
		// An object the source removed goes, though people tuned it.
		{"the source removes a tuned object", `{"v":{"a":1},"x":1}`, `{"v":{"a":2},"x":1}`, `{"x":1}`, `{"x":1}`, ""},
	} {
		out, why, err := keepEdits([]byte(c.base), []byte(c.live), []byte(c.desired))
		if err != nil || string(out) != c.want || c.why == "" && why != "" || !strings.Contains(why, c.why) {
			t.Errorf("%s: %v %q\n%s", c.name, err, why, out)
		}
	}
}

// Removing a personal app with its data never deletes a namespace another
// app left, even one marked as retained data (E-189).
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
// could have moved since, so the deploy fails instead (E-193).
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
	// The shared app expired and another took its name: a run again fails.
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "notes-ada", UID: "new"}, Spec: cellv1.AppSpec{Owner: "ada", Version: "1.0", Access: cellv1.Access{Port: 80}}}
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-share"},
		Spec: cellv1.DeploySpec{Input: cellv1.DeployInput{Kind: "app", App: "notes-ada", AppUID: "old"}}}
	cl := fakeClient(k8s.Scheme(), app)
	r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now}
	if _, err := r.read(ctx, d); err != nil || d.Status.Stage != cellv1.DeployFailed {
		t.Errorf("another app under the shared name: %v %s", err, d.Status.Stage)
	}
}

// A cancelled deploy counts as cancelled only once its packer stopped: a
// failed stop is tried again (E-187). A packer task and a waiting change
// made before a failed status write, the change not yet in the cache, are
// found and stopped or taken back too.
// The packer's model reads no token of a pasted JSON Compose file.
func TestDeployPackerReadsNoToken(t *testing.T) {
	ctx := context.Background()
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-json"},
		Spec: cellv1.DeploySpec{Input: cellv1.DeployInput{Kind: "compose",
			Text: "{\"services\": {\"web\": {\"image\": \"nginx\"}},\n \"allowedTokens\": [\n  \"tok-one\",\n  \"tok-two\"\n ]}"},
			Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "json", Mode: "personal", Owner: "ada"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployStartStage, Detected: &cellv1.DeployDetected{Kind: "compose"}}}
	cl := fakeClient(k8s.Scheme(), d, modelsSet())
	r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now}
	if _, err := r.start(ctx, d); err != nil {
		t.Fatal(err)
	}
	var task cellv1.Task
	if err := cl.Get(ctx, client.ObjectKey{Name: d.Status.Task}, &task); err != nil || strings.Contains(task.Spec.Input, "tok-") ||
		!strings.Contains(task.Spec.Input, "nginx") {
		t.Errorf("packer task: %v %q", err, task.Spec.Input)
	}
}

// Without a model provider no packer takes the task: a Compose file
// fails at once instead of waiting.
func TestDeployComposeNeedsModels(t *testing.T) {
	ctx := context.Background()
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-nomodel"},
		Spec: cellv1.DeploySpec{Input: cellv1.DeployInput{Kind: "compose", Text: "services:\n  web:\n    image: nginx\n"},
			Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "web", Mode: "personal", Owner: "ada"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployUnderstood, Detected: &cellv1.DeployDetected{Kind: "compose"}}}
	cl := fakeClient(k8s.Scheme(), d)
	r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now}
	if _, err := r.start(ctx, d); err != nil || d.Status.Stage != cellv1.DeployFailed || d.Status.Task != "" {
		t.Fatalf("%v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
}

// modelsSet is the status of a cell with a model provider: agents work.
func modelsSet() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.ModelsStatus},
		Data: map[string]string{cell.ModelsStatusKey: `{"configured":true,"providers":[{"name":"anthropic","provider":"anthropic"}]}`}}
}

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

// A repair that installs a removed app again links the new one, also
// when its check fails and it stays for diagnosis.
func TestDeployLinksReinstalledApp(t *testing.T) {
	ctx := context.Background()
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-re"},
		Spec:   cellv1.DeploySpec{Revision: 2, Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "re", Mode: "personal", Owner: "ada"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployCheck, Change: "dep-re-r2", Revision: 2, AppUID: "u1"}}
	cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-re-r2", Labels: map[string]string{cellv1.LabelDeploy: "dep-re"}},
		Spec:   cellv1.ChangeRequestSpec{App: "re", Action: actionInstall},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRunning, AppUID: "u2", AppliedAt: ptr(metav1.Now())}}
	cl := fakeClient(k8s.Scheme(), d.DeepCopy(), cr, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "re", UID: "u2"}})
	r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now}
	if _, err := r.follow(ctx, d); err != nil || d.Status.AppUID != "u2" {
		t.Errorf("reinstalled app: %v %s %q", err, d.Status.Stage, d.Status.AppUID)
	}
}

// A deploy cancelled after its install keeps the app it installed, so the
// app's page still links its source.
func TestDeployCancelAfterInstallKeepsApp(t *testing.T) {
	ctx := context.Background()
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-inst"}, Spec: cellv1.DeploySpec{Cancelled: true},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployCheck}}
	done := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-inst-r1", Labels: map[string]string{cellv1.LabelDeploy: "dep-inst"}},
		Spec:   cellv1.ChangeRequestSpec{App: "inst", Action: actionInstall},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, AppUID: "u1", AppliedAt: ptr(metav1.Now())}}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "inst", UID: "u1"}}
	cl := fakeClient(k8s.Scheme(), done, app)
	r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now}
	if _, err := r.cancel(ctx, d); err != nil || d.Status.Stage != cellv1.DeployCancelled || d.Status.AppUID != "u1" {
		t.Errorf("cancelled after the install: %v %s %q", err, d.Status.Stage, d.Status.AppUID)
	}
}

// An expiry that resumes after an outage removes nothing: the owner may
// have opened the app meanwhile (E-192).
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
			Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "memo", Mode: "personal", Owner: "ada"}}}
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
	// Another app of the name since the change: not this deploy's.
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "deploy-x"}}
	cr := &cellv1.ChangeRequest{Spec: cellv1.ChangeRequestSpec{App: "memo"},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, AppUID: "before", FinishedAt: ptr(metav1.NewTime(now))}}
	if _, err := r.ready(ctx, d, cr); err != nil || d.Status.Stage != cellv1.DeployFailed {
		t.Errorf("replaced app: %v %s", err, d.Status.Stage)
	}
}

// An image name holding the app's name is pinned again under the name the
// deploy starts with; a shared app's cannot be, so its share fails (E-193,
// E-194).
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
	d.Spec.Start = &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "bar", Mode: "personal", Owner: "ada"}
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
	share.Spec.Start = &cellv1.DeployStart{ByID: "uid-ada", By: "root", Name: "notes", Mode: "company"}
	if _, err := r.start(ctx, share); err != nil || share.Status.Stage != cellv1.DeployFailed {
		t.Errorf("share under another name: %v %s %s", err, share.Status.Stage, share.Status.Summary)
	}
}

// A cancel that meets an update which took effect says the new version
// stays.
func TestCancelAfterUpdate(t *testing.T) {
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-up"},
		Spec:   cellv1.DeploySpec{Cancelled: true},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployBuild}}
	now := metav1.Now()
	done := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-up-r1", Labels: map[string]string{cellv1.LabelDeploy: "dep-up"}},
		Spec:   cellv1.ChangeRequestSpec{App: "up", Action: actionUpdate},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, AppliedAt: &now}}
	cl := fakeClient(k8s.Scheme(), d.DeepCopy(), done)
	r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now}
	if _, err := r.step(context.Background(), d); err != nil || d.Status.Stage != cellv1.DeployCancelled ||
		!strings.Contains(d.Status.Summary, "updated app up: the new version stays") {
		t.Errorf("cancel after an update: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
}

// The approval names only the ports and hosts a change adds to the app.
func TestPortsNote(t *testing.T) {
	had := cellv1.Access{Ports: []cellv1.Port{{Name: "rtc", Port: 7882, Protocol: "TCP"}}}
	now := cellv1.Access{Ports: []cellv1.Port{{Name: "rtc", Port: 7882}, {Name: "media", Port: 17882, Protocol: "UDP"}}}
	if got := portsNote("fu", had, now); got != " Opens UDP 17882 on the cell's address." {
		t.Errorf("note %q", got)
	}
	if got := portsNote("fu", had, had); got != "" {
		t.Errorf("unchanged note %q", got)
	}
	// A port that now reaches other pods opens anew.
	moved := cellv1.Access{Ports: []cellv1.Port{{Name: "rtc", Port: 7882, TargetPort: 7883, Service: "{{ .app.name }}-rtc"}}}
	if got := portsNote("fu", had, moved); got != " Opens TCP 7882 to port 7883 of fu-rtc on the cell's address." {
		t.Errorf("moved note %q", got)
	}
	// An extra host the change adds is named too, one it keeps is not.
	hosts := now
	hosts.Hosts = []cellv1.Host{{Name: "turn", Subdomain: "fu-turn", Kind: "tcp", Port: 5349}}
	if got := portsNote("fu", now, hosts); got != " Opens host fu-turn on the cell's address." {
		t.Errorf("host note %q", got)
	}
	if got := portsNote("fu", hosts, hosts); got != "" {
		t.Errorf("kept host note %q", got)
	}
}

// A port people opened by hand stays theirs when a new source declares
// the same one, a rename in the source stands, and the approval names
// only what is new.
func TestDeployRunAgainKeepsPortMappings(t *testing.T) {
	ctx := context.Background()
	manifest := func(version string, ports ...cellv1.Port) cellv1.AppSpec {
		return cellv1.AppSpec{Version: version, Source: cellv1.Source{Image: &cellv1.ImageSource{Repository: "ghcr.io/o/fu"}},
			Access: cellv1.Access{Subdomain: "fu", Port: 8080, Auth: cellv1.Auth{Mode: "proxy"}, Ports: ports}}
	}
	udp := func(name string, n int32) cellv1.Port { return cellv1.Port{Name: name, Port: n, Protocol: "UDP"} }
	for _, c := range []struct {
		name             string
		base, live, next []cellv1.Port
		in, out, reason  string
	}{
		{"opened by hand", nil, []cellv1.Port{udp("media", 7882)}, []cellv1.Port{udp("udp-7882", 7882), udp("udp-9000", 9000)},
			"media", "udp-7882", " Opens UDP 9000 on the cell's address."},
		{"opened by hand under the inferred name", nil, []cellv1.Port{{Name: "udp-7882", Port: 17882, Protocol: "UDP", TargetPort: 7882}},
			[]cellv1.Port{udp("udp-7882", 7882)}, `"version":"2.0"`, "ports", ""},
		{"renamed in the source", []cellv1.Port{udp("media", 7882)}, []cellv1.Port{udp("media", 7882)}, []cellv1.Port{udp("rtc", 7882)},
			"rtc", "media", " Opens UDP 7882 on the cell's address."},
	} {
		prev := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-prev"},
			Spec:   cellv1.DeploySpec{Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "fu", Mode: "company"}},
			Status: cellv1.DeployStatus{Stage: cellv1.DeployReady, Change: "dep-prev-r0"}}
		ran := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-prev-r0", Labels: map[string]string{cellv1.LabelDeploy: "dep-prev"}},
			Spec:   cellv1.ChangeRequestSpec{Action: actionInstall, Patch: rawJSON(t, manifest("1.0", c.base...))},
			Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, AppUID: "u1"}}
		app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "fu", UID: "u1", Generation: 1}, Spec: manifest("1.0", c.live...)}
		d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-again"}, Spec: cellv1.DeploySpec{
			Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "fu", Mode: "company", Follows: "dep-prev", AppUID: "u1"}}}
		cl := fakeClient(k8s.Scheme(), prev, ran, app, d)
		r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now, Answer: func(context.Context, string, string) error { return nil }}
		if _, err := r.record(ctx, d, 0, rawJSON(t, manifest("2.0", c.next...)).Raw); err != nil {
			t.Fatal(err)
		}
		var cr cellv1.ChangeRequest
		if err := cl.Get(ctx, client.ObjectKey{Name: d.Status.Change}, &cr); err != nil {
			t.Fatalf("%s: %v: %s %s", c.name, err, d.Status.Stage, d.Status.Summary)
		}
		if p := string(cr.Spec.Patch.Raw); strings.Contains(p, c.out) || !strings.Contains(p, c.in) {
			t.Errorf("%s: patch %s", c.name, p)
		}
		if _, note, _ := strings.Cut(cr.Spec.Reason, " Opens"); " Opens"+note != c.reason && note+c.reason != "" {
			t.Errorf("%s: reason %q", c.name, cr.Spec.Reason)
		}
	}
}

// The setup a person chose at the start goes into the manifest the change
// installs: blocks with their variables, sign-in, ports and settings
// (secrets wait for their values, TestDeployWaitsForCredentials); a personal app keeps the cell's login and gets no ports or
// models (E-255).
func TestDeploySetup(t *testing.T) {
	ctx := context.Background()
	newDeploy(t, "dep-setup", "ghcr.io/o/setup:1.0")
	stage(t, "dep-setup", cellv1.DeployUnderstood)
	setup := &cellv1.DeploySetup{
		Database: &cellv1.SetupBlock{Use: true},
		Models:   &cellv1.SetupBlock{Use: true},
		Login:    "none",
		Ports:    []cellv1.SetupPort{{Port: 7000, Protocol: corev1.ProtocolUDP, Description: "media"}},
		Settings: []cellv1.SetupSetting{{Name: "TZ", Value: "UTC"}},
	}
	startDeploy(t, "dep-setup", cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "setup", Mode: "company", Setup: setup})
	var cr cellv1.ChangeRequest
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Name: "dep-setup-r0"}, &cr); err != nil {
			var d cellv1.Deploy
			_ = k8s.Get(ctx, client.ObjectKey{Name: "dep-setup"}, &d)
			return fmt.Errorf("%w (deploy %s: %s)", err, d.Status.Stage, d.Status.Summary)
		}
		return nil
	})
	var spec cellv1.AppSpec
	if err := json.Unmarshal(cr.Spec.Patch.Raw, &spec); err != nil {
		t.Fatal(err)
	}
	var env []string
	for _, e := range spec.Source.Image.Env {
		env = append(env, e.Name)
	}
	if spec.Needs.Database == nil || spec.Needs.Models != "default" || spec.Access.Auth.Mode != "none" ||
		len(spec.Access.Ports) != 1 || spec.Access.Ports[0].Port != 7000 ||
		!reflect.DeepEqual(env, []string{"CELL_DATABASE_PASSWORD", "DATABASE_URL", "OPENAI_BASE_URL", "OPENAI_API_KEY", "TZ"}) {
		t.Errorf("spec needs %+v access %+v env %v", spec.Needs, spec.Access, env)
	}

	newDeploy(t, "dep-setup-own", "ghcr.io/o/setup:1.0")
	stage(t, "dep-setup-own", cellv1.DeployUnderstood)
	startDeploy(t, "dep-setup-own", cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "setup-own", Mode: "personal", Owner: "ada", Setup: setup})
	eventually(t, func() error { return k8s.Get(ctx, client.ObjectKey{Name: "dep-setup-own-r0"}, &cr) })
	spec = cellv1.AppSpec{}
	if err := json.Unmarshal(cr.Spec.Patch.Raw, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Needs.Database == nil || spec.Needs.Models != "" || spec.Access.Auth.Mode != "proxy" || spec.Access.Ports != nil {
		t.Errorf("personal needs %+v access %+v", spec.Needs, spec.Access)
	}
}

// A published image goes by the packer when an agent runs (E-355); a
// packer that adds nothing leaves the rules' manifest to install.
func TestDeployImageByPacker(t *testing.T) {
	ctx := context.Background()
	raw := []byte(`{"version":"1.0","digests":{"1.0":"` + testDigest + `"},"source":{"image":{"repository":"ghcr.io/o/chat"}},"access":{"port":8065,"auth":{"mode":"proxy"}}}`)
	d := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-chat"},
		Spec: cellv1.DeploySpec{Input: cellv1.DeployInput{Kind: "image", URL: "ghcr.io/o/chat:1.0"}, Requester: cellv1.Requester{Kind: "Human", Name: "ada"},
			Start: &cellv1.DeployStart{ByID: "uid-ada", By: "ada", Name: "chat", Mode: "company"}},
		Status: cellv1.DeployStatus{Stage: cellv1.DeployUnderstood, Detected: &cellv1.DeployDetected{Kind: "image", Port: 8065},
			Manifest: &apiextensionsv1.JSON{Raw: raw}, Image: "ghcr.io/o/chat:1.0@" + testDigest}}
	cl := fakeClient(k8s.Scheme(), d, modelsSet())
	r := &DeployReconciler{Client: cl, Reader: cl, Now: time.Now}
	if _, err := r.start(ctx, d); err != nil || d.Status.Stage != cellv1.DeployBuild || d.Status.Task == "" {
		t.Fatalf("an image with an agent: %v %s %s", err, d.Status.Stage, d.Status.Summary)
	}
	var task cellv1.Task
	if err := cl.Get(ctx, client.ObjectKey{Name: d.Status.Task}, &task); err != nil || !strings.Contains(task.Spec.Input, "ghcr.io/o/chat") {
		t.Fatalf("packer's task: %v %q", err, task.Spec.Input)
	}
	task.Status.Phase, task.Status.Result = cellv1.RunCompleted, "Nothing to add: the image runs as it is."
	if err := cl.Update(ctx, &task); err != nil {
		t.Fatal(err)
	}
	if _, err := r.step(ctx, d); err != nil || d.Status.Change != "dep-chat-r0" || d.Status.Revision != 0 {
		t.Fatalf("after a packer that added nothing: %v %s %q %s", err, d.Status.Stage, d.Status.Change, d.Status.Summary)
	}

	// An image that names no port: the packer is told to find it, and when
	// it finds none the deploy fails in plain words, not as a broken app.
	bare := []byte(`{"version":"1.0","digests":{"1.0":"` + testDigest + `"},"source":{"image":{"repository":"ghcr.io/o/chat"}},"access":{"auth":{"mode":"proxy"}}}`)
	noport := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-noport"}, Spec: *d.Spec.DeepCopy(),
		Status: cellv1.DeployStatus{Stage: cellv1.DeployUnderstood, Detected: &cellv1.DeployDetected{Kind: "image"}, Manifest: &apiextensionsv1.JSON{Raw: bare}, Image: d.Status.Image}}
	noport.Spec.Start.Name = "noport"
	cl = fakeClient(k8s.Scheme(), noport, modelsSet())
	r = &DeployReconciler{Client: cl, Reader: cl, Now: time.Now}
	if _, err := r.start(ctx, noport); err != nil || noport.Status.Task == "" {
		t.Fatalf("an image without a port: %v %s %s", err, noport.Status.Stage, noport.Status.Summary)
	}
	if err := cl.Get(ctx, client.ObjectKey{Name: noport.Status.Task}, &task); err != nil || !strings.Contains(task.Spec.Input, "access.port") {
		t.Fatalf("packer's task names no port: %v %q", err, task.Spec.Input)
	}
	task.Status.Phase, task.Status.Result = cellv1.RunCompleted, "Nothing to add."
	if err := cl.Update(ctx, &task); err != nil {
		t.Fatal(err)
	}
	if _, err := r.step(ctx, noport); err != nil || noport.Status.Stage != cellv1.DeployFailed || !strings.Contains(noport.Status.Summary, "give the port") {
		t.Fatalf("a packer that found no port: %v %s %s", err, noport.Status.Stage, noport.Status.Summary)
	}

	// Without an agent the rules' manifest installs at once, as before.
	plain := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-plain"}, Spec: *d.Spec.DeepCopy(),
		Status: cellv1.DeployStatus{Stage: cellv1.DeployUnderstood, Detected: d.Status.Detected, Manifest: &apiextensionsv1.JSON{Raw: raw}}}
	plain.Spec.Start.Name = "plain"
	cl = fakeClient(k8s.Scheme(), plain)
	r = &DeployReconciler{Client: cl, Reader: cl, Now: time.Now}
	if _, err := r.start(ctx, plain); err != nil || plain.Status.Task != "" || plain.Status.Change != "dep-plain-r0" {
		t.Fatalf("an image without an agent: %v %s %s", err, plain.Status.Stage, plain.Status.Summary)
	}
}
