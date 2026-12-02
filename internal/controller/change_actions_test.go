package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/cell-platform/api/v1alpha1"
)

// approvedChange creates a change that an admin already approved (in a
// cell, the API records the decision in a call of its own).
func approvedChange(t *testing.T, name string, spec cellv1.ChangeRequestSpec) *cellv1.ChangeRequest {
	t.Helper()
	spec.Requester = cellv1.Requester{Kind: "Human", Name: "alice"}
	spec.Approval = cellv1.Approval{Required: true, Decision: "Approved", By: "bob"}
	cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
	if err := k8s.Create(context.Background(), cr); err != nil {
		t.Fatal(err)
	}
	return cr
}

func plainSpec(subdomain string) cellv1.AppSpec {
	return cellv1.AppSpec{
		Version: "1.0",
		Source:  cellv1.Source{Image: &cellv1.ImageSource{Repository: "example/plain"}},
		Access:  cellv1.Access{Subdomain: subdomain, Port: 80, Auth: cellv1.Auth{Mode: "none"}},
		Health:  cellv1.Health{TimeoutSeconds: 60},
		Backup:  cellv1.BackupPolicy{Schedule: "none"},
	}
}

func rawJSON(t *testing.T, v any) *apiextensionsv1.JSON {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return &apiextensionsv1.JSON{Raw: raw}
}

// Installing is a change: it waits for approval, creates the app held
// by the change, and ends with the app's first health check. A second
// install of the same name fails. Removing without deleteData keeps the
// namespace for a reinstall.
func TestInstallAndRemoveChanges(t *testing.T) {
	ctx := context.Background()
	cr := &cellv1.ChangeRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "install-inst"},
		Spec: cellv1.ChangeRequestSpec{
			App: "inst", Action: "install", Reason: "new app",
			Requester: cellv1.Requester{Kind: "Agent", Name: "ops"},
			Patch:     rawJSON(t, plainSpec("inst")),
			Approval:  cellv1.Approval{Required: true},
		},
	}
	if err := k8s.Create(ctx, cr); err != nil {
		t.Fatal(err)
	}
	changePhase(t, "install-inst", cellv1.RunWaitingForApproval)
	if err := k8s.Get(ctx, client.ObjectKey{Name: "inst"}, &cellv1.App{}); !apierrors.IsNotFound(err) {
		t.Fatalf("app installed before approval: %v", err)
	}
	eventually(t, func() error {
		_ = k8s.Get(ctx, client.ObjectKey{Name: "install-inst"}, cr)
		cr.Spec.Approval.Decision, cr.Spec.Approval.By = "Approved", "bob"
		return k8s.Update(ctx, cr)
	})
	var app cellv1.App
	eventually(t, func() error { return k8s.Get(ctx, client.ObjectKey{Name: "inst"}, &app) })
	if app.Annotations[lockKey] != "ChangeRequest/install-inst" {
		t.Errorf("app not held by its install: %v", app.Annotations)
	}

	approvedChange(t, "install-inst-again", cellv1.ChangeRequestSpec{App: "inst", Action: "install", Patch: rawJSON(t, plainSpec("inst"))})
	if again := changePhase(t, "install-inst-again", cellv1.RunFailed); !strings.Contains(again.Status.Message, "already installed") {
		t.Errorf("second install: %s", again.Status.Message)
	}

	kubelet(t, "app-inst", "inst")
	healthy.Store("inst", true)
	issued(t, "inst", "inst.cell.localhost")
	done := changePhase(t, "install-inst", cellv1.RunSucceeded)
	if done.Status.AppUID != string(app.UID) || done.Status.Backup != "none" {
		t.Errorf("install record %+v", done.Status)
	}
	eventually(t, func() error {
		_ = k8s.Get(ctx, client.ObjectKey{Name: "inst"}, &app)
		if h := app.Annotations[lockKey]; h != "" {
			return fmt.Errorf("still held by %s", h)
		}
		return nil
	})

	// A patch made against another generation of the app does not run.
	stale := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "update-inst-stale",
		Annotations: map[string]string{cellv1.AnnotationAppGeneration: strconv.FormatInt(app.Generation+1, 10)}},
		Spec: cellv1.ChangeRequestSpec{App: "inst", Action: "update", Patch: rawJSON(t, map[string]string{"version": "2.0"}),
			Requester: cellv1.Requester{Kind: "Human", Name: "alice"}, Approval: cellv1.Approval{Required: true, Decision: "Approved", By: "bob"}}}
	if err := k8s.Create(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if got := changePhase(t, "update-inst-stale", cellv1.RunFailed); !strings.Contains(got.Status.Message, "changed after") || got.Status.PreviousSpec != nil || got.Status.Backup != "" {
		t.Errorf("stale update: %s", got.Status.Message)
	}
	// Nor one made for another app under the name, at the same generation.
	_ = k8s.Get(ctx, client.ObjectKey{Name: "inst"}, &app)
	other := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "update-inst-other",
		Annotations: map[string]string{cellv1.AnnotationAppGeneration: strconv.FormatInt(app.Generation, 10), cellv1.AnnotationAppUID: "removed"}},
		Spec: cellv1.ChangeRequestSpec{App: "inst", Action: "update", Patch: rawJSON(t, map[string]string{"version": "2.0"}),
			Requester: cellv1.Requester{Kind: "Human", Name: "alice"}, Approval: cellv1.Approval{Required: true, Decision: "Approved", By: "bob"}}}
	if err := k8s.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	if got := changePhase(t, "update-inst-other", cellv1.RunFailed); !strings.Contains(got.Status.Message, "not the one") || got.Status.PreviousSpec != nil || got.Status.Backup != "" {
		t.Errorf("other app's update: %s", got.Status.Message)
	}
	// Nor does one whose snapshot an edit of the app overtook before the
	// spec was written: the edit stays.
	moved := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "update-inst-moved"},
		Spec: cellv1.ChangeRequestSpec{App: "inst", Action: "update", Patch: rawJSON(t, map[string]string{"version": "3.0"}),
			Requester: cellv1.Requester{Kind: "Human", Name: "alice"}, Approval: cellv1.Approval{Required: true}}}
	if err := k8s.Create(ctx, moved); err != nil {
		t.Fatal(err)
	}
	changePhase(t, "update-inst-moved", cellv1.RunWaitingForApproval)
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Name: "inst"}, &app); err != nil {
			return err
		}
		_ = k8s.Get(ctx, client.ObjectKey{Name: "update-inst-moved"}, moved)
		moved.Status.Backup, moved.Status.PreviousSpec, moved.Status.BaseGeneration = "none", rawJSON(t, app.Spec), app.Generation
		return k8s.Status().Update(ctx, moved)
	})
	eventually(t, func() error {
		_ = k8s.Get(ctx, client.ObjectKey{Name: "inst"}, &app)
		app.Spec.Health.TimeoutSeconds = 90
		return k8s.Update(ctx, &app)
	})
	eventually(t, func() error {
		_ = k8s.Get(ctx, client.ObjectKey{Name: "update-inst-moved"}, moved)
		moved.Spec.Approval.Decision, moved.Spec.Approval.By = "Approved", "bob"
		return k8s.Update(ctx, moved)
	})
	if got := changePhase(t, "update-inst-moved", cellv1.RunFailed); !strings.Contains(got.Status.Message, "changed after") {
		t.Errorf("overtaken update: %s", got.Status.Message)
	}
	if err := k8s.Get(ctx, client.ObjectKey{Name: "inst"}, &app); err != nil || app.Spec.Version != "1.0" || app.Spec.Health.TimeoutSeconds != 90 {
		t.Errorf("the edit was overwritten: %v %s %d", err, app.Spec.Version, app.Spec.Health.TimeoutSeconds)
	}
	// Nor one whose spec another writer made what the change would make:
	// the change does not take that edit for its own.
	equal := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "update-inst-equal"},
		Spec: cellv1.ChangeRequestSpec{App: "inst", Action: "update", Patch: rawJSON(t, map[string]string{"version": "4.0"}),
			Requester: cellv1.Requester{Kind: "Human", Name: "alice"}, Approval: cellv1.Approval{Required: true}}}
	if err := k8s.Create(ctx, equal); err != nil {
		t.Fatal(err)
	}
	changePhase(t, "update-inst-equal", cellv1.RunWaitingForApproval)
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Name: "inst"}, &app); err != nil {
			return err
		}
		_ = k8s.Get(ctx, client.ObjectKey{Name: "update-inst-equal"}, equal)
		equal.Status.Backup, equal.Status.PreviousSpec, equal.Status.BaseGeneration = "none", rawJSON(t, app.Spec), app.Generation
		return k8s.Status().Update(ctx, equal)
	})
	eventually(t, func() error {
		_ = k8s.Get(ctx, client.ObjectKey{Name: "inst"}, &app)
		app.Spec.Version = "4.0"
		return k8s.Update(ctx, &app)
	})
	eventually(t, func() error {
		_ = k8s.Get(ctx, client.ObjectKey{Name: "update-inst-equal"}, equal)
		equal.Spec.Approval.Decision, equal.Spec.Approval.By = "Approved", "bob"
		return k8s.Update(ctx, equal)
	})
	if got := changePhase(t, "update-inst-equal", cellv1.RunFailed); !strings.Contains(got.Status.Message, "changed after") {
		t.Errorf("another writer's equal spec: %s", got.Status.Message)
	}

	// An app without data is removed without a backup; its namespace stays.
	approvedChange(t, "remove-inst", cellv1.ChangeRequestSpec{App: "inst", Action: "remove", Reason: "not needed"})
	gone(t, &app)
	removed := changePhase(t, "remove-inst", cellv1.RunSucceeded)
	if !strings.Contains(removed.Status.Message, "data stays") {
		t.Errorf("removal message %q", removed.Status.Message)
	}
	var ns corev1.Namespace
	if err := k8s.Get(ctx, client.ObjectKey{Name: "app-inst"}, &ns); err != nil || !ns.DeletionTimestamp.IsZero() || ns.Labels[cellv1.LabelRetained] != "true" {
		t.Errorf("namespace not retained: %v %v", err, ns.Labels)
	}
}

