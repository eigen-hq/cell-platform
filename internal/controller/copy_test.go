package controller

import (
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// A copy starts with its original's generated secrets and fills itself
// from the backup it names by a restore of its own, which goes with it
// (E-318). Its copyOf never changes.
func TestCopyOfApp(t *testing.T) {
	ctx := context.Background()
	orig := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-abacus"}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app-abacus", Name: "secret-key"}, Data: map[string][]byte{"password": []byte("the-original-key")}}
	spec := cellv1.AppSpec{
		Version: "1.0",
		Source:  cellv1.Source{Image: &cellv1.ImageSource{Repository: "example/abacus"}},
		Needs:   cellv1.Needs{Volumes: []cellv1.Volume{{Name: "data", Size: resource.MustParse("1Gi"), MountPath: "/data"}}, Secrets: []string{"key"}},
		Access:  cellv1.Access{Subdomain: "abacus", Port: 8080, Auth: cellv1.Auth{Mode: "none"}},
		Backup:  cellv1.BackupPolicy{Schedule: "none"},
	}
	original := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "abacus"}, Spec: spec}
	for _, o := range []client.Object{orig, secret, original} {
		if err := k8s.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { removeApp(t, original) })
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "abacus-copy"}, Spec: *spec.DeepCopy()}
	app.Spec.CopyOf = &cellv1.CopyOf{App: "abacus", Backup: "abacus-1"}
	app.Spec.Access.Subdomain = "abacus-copy"
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeApp(t, app) })

	eventually(t, func() error {
		var s corev1.Secret
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-abacus-copy", Name: "secret-key"}, &s); err != nil {
			var a cellv1.App
			_ = k8s.Get(ctx, client.ObjectKeyFromObject(app), &a)
			return fmt.Errorf("%v; app %s %+v", err, a.Status.Phase, a.Status.Conditions)
		}
		if string(s.Data["password"]) != "the-original-key" {
			return fmt.Errorf("copy's secret %q", s.Data["password"])
		}
		return nil
	})
	eventually(t, func() error {
		var list cellv1.RestoreList
		if err := k8s.List(ctx, &list); err != nil {
			return err
		}
		for _, rs := range list.Items {
			if rs.Spec.App == app.Name {
				if rs.Spec.Backup != "abacus-1" || len(rs.OwnerReferences) != 1 || rs.OwnerReferences[0].Name != app.Name {
					return fmt.Errorf("restore %+v %v", rs.Spec, rs.OwnerReferences)
				}
				return nil
			}
		}
		return fmt.Errorf("no restore of the copy yet")
	})
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(app), app); err != nil {
		t.Fatal(err)
	}
	app.Spec.CopyOf.App = "other"
	if err := k8s.Update(ctx, app); err == nil {
		t.Error("copyOf changed")
	}
}
