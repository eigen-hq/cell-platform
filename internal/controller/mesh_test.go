package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The mesh's devices reach the ports apps hold open, each port only on its
// own protocol, and the mesh restarts to read its new rules. A port whose
// Service is gone, or one off the cell's address, is not reached.
func TestMeshPolicy(t *testing.T) {
	ctx := context.Background()
	labels := map[string]string{"app.kubernetes.io/name": "cell-mesh"}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "cell-mesh", Namespace: "cell-system"}, Spec: appsv1.DeploymentSpec{
		Selector: &metav1.LabelSelector{MatchLabels: labels},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "headscale", Image: "headscale"}}}},
	}}
	port := func(name string, proto corev1.Protocol, ips ...string) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "meshtest", Labels: map[string]string{portLabel: name}},
			Spec: corev1.ServiceSpec{ExternalIPs: ips, Ports: []corev1.ServicePort{{Port: 17882, Protocol: proto}}}}
	}
	udp, tcp, off := port("udp", corev1.ProtocolUDP, "10.0.0.5"), port("tcp", corev1.ProtocolTCP, "10.0.0.5"), port("off", corev1.ProtocolTCP)
	off.Spec.Ports[0].Port = 17884
	for _, o := range []client.Object{dep, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "meshtest"}}, udp, off} {
		if err := k8s.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, o := range []client.Object{dep, udp, tcp, off} {
			_ = k8s.Delete(ctx, o)
		}
	})

	type rule struct {
		Proto string   `json:"proto"`
		Dst   []string `json:"dst"`
	}
	// reaches says whether a rule admits port n on protocol proto.
	reaches := func(acls []rule, proto, n string) bool {
		return slices.ContainsFunc(acls, func(r rule) bool {
			_, ports, _ := strings.Cut(r.Dst[0], ":")
			return r.Proto == proto && strings.HasPrefix(r.Dst[0], "10.0.0.5/32:") && slices.Contains(strings.Split(ports, ","), n)
		})
	}
	var restarts []string
	// rules waits for the policy to admit 17882 on exactly the protocols
	// want and the mesh to run it.
	rules := func(want ...string) {
		t.Helper()
		eventually(t, func() error {
			var cm corev1.ConfigMap
			if err := k8s.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "cell-mesh-policy"}, &cm); err != nil {
				return err
			}
			var p struct {
				AutoApprovers struct {
					Routes map[string][]string `json:"routes"`
				} `json:"autoApprovers"`
				ACLs []rule `json:"acls"`
			}
			if err := json.Unmarshal([]byte(cm.Data["policy.json"]), &p); err != nil {
				return err
			}
			if fmt.Sprint(p.AutoApprovers.Routes) != "map[10.0.0.5/32:[tag:cell]]" {
				return fmt.Errorf("routes %v", p.AutoApprovers.Routes)
			}
			if !slices.ContainsFunc(p.ACLs, func(r rule) bool { return r.Proto == "tcp" && slices.Equal(r.Dst, []string{"10.0.0.5/32:80,443"}) }) {
				return fmt.Errorf("rules %+v lack the web ports", p.ACLs)
			}
			for _, proto := range []string{"tcp", "udp"} {
				if reaches(p.ACLs, proto, "17882") != slices.Contains(want, proto) {
					return fmt.Errorf("rules %+v, want 17882 on %v", p.ACLs, want)
				}
			}
			if reaches(p.ACLs, "tcp", "17884") {
				return fmt.Errorf("rules %+v admit a port off the cell's address", p.ACLs)
			}
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
				return err
			}
			sum := fmt.Sprintf("%x", sha256.Sum256([]byte(cm.Data["policy.json"])))[:16]
			if got := dep.Spec.Template.Annotations["cell.internal/policy"]; got != sum {
				return fmt.Errorf("mesh runs policy %q, want %q", got, sum)
			}
			restarts = append(restarts, sum)
			return nil
		})
	}
	rules("udp")

	// The same port on TCP gets a rule of its own.
	if err := k8s.Create(ctx, tcp); err != nil {
		t.Fatal(err)
	}
	rules("tcp", "udp")
	if restarts[0] == restarts[1] {
		t.Error("the mesh did not restart for the new rules")
	}

	// A closed port leaves the rules with its Service.
	if err := k8s.Delete(ctx, udp); err != nil {
		t.Fatal(err)
	}
	rules("tcp")
}