// A change of a Helm value past a float's precision applies: the operator
// compares numbers as written (E-179).
func TestChangeKeepsNumbersExact(t *testing.T) {
	ctx := context.Background()
	app := &cellv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "num"},
		Spec: cellv1.AppSpec{
			Version: "1",
			Source: cellv1.Source{Helm: &cellv1.HelmSource{Repo: "https://charts.example.org", Chart: "num", Version: "1.0.0",
				Values: &apiextensionsv1.JSON{Raw: []byte(`{"n":9007199254740992}`)}}},
			Access: cellv1.Access{Subdomain: "num", Port: 80, Auth: cellv1.Auth{Mode: "none"}},
			Backup: cellv1.BackupPolicy{Schedule: "none"},
		},
	}
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	defer removeApp(t, app)
	approvedChange(t, "update-num", cellv1.ChangeRequestSpec{App: "num", Action: "update", Reason: "tune",
		Patch: &apiextensionsv1.JSON{Raw: []byte(`{"source":{"helm":{"values":{"n":9007199254740993}}}}`)}})
	completeBackup(t, "app-num", "update-num-pre", "", "snap-num")
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Name: "num"}, app); err != nil {
			return err
		}
		if got := string(app.Spec.Source.Helm.Values.Raw); !strings.Contains(got, "9007199254740993") {
			return fmt.Errorf("values %s", got)
		}
		return nil
	})

	// A whole spec writes a null, which a merge patch removes. Its own
	// app: the change above holds this one until its health check ends.
	nul := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "numnull"}, Spec: *app.Spec.DeepCopy()}
	nul.Spec.Access.Subdomain = "numnull"
	if err := k8s.Create(ctx, nul); err != nil {
		t.Fatal(err)
	}
	defer removeApp(t, nul)
	whole := nul.Spec.DeepCopy()
	whole.Source.Helm.Values = &apiextensionsv1.JSON{Raw: []byte(`{"n":1,"k":null}`)}
	raw, err := json.Marshal(whole)
	if err != nil {
		t.Fatal(err)
	}
	approvedChange(t, "update-numnull", cellv1.ChangeRequestSpec{App: "numnull", Action: "update", Reason: "tune",
		Patch: &apiextensionsv1.JSON{Raw: []byte(`{"source":{"helm":{"values":{"n":1,"k":null}}}}`)}, Replace: &apiextensionsv1.JSON{Raw: raw}})
	var cr cellv1.ChangeRequest
	if err := k8s.Get(ctx, client.ObjectKey{Name: "update-numnull"}, &cr); err != nil {
		t.Fatal(err)
	}
	base := client.MergeFrom(cr.DeepCopy())
	cr.Spec.Replace = &apiextensionsv1.JSON{Raw: []byte(`{"x":1}`)}
	if err := k8s.Patch(ctx, &cr, base); !apierrors.IsInvalid(err) {
		t.Errorf("an approved change's replace changed: %v", err)
	}
	completeBackup(t, "app-numnull", "update-numnull-pre", "", "snap-numnull")
	app = nul
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Name: "numnull"}, app); err != nil {
			return err
		}
		if got := string(app.Spec.Source.Helm.Values.Raw); !sameJSON([]byte(got), []byte(`{"n":1,"k":null}`)) {
			return fmt.Errorf("values %s", got)
		}
		return nil
	})
}

