package deploy

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/stalwart"
)

// The own mail server starts closed to mail apps while the API holds mail
// passwords it could not revoke (E-215). The gate rests on these parts of
// mail.yaml; a change to any of them opens it.
func TestMailRevokeGate(t *testing.T) {
	deploys := docs(t, "mail.yaml", "Deployment")
	if len(deploys) != 1 {
		t.Fatalf("%d deployments in mail.yaml", len(deploys))
	}
	var d appsv1.Deployment
	if err := yaml.UnmarshalStrict([]byte(deploys[0]), &d); err != nil {
		t.Fatal(err)
	}
	// The API finds the server's pods by this label: under another it takes
	// a running server for gone.
	if d.Spec.Template.Labels["app.kubernetes.io/name"] != cell.OwnMailApp {
		t.Errorf("the mail pods are not labeled %s: %v", cell.OwnMailApp, d.Spec.Template.Labels)
	}
	spec := d.Spec.Template.Spec
	// cmd/mailgate decides at every start of the server, a restart by the
	// liveness probe included, which runs no init container.
	if len(spec.Containers) != 1 {
		t.Fatalf("%d containers in the mail pod", len(spec.Containers))
	}
	c := spec.Containers[0]
	if len(c.Command) < 2 || c.Command[0] != "/gate/mailgate" || c.Command[1] != "/usr/local/bin/stalwart" || len(c.Args) != 0 {
		t.Errorf("the server does not start through the gate: %v %v", c.Command, c.Args)
	}
	for _, e := range c.Env {
		if e.Name == "STALWART_RECOVERY_MODE" {
			t.Errorf("STALWART_RECOVERY_MODE comes from the pod, not the gate: %+v", e)
		}
	}
	if len(spec.InitContainers) != 1 {
		t.Fatalf("%d init containers in the mail pod", len(spec.InitContainers))
	}
	ic := spec.InitContainers[0]
	if ic.Image != "x" || ic.ImagePullPolicy != "IfNotPresent" || strings.Join(ic.Command, " ") != "/mailgate copy /gate" {
		t.Errorf("the gate does not come from the platform image: %s %s %v", ic.Image, ic.ImagePullPolicy, ic.Command)
	}
	mounted := func(c corev1.Container) bool {
		return slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "gate" && m.MountPath == "/gate" })
	}
	if !mounted(c) || !mounted(ic) || !slices.ContainsFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == "gate" && v.EmptyDir != nil }) {
		t.Errorf("no gate volume shared by the init container and the server: %+v", spec.Volumes)
	}
	// The gate reads one Secret and nothing else.
	if spec.ServiceAccountName != "mail" {
		t.Errorf("the mail pod runs as %q", spec.ServiceAccountName)
	}
	roles := docs(t, "mail.yaml", "Role")
	if len(roles) != 1 {
		t.Fatalf("%d roles in mail.yaml", len(roles))
	}
	var role rbacv1.Role
	if err := yaml.UnmarshalStrict([]byte(roles[0]), &role); err != nil {
		t.Fatal(err)
	}
	if r := role.Rules; len(r) != 1 || fmt.Sprint(r[0].APIGroups, r[0].Resources, r[0].ResourceNames, r[0].Verbs) != "[] [secrets] ["+cell.MailRevoke+"] [get]" {
		t.Errorf("the gate may do more than get Secret %s: %+v", cell.MailRevoke, role.Rules)
	}
	// Recovery mode leaves only the management port open, which takes
	// passwords too: no host port, and only the platform API and the
	// operator (E-341) reach it.
	ports := map[string]int32{}
	for _, p := range c.Ports {
		ports[p.Name] = p.ContainerPort
		if p.ContainerPort == 8080 && p.HostPort != 0 {
			t.Errorf("the management port is on the host: %+v", p)
		}
	}
	// Only a restart ends recovery mode, which leaves the mail ports closed,
	// and binds a listener the setup made: the liveness probe on the apps'
	// port, the last one made (E-341), brings that restart.
	if p := c.LivenessProbe; p == nil || p.TCPSocket == nil || ports[p.TCPSocket.Port.String()] != stalwart.AppsPort {
		t.Errorf("no liveness probe on port %d: %+v", stalwart.AppsPort, c.LivenessProbe)
	}
	policies := docs(t, "mail.yaml", "NetworkPolicy")
	if len(policies) != 1 {
		t.Fatalf("%d network policies in mail.yaml", len(policies))
	}
	var np networkingv1.NetworkPolicy
	if err := yaml.UnmarshalStrict([]byte(policies[0]), &np); err != nil {
		t.Fatal(err)
	}
	if np.Spec.PodSelector.MatchLabels["app.kubernetes.io/name"] != cell.OwnMailApp {
		t.Errorf("the network policy is not for the mail pods: %v", np.Spec.PodSelector)
	}
	for _, rule := range np.Spec.Ingress {
		manage := len(rule.Ports) == 0
		for _, p := range rule.Ports {
			manage = manage || p.Port == nil || p.Port.IntValue() == 8080 || p.Port.String() == "manage"
		}
		if !manage {
			continue
		}
		for _, from := range rule.From {
			ns, pod := from.NamespaceSelector, from.PodSelector
			if from.IPBlock != nil || ns == nil || pod == nil ||
				len(ns.MatchExpressions) != 0 || len(ns.MatchLabels) != 1 || ns.MatchLabels["kubernetes.io/metadata.name"] != cell.SystemNamespace ||
				len(pod.MatchExpressions) != 0 || len(pod.MatchLabels) != 1 ||
				(pod.MatchLabels["app.kubernetes.io/name"] != "cell-api" && pod.MatchLabels["app.kubernetes.io/name"] != "cell-operator") {
				t.Errorf("the management port is open beyond the platform API and the operator: %+v", from)
			}
		}
		if len(rule.From) == 0 {
			t.Errorf("the management port is open to all: %+v", rule)
		}
	}
}
