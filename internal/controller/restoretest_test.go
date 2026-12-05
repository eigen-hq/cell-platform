package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/health"
)

// Each app's newest backup comes back as a copy once a week, one at a
// time and not while a disk fills; the result goes to the app and the copy
// goes (E-275).
func TestRestoreTester(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	app := func(name string, tested time.Duration) *cellv1.App {
		a := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: cellv1.AppSpec{Needs: cellv1.Needs{Volumes: []cellv1.Volume{{Name: "data", Size: resource.MustParse("1Gi")}}}}}
		a.Status.Phase = cellv1.PhaseReady
		if tested > 0 {
			a.Status.RestoreTest = &cellv1.RestoreTest{At: metav1.NewTime(now.Add(-tested)), Passed: true}
		}
		return a
	}
	done := func(name, app string) *cellv1.Backup {
		at := metav1.NewTime(now.Add(-time.Hour))
		return &cellv1.Backup{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cellv1.BackupSpec{App: app},
			Status: cellv1.BackupStatus{Phase: cellv1.RunCompleted, CompletedAt: &at}}
	}
	status := func(findings ...health.Finding) *corev1.ConfigMap {
		raw, _ := json.Marshal(health.Status{State: health.StateOK, Checked: now, Findings: findings})
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: health.ConfigMap}, Data: map[string]string{health.Key: string(raw)}}
	}
	disk := health.Finding{Result: health.Result{ID: "disk/m1", Severity: health.Warn}}
	cm := status(disk)
	c := fakeClient(k8s.Scheme(), app("crm", 0), app("wiki", 2*24*time.Hour), app("notes", 10*24*time.Hour),
		done("crm-1", "crm"), done("wiki-1", "wiki"), done("notes-1", "notes"), cm)
	tester := &RestoreTester{Client: c, Reader: c, Now: func() time.Time { return now }}
	copies := func() []cellv1.App {
		t.Helper()
		var list cellv1.AppList
		if err := c.List(ctx, &list); err != nil {
			t.Fatal(err)
		}
		var out []cellv1.App
		for _, a := range list.Items {
			if a.Labels[cellv1.LabelRestoreTest] != "" {
				out = append(out, a)
			}
		}
		return out
	}
	test := func() {
		t.Helper()
		if err := tester.Test(ctx); err != nil {
			t.Fatal(err)
		}
	}
	test()
	if len(copies()) != 0 {
		t.Fatal("started while a disk fills")
	}
	fresh := status()
	cm.Data = fresh.Data
	if err := c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	test()
	test()
	cs := copies()
	if len(cs) != 1 || cs[0].Name != "crm-rtest" || cs[0].Spec.CopyOf == nil || cs[0].Spec.CopyOf.Backup != "crm-1" ||
		cs[0].Spec.Access.Subdomain != "crm-rtest" || cs[0].Labels[cellv1.LabelRestoreTest] != "crm" {
		t.Fatalf("the never tested app first, once: %+v", cs)
	}

	// The copy comes up: the app has passed, the copy goes.
	cs[0].Status.Phase = cellv1.PhaseReady
	if err := c.Status().Update(ctx, &cs[0]); err != nil {
		t.Fatal(err)
	}
	test()
	var crm cellv1.App
	if err := c.Get(ctx, client.ObjectKey{Name: "crm"}, &crm); err != nil || crm.Status.RestoreTest == nil || !crm.Status.RestoreTest.Passed ||
		crm.Status.RestoreTest.Backup != "crm-1" || len(copies()) != 0 {
		t.Fatalf("passed: %v %+v %d", err, crm.Status.RestoreTest, len(copies()))
	}

	// The next is the one tested longest ago; it does not come up in an hour.
	test()
	if cs = copies(); len(cs) != 1 || cs[0].Name != "notes-rtest" {
		t.Fatalf("next: %+v", cs)
	}
	tester.Now = func() time.Time { return now.Add(2 * time.Hour) }
	test()
	var notes cellv1.App
	if err := c.Get(ctx, client.ObjectKey{Name: "notes"}, &notes); err != nil || notes.Status.RestoreTest == nil || notes.Status.RestoreTest.Passed ||
		len(copies()) != 0 {
		t.Fatalf("failed: %v %+v", err, notes.Status.RestoreTest)
	}
}