// Removing with deleteData backs the app up, removes it and then
// deletes the namespace with its data.
func TestRemoveChangeDeletesData(t *testing.T) {
	ctx := context.Background()
	app := readyDataApp(t, "purge")
	approvedChange(t, "remove-purge", cellv1.ChangeRequestSpec{App: "purge", Action: "remove", DeleteData: true})
	completeBackup(t, "app-purge", "remove-purge-pre", "pre-p", "snap-p")
	gone(t, app)
	var ns corev1.Namespace
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Name: "app-purge"}, &ns); err != nil {
			return err
		}
		if ns.DeletionTimestamp.IsZero() {
			return fmt.Errorf("namespace not being deleted")
		}
		return nil
	})
	changePhase(t, "remove-purge", cellv1.RunRunning)
	// A reinstall waits for the removal instead of adopting the data.
	approvedChange(t, "install-purge", cellv1.ChangeRequestSpec{App: "purge", Action: "install", Patch: rawJSON(t, plainSpec("purge"))})
	waiting := changePhase(t, "install-purge", cellv1.RunPending)
	if !strings.Contains(waiting.Status.Message, "remove-purge") {
		t.Errorf("install waits with %q", waiting.Status.Message)
	}
	if err := k8s.Get(ctx, client.ObjectKey{Name: "purge"}, &cellv1.App{}); !apierrors.IsNotFound(err) {
		t.Fatalf("reinstalled during the removal: %v", err)
	}
	// envtest has no namespace controller: finish the deletion by hand.
	ns.Spec.Finalizers = nil
	if err := k8s.SubResource("finalize").Update(ctx, &ns); err != nil {
		t.Fatal(err)
	}
	done := changePhase(t, "remove-purge", cellv1.RunSucceeded)
	if !strings.Contains(done.Status.Message, "data removed") || done.Status.Backup != "remove-purge-pre" {
		t.Errorf("removal record %q %q", done.Status.Message, done.Status.Backup)
	}
	var again cellv1.App
	eventually(t, func() error { return k8s.Get(ctx, client.ObjectKey{Name: "purge"}, &again) })
	changePhase(t, "install-purge", cellv1.RunRunning)
	removeApp(t, &again)
}

// An app that waits for its host is checked again like an unhealthy one, not
// after an error backoff that grows to minutes, so it takes the host over
// soon after the reservation is gone.
func TestWaitingForHostIsNoError(t *testing.T) {
	ctx := context.Background()
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "patient", UID: "patient-uid"}, Spec: plainSpec("busy")}
	config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-config"}, Data: map[string]string{"domain": "cell.test"}}
	held := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "host-busy", Labels: map[string]string{hostLabel: "holder"}}}
	r := &AppReconciler{Client: fakeClient(k8s.Scheme(), app, config, held)}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(app)})
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("reconcile: %v, requeue after %s", err, res.RequeueAfter)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(app), app); err != nil {
		t.Fatal(err)
	}
	if c := apimeta.FindStatusCondition(app.Status.Conditions, condReady); c == nil || !strings.Contains(c.Message, "taken by app holder") {
		t.Errorf("ready condition %v", c)
	}
}

// An app removed without its namespace still gives up its host, also the
// login proxy's route to it in the system namespace.
func TestRemoveWithoutNamespaceFreesHost(t *testing.T) {
	ctx := context.Background()
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "gone", Finalizers: []string{finalizer}}, Spec: plainSpec("gone")}
	outpost := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: outpostIngress(app)}}
	host := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "host-gone", Labels: map[string]string{hostLabel: "gone"}}}
	r := &AppReconciler{Client: fakeClient(k8s.Scheme(), app, outpost, host), Identity: &fakeIdentity{}}
	if _, err := r.remove(ctx, app, false); err != nil {
		t.Fatal(err)
	}
	for _, o := range []client.Object{outpost, host} {
		if err := r.Get(ctx, client.ObjectKeyFromObject(o), o); !apierrors.IsNotFound(err) {
			t.Errorf("%T %s left behind: %v", o, o.GetName(), err)
		}
	}
}

