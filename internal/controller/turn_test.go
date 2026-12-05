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
// secret of its own, kept in the server's set, and the server in its
// templates (E-252, E-257). Its secret leaves the set when the app no longer
// needs it or goes; a Secret of the name the app made itself stays its own.
// The name turn is the cell's.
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
	waits := func(why string) {
		t.Helper()
		eventually(t, func() error {
			var a cellv1.App
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(talk), &a); err != nil {
				return err
			}
			if !strings.Contains(fmt.Sprint(a.Status.Conditions), why) {
				return fmt.Errorf("conditions %+v", a.Status.Conditions)
			}
			return nil
		})
	}
	waits("the cell runs no TURN server")

	set := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.TurnSecret},
		Data: map[string][]byte{"other": []byte("not talk's")}}
	if err := k8s.Create(ctx, set); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, set) })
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
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(set), set); err != nil {
		t.Fatal(err)
	}
	if own := copied.Data[cell.TurnKey]; len(own) < 32 || string(own) != string(set.Data["talk"]) || string(set.Data["other"]) != "not talk's" {
		t.Errorf("copy %q, set %q", own, set.Data)
	}
	inSet := func(want bool) {
		t.Helper()
		eventually(t, func() error {
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(set), set); err != nil {
				return err
			}
			if _, ok := set.Data["talk"]; ok != want {
				return fmt.Errorf("talk in the set: %v, want %v", ok, want)
			}
			return nil
		})
	}
	update := func(turn bool) {
		t.Helper()
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(talk), talk); err != nil {
				return err
			}
			talk.Spec.Needs.Turn = turn
			if !turn {
				talk.Spec.Source.Image.Env = nil
			}
			return k8s.Update(ctx, talk)
		}); err != nil {
			t.Fatal(err)
		}
	}

	// No longer needed: the secret stops working and its copy goes.
	update(false)
	inSet(false)
	eventually(t, func() error {
		err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-talk", Name: cell.TurnSecret}, &copied)
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("copy still there: %v", err)
	})

	// The app's own Secret of the name stays; the app waits.
	mine := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app-talk", Name: cell.TurnSecret}, Data: map[string][]byte{"secret": []byte("mine")}}
	if err := k8s.Create(ctx, mine); err != nil {
		t.Fatal(err)
	}
	update(true)
	waits("of its own")
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(mine), mine); err != nil || string(mine.Data["secret"]) != "mine" {
		t.Errorf("the app's own Secret changed: %v %q", err, mine.Data)
	}
	if err := k8s.Delete(ctx, mine); err != nil {
		t.Fatal(err)
	}
	inSet(true)

	// Gone: its secret stops working.
	if err := k8s.Delete(ctx, talk); err != nil {
		t.Fatal(err)
	}
	inSet(false)
}
