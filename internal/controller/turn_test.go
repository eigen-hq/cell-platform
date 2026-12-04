package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// An app that needs TURN waits for the cell's TURN server, then gets a
// copy of its secret and the server in its templates (E-252); the copy goes
// when the app no longer needs it. The name turn is the cell's.
func TestAppTurn(t *testing.T) {
	ctx := context.Background()
	if err := k8s.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "turn"}, Spec: plainSpec("turn")}, client.DryRunAll); !apierrors.IsInvalid(err) {
		t.Errorf("API gave an app the cell's turn name: %v", err)
	}
	spec := plainSpec("talk")
	spec.Needs.Turn = true
	spec.Source.Image.Env = []corev1.EnvVar{{Name: "ICE", Value: "{{ .turn.iceServers }}"}, {Name: "TLS", Value: "{{ .turn.tlsHost }}"}}
	talk := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "talk"}, Spec: spec}
	if err := k8s.Create(ctx, talk); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() error {
		var a cellv1.App
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(talk), &a); err != nil {
			return err
		}
		if !strings.Contains(fmt.Sprint(a.Status.Conditions), "the cell runs no TURN server") {
			return fmt.Errorf("conditions %+v", a.Status.Conditions)
		}
		return nil
	})

	server := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.TurnSecret},
		Data: map[string][]byte{cell.TurnKey: []byte("shared")}}
	if err := k8s.Create(ctx, server); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, server) })
	d := kubelet(t, "app-talk", "talk")
	ice := `[{"urls":["stun:192.0.2.10:3478"]},{"urls":["turn:192.0.2.10:3478?transport=udp","turn:192.0.2.10:3478?transport=tcp","turns:turn.cell.localhost:443?transport=tcp"]}]`
	env := d.Spec.Template.Spec.Containers[0].Env
	if !slices.Contains(env, corev1.EnvVar{Name: "ICE", Value: ice}) || !slices.Contains(env, corev1.EnvVar{Name: "TLS", Value: "turn.cell.localhost"}) {
		t.Errorf("env %+v", env)
	}
	var copied corev1.Secret
	eventually(t, func() error {
		return k8s.Get(ctx, client.ObjectKey{Namespace: "app-talk", Name: cell.TurnSecret}, &copied)
	})
	if string(copied.Data[cell.TurnKey]) != "shared" {
		t.Errorf("copy %q", copied.Data[cell.TurnKey])
	}

	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(talk), talk); err != nil {
			return err
		}
		talk.Spec.Needs.Turn = false
		talk.Spec.Source.Image.Env = nil
		return k8s.Update(ctx, talk)
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() error {
		err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-talk", Name: cell.TurnSecret}, &copied)
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("copy still there: %v", err)
	})
	if err := k8s.Delete(ctx, talk); err != nil {
		t.Fatal(err)
	}
}