// An app never takes over a host another app has: a second app on the
// same subdomain stops before it sets anything up, an app moving onto a
// taken host stops while the other keeps it, and a reservation no cache
// shows yet (another app claimed the host a moment ago) counts too. Hosts
// are given up once the routes left them.
func TestHostCollision(t *testing.T) {
	ctx := context.Background()
	create := func(name, subdomain string) *cellv1.App {
		t.Helper()
		app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: plainSpec(subdomain)}
		if err := k8s.Create(ctx, app); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() error { return k8s.Get(ctx, client.ObjectKeyFromObject(app), app) })
		return app
	}
	// stopped waits until the app reports one of the reasons.
	stopped := func(name string, reasons ...string) {
		t.Helper()
		eventually(t, func() error {
			var a cellv1.App
			if err := k8s.Get(ctx, client.ObjectKey{Name: name}, &a); err != nil {
				return err
			}
			c := apimeta.FindStatusCondition(a.Status.Conditions, condReady)
			for _, r := range reasons {
				if c != nil && strings.Contains(c.Message, r) {
					return nil
				}
			}
			return fmt.Errorf("%s: %v", name, c)
		})
	}
	// The operator routes an app once its workload runs.
	routed := func(name string) {
		t.Helper()
		kubelet(t, Namespace(name), name)
		eventually(t, func() error {
			return k8s.Get(ctx, client.ObjectKey{Namespace: Namespace(name), Name: name}, &networkingv1.Ingress{})
		})
	}
	first := create("first", "shared")
	defer removeApp(t, first)
	routed("first")
	second := create("second", "shared")
	defer removeApp(t, second)
	stopped("second", "taken by app first", "served by app-first/first")
	if err := k8s.Get(ctx, client.ObjectKey{Name: Namespace("second")}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Errorf("second app set up on a taken host: %v", err)
	}

	third := create("third", "third")
	defer removeApp(t, third)
	routed("third")
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(first), first); err != nil {
			return err
		}
		first.Spec.Access.Subdomain = "third"
		return k8s.Update(ctx, first)
	})
	stopped("first", "taken by app third", "served by app-third/third")
	var a cellv1.App
	if err := k8s.Get(ctx, client.ObjectKey{Name: "third"}, &a); err != nil {
		t.Fatal(err)
	}
	if c := apimeta.FindStatusCondition(a.Status.Conditions, condReady); c != nil && strings.Contains(c.Message, "taken") {
		t.Errorf("the serving app lost its host: %s", c.Message)
	}

	reserved := func(subdomain string) string {
		var cm corev1.ConfigMap
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "host-" + subdomain}, &cm); err != nil {
			return ""
		}
		return cm.Labels[hostLabel]
	}
	// A route outside the cell's apps keeps its host too.
	var ing networkingv1.Ingress
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: Namespace("first"), Name: "first"}, &ing); err != nil {
		t.Fatal(err)
	}
	manual := ing.DeepCopy()
	manual.ObjectMeta = metav1.ObjectMeta{Namespace: "default", Name: "manual"}
	manual.Spec.Rules[0].Host = strings.Replace(ing.Spec.Rules[0].Host, "shared.", "manual.", 1)
	manual.Spec.TLS = nil
	if err := k8s.Create(ctx, manual); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = k8s.Delete(ctx, manual) }()
	byHand := create("byhand", "manual")
	defer removeApp(t, byHand)
	stopped("byhand", "served by default/manual")
	if o := reserved("manual"); o != "" {
		t.Errorf("host served by another route reserved by %s", o)
	}

	ghost := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "host-racy", Labels: map[string]string{hostLabel: "ghost"}}}
	if err := k8s.Create(ctx, ghost); err != nil {
		t.Fatal(err)
	}
	late := create("late", "racy")
	defer removeApp(t, late)
	stopped("late", "taken by app ghost")

	// Moving to a free host gives up the old one once the route moved.
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(first), first); err != nil {
			return err
		}
		first.Spec.Access.Subdomain = "fresh"
		return k8s.Update(ctx, first)
	})
	eventually(t, func() error {
		var ing networkingv1.Ingress
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: Namespace("first"), Name: "first"}, &ing); err != nil {
			return err
		}
		if h := ing.Spec.Rules[0].Host; !strings.HasPrefix(h, "fresh.") {
			return fmt.Errorf("first still routes %s", h)
		}
		// The app that waited for the host takes it over.
		if o := reserved("shared"); o != "second" {
			return fmt.Errorf("shared reserved by %q", o)
		}
		return nil
	})
	if o := reserved("fresh"); o != "first" {
		t.Errorf("fresh reserved by %q", o)
	}
	// The reservation belongs to the App: the garbage collector removes it
	// with the App even if the operator's cache misses it on removal.
	var cm corev1.ConfigMap
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "host-fresh"}, &cm); err != nil {
		t.Fatal(err)
	}
	if refs := cm.OwnerReferences; len(refs) != 1 || refs[0].UID != first.UID || refs[0].Kind != "App" {
		t.Errorf("reservation owners %v", refs)
	}
	// A reservation an earlier installation of the name left behind (the
	// garbage collector has not removed it yet) is not taken over.
	stale := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "host-again", Labels: map[string]string{hostLabel: "again"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "cell.internal/v1alpha1", Kind: "App", Name: "again", UID: "gone-uid"}}}}
	if err := k8s.Create(ctx, stale); err != nil {
		t.Fatal(err)
	}
	again := create("again", "again")
	defer removeApp(t, again)
	stopped("again", "earlier installation of again")
	removeApp(t, third)
	if o := reserved("third"); o != "" {
		t.Errorf("a removed app keeps its host: %s", o)
	}
}

// A running install whose app the cache does not show yet keeps waiting
// for its health check: it neither ends as a removal nor without a check.
func TestInstallWaitsForCache(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "install-late", Finalizers: []string{changeFinalizer}},
		Spec: cellv1.ChangeRequestSpec{App: "late", Action: "install", Patch: rawJSON(t, plainSpec("late"))},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRunning, Backup: "none", AppUID: "uid-late",
			AppliedGeneration: 1, AppliedAt: ptr(metav1.NewTime(start))}}
	c := fakeClient(k8s.Scheme(), cr)
	now := start
	r := &ChangeReconciler{Client: c, Now: func() time.Time { return now }}
	step := func() *cellv1.ChangeRequest {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cr)}); err != nil {
			t.Fatal(err)
		}
		var got cellv1.ChangeRequest
		if err := c.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
			t.Fatal(err)
		}
		return &got
	}
	if got := step(); got.Status.Phase != cellv1.RunRunning {
		t.Fatalf("install before the cache shows its app: %s %q", got.Status.Phase, got.Status.Message)
	}
	now = start.Add(2 * time.Minute)
	if got := step(); got.Status.Phase != cellv1.RunFailed || !strings.Contains(got.Status.Message, "disappeared") {
		t.Fatalf("install whose app stays gone: %s %q", got.Status.Phase, got.Status.Message)
	}
}

// adoptBeforeDelete plays a reinstall that adopts the retained namespace
// between the purge's check and its delete.
type adoptBeforeDelete struct {
	client.Client
	adopt func()
}

func (c adoptBeforeDelete) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	c.adopt()
	return c.Client.Delete(ctx, obj, opts...)
}

// A purge never deletes a namespace that a reinstall (by any path) adopted
// after the purge checked it.
func TestDeleteDataYieldsToReinstall(t *testing.T) {
	ctx := context.Background()
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "race"}}
	operator := &AppReconciler{Client: k8s}
	if _, err := operator.apply(ctx, namespaceObj(app, true)); err != nil {
		t.Fatal(err)
	}
	r := &ChangeReconciler{Client: adoptBeforeDelete{Client: k8s, adopt: func() {
		if _, err := operator.apply(ctx, namespaceObj(app, false)); err != nil {
			t.Error(err)
		}
	}}}
	cr := &cellv1.ChangeRequest{Spec: cellv1.ChangeRequestSpec{App: "race", Action: "remove", DeleteData: true}}
	set := func(phase cellv1.RunPhase, msg string, _ time.Duration) (ctrl.Result, error) {
		return ctrl.Result{}, nil
	}
	end := func(phase cellv1.RunPhase, msg string) (ctrl.Result, error) {
		t.Errorf("ended %s: %s", phase, msg)
		return ctrl.Result{}, nil
	}
	if _, err := r.deleteData(ctx, cr, set, end); !apierrors.IsConflict(err) {
		t.Fatalf("delete despite adoption: %v", err)
	}
	var ns corev1.Namespace
	if err := k8s.Get(ctx, client.ObjectKey{Name: "app-race"}, &ns); err != nil || !ns.DeletionTimestamp.IsZero() {
		t.Fatalf("adopted namespace deleted: %v", err)
	}
}

// A restore whose app does not become healthy again ends after the app's
// health timeout instead of holding the app forever.
func TestRestoreChangeEndsWhenUnhealthy(t *testing.T) {
	ctx := context.Background()
	app := readyDataApp(t, "sick")
	defer removeApp(t, app)
	keep := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "sick-keep"}, Spec: cellv1.BackupSpec{App: "sick", Reason: "manual"}}
	if err := k8s.Create(ctx, keep); err != nil {
		t.Fatal(err)
	}
	completeBackup(t, "app-sick", "sick-keep", "keep-s", "snap-s")
	approvedChange(t, "restore-sick", cellv1.ChangeRequestSpec{App: "sick", Action: "restore", Backup: "sick-keep"})
	completeBackup(t, "app-sick", "restore-sick-pre", "pre-s", "snap-pre-s")
	// Play a restore that finished while the app stays down.
	healthy.Store("sick", false)
	eventually(t, func() error {
		var rs cellv1.Restore
		if err := k8s.Get(ctx, client.ObjectKey{Name: "restore-sick-restore"}, &rs); err != nil {
			return err
		}
		// The restore has taken the app down; before that, the app's last
		// health check still reads ready.
		var a cellv1.App
		if err := k8s.Get(ctx, client.ObjectKey{Name: "sick"}, &a); err != nil {
			return err
		}
		if rs.Status.Phase != cellv1.RunRunning || !apimeta.IsStatusConditionFalse(a.Status.Conditions, "Ready") {
			return fmt.Errorf("restore %s, app ready %v", rs.Status.Phase, apimeta.FindStatusCondition(a.Status.Conditions, "Ready"))
		}
		rs.Status.Phase, rs.Status.CompletedAt = cellv1.RunCompleted, ptr(metav1.Now())
		return k8s.Status().Update(ctx, &rs)
	})
	changePhase(t, "restore-sick", cellv1.RunRunning)
	skew.Store(int64(2 * time.Minute)) // past the app's health timeout
	defer skew.Store(0)
	failed := changePhase(t, "restore-sick", cellv1.RunFailed)
	if !strings.Contains(failed.Status.Message, "not healthy after") || !strings.Contains(failed.Status.Message, "restore-sick-pre") {
		t.Errorf("change log %q", failed.Status.Message)
	}
	eventually(t, func() error {
		var a cellv1.App
		_ = k8s.Get(ctx, client.ObjectKey{Name: "sick"}, &a)
		if h := a.Annotations[lockKey]; h != "" {
			return fmt.Errorf("still held by %s", h)
		}
		return nil
	})
}

// A restore is a change: the current state is backed up first, then
// the named backup comes back under the change's hold.
func TestRestoreChange(t *testing.T) {
	ctx := context.Background()
	app := readyDataApp(t, "vault")
	defer removeApp(t, app)
	keep := &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: "vault-keep"}, Spec: cellv1.BackupSpec{App: "vault", Reason: "manual"}}
	if err := k8s.Create(ctx, keep); err != nil {
		t.Fatal(err)
	}
	completeBackup(t, "app-vault", "vault-keep", "keep-1", "snap-keep")

	approvedChange(t, "restore-vault", cellv1.ChangeRequestSpec{App: "vault", Action: "restore", Backup: "vault-keep"})
	completeBackup(t, "app-vault", "restore-vault-pre", "pre-v", "snap-pre")
	var rs cellv1.Restore
	eventually(t, func() error { return k8s.Get(ctx, client.ObjectKey{Name: "restore-vault-restore"}, &rs) })
	if rs.Spec.Change != "restore-vault" || rs.Spec.Backup != "vault-keep" {
		t.Errorf("restore %+v", rs.Spec)
	}
	phase(t, "vault", cellv1.PhaseRestoring)
	eventually(t, func() error {
		var d appsv1.Deployment
		_ = k8s.Get(ctx, client.ObjectKey{Namespace: "app-vault", Name: "vault"}, &d)
		if d.Spec.Replicas == nil || *d.Spec.Replicas != 0 {
			return fmt.Errorf("app not stopped for restore")
		}
		return nil
	})
	job := completeJob(t, "app-vault", jobName("restore", "restore-vault-restore"), "[]")
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "SNAPSHOT" && e.Value != "snap-keep" {
			t.Errorf("restores snapshot %s, want snap-keep", e.Value)
		}
	}
	var recovered *unstructured.Unstructured
	eventually(t, func() error {
		c, err := get(ctx, gvkCluster, "app-vault", "db")
		if err != nil {
			return err
		}
		_ = k8s.Get(ctx, client.ObjectKey{Name: "restore-vault-restore"}, &rs)
		if c.GetAnnotations()[restoreAnnotation] != string(rs.UID) {
			return fmt.Errorf("database not recreated yet")
		}
		recovered = c
		return nil
	})
	setReady(t, recovered)
	eventually(t, func() error {
		var d appsv1.Deployment
		_ = k8s.Get(ctx, client.ObjectKey{Namespace: "app-vault", Name: "vault"}, &d)
		if d.Spec.Replicas == nil || *d.Spec.Replicas != 1 {
			return fmt.Errorf("app not started again")
		}
		return nil
	})
	kubelet(t, "app-vault", "vault")
	done := changePhase(t, "restore-vault", cellv1.RunSucceeded)
	if !strings.Contains(done.Status.Message, "vault-keep restored") {
		t.Errorf("change log %q", done.Status.Message)
	}
	phase(t, "vault", cellv1.PhaseReady)
}

// Only listed groups may use an app; a group the identity does not
// know keeps the app from becoming ready.
func TestAccessGroups(t *testing.T) {
	ctx := context.Background()
	spec := plainSpec("crew")
	spec.Access.Auth.Mode = "oidc"
	spec.Access.Groups = []string{"staff"}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "crew"}, Spec: spec}
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	defer removeApp(t, app)
	eventually(t, func() error {
		ident.mu.Lock()
		defer ident.mu.Unlock()
		if got := ident.access["crew"]; !slices.Equal(got, []string{"staff"}) {
			return fmt.Errorf("access %v", got)
		}
		return nil
	})
	eventually(t, func() error {
		_ = k8s.Get(ctx, client.ObjectKey{Name: "crew"}, app)
		app.Spec.Access.Groups = []string{"missing"}
		return k8s.Update(ctx, app)
	})
	eventually(t, func() error {
		_ = k8s.Get(ctx, client.ObjectKey{Name: "crew"}, app)
		c := apimeta.FindStatusCondition(app.Status.Conditions, condReady)
		if c == nil || !strings.Contains(c.Message, `group "missing"`) {
			return fmt.Errorf("ready condition %+v", c)
		}
		return nil
	})

	err := k8s.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "cell-api"}, Spec: plainSpec("cellapi")})
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "belong to the platform") {
		t.Errorf("app named like the platform's own clients: %v", err)
	}
	for _, sub := range []string{"auth", "console"} {
		err = k8s.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "fake-" + sub}, Spec: plainSpec(sub)})
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "belong to the cell") {
			t.Errorf("app on the cell's subdomain %s: %v", sub, err)
		}
	}

	noLogin := plainSpec("open")
	noLogin.Access.Groups = []string{"staff"}
	err = k8s.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "open"}, Spec: noLogin})
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "groups need a login") {
		t.Errorf("groups without login: %v", err)
	}
}

// The API server rejects actions with the wrong fields.
func TestChangeActionValidation(t *testing.T) {
	ctx := context.Background()
	for name, spec := range map[string]cellv1.ChangeRequestSpec{
		"install-without-spec":   {Action: "install"},
		"update-without-patch":   {},
		"restore-without-backup": {Action: "restore"},
		"restore-latest":         {Action: "restore", Backup: "latest"},
		"update-with-backup":     {Patch: rawJSON(t, map[string]string{"version": "2"}), Backup: "b"},
		"install-deletes-data":   {Action: "install", Patch: rawJSON(t, plainSpec("x")), DeleteData: true},
		"restart-with-patch":     {Action: "restart", Patch: rawJSON(t, map[string]string{"version": "2"})},
		"restart-with-backup":    {Action: "restart", Backup: "b"},
		"remove-with-checks":     {Action: "remove", Checks: []cellv1.Check{{Kind: "noRestarts", For: 60}}},
		"restarts-with-max":      {Action: "restart", Checks: []cellv1.Check{{Kind: "noRestarts", Max: 1, For: 60}}},
		"memory-without-max":     {Action: "restart", Checks: []cellv1.Check{{Kind: "memoryBelow", For: 60}}},
		"check-too-short":        {Action: "restart", Checks: []cellv1.Check{{Kind: "noRestarts", For: 59}}},
		"check-partial-minute":   {Action: "restart", Checks: []cellv1.Check{{Kind: "cpuBelow", Max: 500, For: 119}}},
		"check-unknown":          {Action: "restart", Checks: []cellv1.Check{{Kind: "diskBelow", Max: 1, For: 60}}},
	} {
		spec.App, spec.Requester = "x", cellv1.Requester{Kind: "Human", Name: "alice"}
		err := k8s.Create(ctx, &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec})
		if !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	cr := &cellv1.ChangeRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "action-fixed"},
		Spec: cellv1.ChangeRequestSpec{App: "nothing", Action: "remove", Requester: cellv1.Requester{Kind: "Human", Name: "alice"},
			Approval: cellv1.Approval{Required: true}},
	}
	if err := k8s.Create(ctx, cr); err != nil {
		t.Fatal(err)
	}
	// The operator may update the request meanwhile: retry on the newest one.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(cr), cr); err != nil {
			return err
		}
		cr.Spec.Action, cr.Spec.Backup = "restore", "b1"
		return k8s.Update(ctx, cr)
	})
	if !apierrors.IsInvalid(err) {
		t.Errorf("action changed: %v", err)
	}
	// What a change must show is part of what the admin approved.
	checked := &cellv1.ChangeRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "checks-fixed"},
		Spec: cellv1.ChangeRequestSpec{App: "nothing", Action: "restart", Requester: cellv1.Requester{Kind: "Human", Name: "alice"},
			Approval: cellv1.Approval{Required: true}, Checks: []cellv1.Check{{Kind: "memoryBelow", Max: 1 << 20, For: 60}}},
	}
	if err := k8s.Create(ctx, checked); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(){
		"loosened": func() { checked.Spec.Checks[0].Max = 1 << 30 },
		"dropped":  func() { checked.Spec.Checks = nil },
		"added":    func() { checked.Spec.Checks = append(checked.Spec.Checks, cellv1.Check{Kind: "noRestarts", For: 60}) },
	} {
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(checked), checked); err != nil {
				return err
			}
			change()
			return k8s.Update(ctx, checked)
		})
		if !apierrors.IsInvalid(err) {
			t.Errorf("checks %s: %v", name, err)
		}
	}
}

// A manager's approval holds for the apps of their departments: when the
// change starts, its app, as it is and as the change makes it, must still be
// one of them. One that left them fails unstarted, holding nothing, with the
// approval as the manager wrote it; one that changed otherwise starts.
func TestApprovalWithinScope(t *testing.T) {
	ctx := context.Background()
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "scoped"}, Spec: cellv1.AppSpec{
		Version: "1.0",
		Source:  cellv1.Source{Image: &cellv1.ImageSource{Repository: "traefik/whoami"}},
		Access:  cellv1.Access{Subdomain: "scoped", Port: 80, Groups: []string{"sales"}, Auth: cellv1.Auth{Mode: "proxy"}},
	}}
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	defer removeApp(t, app)
	update := func(f func(*cellv1.App)) {
		t.Helper()
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var a cellv1.App
			if err := k8s.Get(ctx, client.ObjectKey{Name: "scoped"}, &a); err != nil {
				return err
			}
			f(&a)
			return k8s.Update(ctx, &a)
		}); err != nil {
			t.Fatal(err)
		}
	}
	approved := func(name, action, patch string, uid types.UID, scope ...string) *cellv1.ChangeRequest {
		t.Helper()
		cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cellv1.ChangeRequestSpec{
			App: "scoped", Action: action, Requester: cellv1.Requester{Kind: "Agent", Name: "ops"},
			Approval: cellv1.Approval{Required: true, Decision: "Approved", By: "lena", Scope: scope, AppUID: string(uid)}}}
		if patch != "" {
			cr.Spec.Patch = &apiextensionsv1.JSON{Raw: []byte(patch)}
		}
		if err := k8s.Create(ctx, cr); err != nil {
			t.Fatal(err)
		}
		return cr
	}
	refused := func(cr *cellv1.ChangeRequest, why string) {
		t.Helper()
		done := changePhase(t, cr.Name, cellv1.RunFailed)
		if !strings.Contains(done.Status.Message, why) || done.Status.StartedAt != nil || done.Status.FinishedAt == nil {
			t.Errorf("%s: %+v", cr.Name, done.Status)
		}
		if done.Spec.Approval.Decision != "Approved" || !slices.Equal(done.Spec.Approval.Scope, cr.Spec.Approval.Scope) || done.Spec.Approval.AppUID != cr.Spec.Approval.AppUID {
			t.Errorf("%s: approval changed to %+v", cr.Name, done.Spec.Approval)
		}
		eventually(t, func() error {
			var a cellv1.App
			if err := k8s.Get(ctx, client.ObjectKey{Name: "scoped"}, &a); err != nil {
				return err
			}
			if h := a.Annotations[lockKey]; h != "" {
				return fmt.Errorf("still held by %s", h)
			}
			return nil
		})
	}
	const outside = "no longer open only to the departments of lena"
	refused(approved("scoped-other", "restart", "", app.UID, "finance"), outside)
	refused(approved("scoped-widen", "update", `{"access":{"groups":["sales","finance"]}}`, app.UID, "sales"), outside)
	update(func(a *cellv1.App) { a.Spec.Version = "1.1" })
	approved("scoped-in", "restart", "", app.UID, "sales", "sales-east")
	eventually(t, func() error {
		var cr cellv1.ChangeRequest
		if err := k8s.Get(ctx, client.ObjectKey{Name: "scoped-in"}, &cr); err != nil {
			return err
		}
		if cr.Status.StartedAt == nil {
			return fmt.Errorf("not started: %+v", cr.Status)
		}
		return nil
	})

	// Removed and installed again under its name, open to the same
	// department, it is another app than the one decided on.
	decided := app.UID
	removeApp(t, app)
	again := app.DeepCopy()
	again.ObjectMeta = metav1.ObjectMeta{Name: "scoped"}
	if err := k8s.Create(ctx, again); err != nil {
		t.Fatal(err)
	}
	if again.UID == decided {
		t.Fatal("the app kept its UID")
	}
	refused(approved("scoped-replaced", "restart", "", decided, "sales"), "was installed again after lena approved")

	// An admin's approval pins nothing; a deploy's update still changes
	// only the app the deploy pins (E-179).
	dep := &cellv1.Deploy{ObjectMeta: metav1.ObjectMeta{Name: "dep-scoped"}, Spec: cellv1.DeploySpec{
		Input: cellv1.DeployInput{Kind: "image", URL: "ghcr.io/o/scoped"}, Cancelled: true, CancelledBy: "admin", Requester: cellv1.Requester{Kind: "Human", Name: "admin"},
		Start: &cellv1.DeployStart{By: "admin", At: metav1.Now(), Name: "scoped", Mode: "company", AppUID: string(decided)}}}
	if err := k8s.Create(ctx, dep); err != nil {
		t.Fatal(err)
	}
	// Cancelled first: a deploy that ended takes back no change.
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
			return err
		}
		if dep.Status.Stage != cellv1.DeployCancelled {
			return fmt.Errorf("deploy %s", dep.Status.Stage)
		}
		return nil
	})
	pinned := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "dep-scoped-r0", Labels: map[string]string{cellv1.LabelDeploy: "dep-scoped"}},
		Spec: cellv1.ChangeRequestSpec{App: "scoped", Action: "update", Patch: &apiextensionsv1.JSON{Raw: []byte(`{"version":"2"}`)},
			Requester: cellv1.Requester{Kind: "Human", Name: "admin"}, Approval: cellv1.Approval{Required: true, Decision: "Approved", By: "admin"}}}
	if err := k8s.Create(ctx, pinned); err != nil {
		t.Fatal(err)
	}
	refused(pinned, "is not the one deploy dep-scoped updates")
}

// A restart is a change without backup or rollback: every Deployment and
// StatefulSet of the app gets a new restartedAt in its pod template, and
// the change ends once all of them rolled out and the app is healthy. One
// that does not roll out in time fails the change.
func TestRestartChange(t *testing.T) {
	ctx := context.Background()
	app := readyDataApp(t, "spin")
	defer removeApp(t, app)
	labels := map[string]string{"app": "spin-cache"}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "app-spin", Name: "spin-cache"},
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "cache", Image: "example/cache"}}},
			},
		},
	}
	if err := k8s.Create(ctx, sts); err != nil {
		t.Fatal(err)
	}
	// Plays the StatefulSet controller: every pod on the newest template.
	rollStatefulSet := func() {
		t.Helper()
		eventually(t, func() error {
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(sts), sts); err != nil {
				return err
			}
			rev := fmt.Sprint("r", sts.Generation)
			sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1,
				AvailableReplicas: 1, CurrentRevision: rev, UpdateRevision: rev}
			return k8s.Status().Update(ctx, sts)
		})
	}
	rollStatefulSet()
	mark := func(obj client.Object, template *corev1.PodTemplateSpec, not string) string {
		t.Helper()
		var at string
		eventually(t, func() error {
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
				return err
			}
			if at = template.Annotations[restartedAt]; at == "" || at == not {
				return fmt.Errorf("%s not restarted", obj.GetName())
			}
			return nil
		})
		return at
	}

	approvedChange(t, "restart-spin", cellv1.ChangeRequestSpec{App: "spin", Action: "restart", Reason: "hangs", Risk: "low"})
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "app-spin", Name: "spin"}}
	first := mark(d, &d.Spec.Template, "")
	gen := d.Generation
	if mark(sts, &sts.Spec.Template, "") != first {
		t.Errorf("workloads restarted with different marks")
	}
	// The new pods are not there yet: the change waits for them.
	running := changePhase(t, "restart-spin", cellv1.RunRunning)
	if running.Status.Backup != "none" || running.Status.AppliedAt == nil {
		t.Errorf("restart record %+v", running.Status)
	}
	time.Sleep(2 * time.Second)
	changePhase(t, "restart-spin", cellv1.RunRunning)
	kubelet(t, "app-spin", "spin")
	rollStatefulSet()
	done := changePhase(t, "restart-spin", cellv1.RunSucceeded)
	if !strings.Contains(done.Status.Message, "restarted") || done.Status.AppliedGeneration != 0 || done.Status.PreviousSpec != nil {
		t.Errorf("change log %+v", done.Status)
	}
	if err := k8s.Get(ctx, client.ObjectKey{Name: "restart-spin-pre"}, &cellv1.Backup{}); !apierrors.IsNotFound(err) {
		t.Errorf("restart backed up: %v", err)
	}
	// The operator applied the app again to see it healthy; the mark
	// stayed, so the template never changed once more.
	if got := mark(d, &d.Spec.Template, ""); got != first || d.Generation != gen {
		t.Errorf("restartedAt %q at generation %d, want %q at %d", got, d.Generation, first, gen)
	}
	eventually(t, func() error {
		var a cellv1.App
		_ = k8s.Get(ctx, client.ObjectKey{Name: "spin"}, &a)
		if h := a.Annotations[lockKey]; h != "" {
			return fmt.Errorf("still held by %s", h)
		}
		return nil
	})

	// A second restart: the Deployment's new pods come up and pass the health
	// check, then the app breaks before the StatefulSet's pods are there. The
	// Ready condition from before they rolled out does not count, so the
	// change fails, with nothing to undo.
	ready := func(want metav1.ConditionStatus) {
		t.Helper()
		eventually(t, func() error {
			var a cellv1.App
			if err := k8s.Get(ctx, client.ObjectKey{Name: "spin"}, &a); err != nil {
				return err
			}
			if c := apimeta.FindStatusCondition(a.Status.Conditions, condReady); c == nil || c.Status != want {
				return fmt.Errorf("ready %+v, want %s", c, want)
			}
			return nil
		})
	}
	approvedChange(t, "restart-spin-again", cellv1.ChangeRequestSpec{App: "spin", Action: "restart"})
	mark(d, &d.Spec.Template, first)
	mark(sts, &sts.Spec.Template, first)
	ready(metav1.ConditionFalse) // the Deployment rolls out
	kubelet(t, "app-spin", "spin")
	ready(metav1.ConditionTrue)
	healthy.Store("spin", false)
	defer healthy.Store("spin", true)
	rollStatefulSet()
	eventually(t, func() error {
		var cr cellv1.ChangeRequest
		if err := k8s.Get(ctx, client.ObjectKey{Name: "restart-spin-again"}, &cr); err != nil {
			return err
		}
		if cr.Status.RolledOutAt == nil {
			return fmt.Errorf("not rolled out: %+v", cr.Status)
		}
		return nil
	})
	ready(metav1.ConditionFalse)
	time.Sleep(2 * time.Second)
	changePhase(t, "restart-spin-again", cellv1.RunRunning)
	skew.Store(int64(2 * time.Minute)) // past the app's health timeout
	defer skew.Store(0)
	failed := changePhase(t, "restart-spin-again", cellv1.RunFailed)
	if !strings.Contains(failed.Status.Message, "health check") || !strings.Contains(failed.Status.Message, "nothing to roll back") {
		t.Errorf("change log %q", failed.Status.Message)
	}
	skew.Store(0)
}

// An install counts as running before it creates its app: a deploy that
// takes the change back as it read it while it waited then fails, so no
// app stays behind a deleted change.
func TestInstallStartsBeforeItsApp(t *testing.T) {
	ctx := context.Background()
	cr := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "install-memo", Finalizers: []string{changeFinalizer}},
		Spec: cellv1.ChangeRequestSpec{App: "memo", Action: actionInstall, Patch: rawJSON(t, plainSpec("memo")),
			Approval: cellv1.Approval{Required: true, Decision: "Approved", By: "admin"}}}
	c := fakeClient(k8s.Scheme(), cr)
	r := &ChangeReconciler{Client: c}
	var waited cellv1.ChangeRequest
	if err := c.Get(ctx, client.ObjectKeyFromObject(cr), &waited); err != nil {
		t.Fatal(err)
	}
	step := func() *cellv1.ChangeRequest {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cr)}); err != nil {
			t.Fatal(err)
		}
		var got cellv1.ChangeRequest
		if err := c.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
			t.Fatal(err)
		}
		return &got
	}
	if got := step(); got.Status.Phase != cellv1.RunRunning || got.Status.AppliedAt != nil {
		t.Fatalf("first pass: %s %q", got.Status.Phase, got.Status.Message)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "memo"}, &cellv1.App{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the app exists before the change is running: %v", err)
	}
	err := c.Delete(ctx, &waited, client.Preconditions{UID: &waited.UID, ResourceVersion: &waited.ResourceVersion})
	if !apierrors.IsConflict(err) {
		t.Fatalf("deleting the change as it waited: %v, want a conflict", err)
	}
	if got := step(); got.Status.AppliedAt == nil {
		t.Fatalf("second pass: %s %q", got.Status.Phase, got.Status.Message)
	}
	var app cellv1.App
	if err := c.Get(ctx, client.ObjectKey{Name: "memo"}, &app); err != nil || app.Annotations[lockKey] != "ChangeRequest/install-memo" {
		t.Fatalf("app after the second pass: %v %v", err, app.Annotations)
	}
}
