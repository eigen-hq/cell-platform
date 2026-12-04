package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The API server refuses ports that belong to the cell, a port opened
// twice and ports of a personal app.
func TestPortValidation(t *testing.T) {
	ctx := context.Background()
	withPorts := func(mode string, ports ...cellv1.Port) cellv1.AppSpec {
		s := plainSpec("pv")
		s.Access.Auth.Mode = mode
		s.Access.Ports = ports
		return s
	}
	personal := withPorts("proxy", cellv1.Port{Name: "game", Port: 25565})
	personal.Owner = "ada"
	for name, spec := range map[string]cellv1.AppSpec{
		"turn":      withPorts("none", cellv1.Port{Name: "stun", Port: 3478, Protocol: corev1.ProtocolUDP}),
		"turn-tcp":  withPorts("none", cellv1.Port{Name: "turn", Port: 3478, Protocol: corev1.ProtocolTCP}),
		"relay":     withPorts("none", cellv1.Port{Name: "relay", Port: 49300, Protocol: corev1.ProtocolUDP}),
		"mesh":      withPorts("none", cellv1.Port{Name: "mesh", Port: 41478, Protocol: corev1.ProtocolUDP}),
		"mail":      withPorts("none", cellv1.Port{Name: "smtp", Port: 25}),
		"twice":     withPorts("none", cellv1.Port{Name: "a", Port: 7882, Protocol: corev1.ProtocolUDP}, cellv1.Port{Name: "b", Port: 7882, Protocol: corev1.ProtocolUDP}),
		"bad-name":  withPorts("none", cellv1.Port{Name: "Media", Port: 7882}),
		"node-port": withPorts("none", cellv1.Port{Name: "np", Port: 30080, Protocol: corev1.ProtocolUDP}),
		"personal":  personal,
	} {
		err := k8s.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "pv"}, Spec: spec}, client.DryRunAll)
		if !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, spec := range map[string]cellv1.AppSpec{
		"udp-on-web-port": withPorts("none", cellv1.Port{Name: "quic", Port: 443, Protocol: corev1.ProtocolUDP}),
		// The machine's own ports are the live report's (E-252).
		"ssh":            withPorts("none", cellv1.Port{Name: "ssh", Port: 22}),
		"api":            withPorts("none", cellv1.Port{Name: "k8s", Port: 6443}),
		"wireguard":      withPorts("none", cellv1.Port{Name: "wg", Port: 51820, Protocol: corev1.ProtocolUDP}),
		"past-relay":     withPorts("none", cellv1.Port{Name: "media", Port: 49408, Protocol: corev1.ProtocolUDP}),
		"both-protocols": withPorts("none", cellv1.Port{Name: "a", Port: 7881}, cellv1.Port{Name: "b", Port: 7881, Protocol: corev1.ProtocolUDP}),
		"web-no-login":   withPorts("none", cellv1.Port{Name: "web", Port: 8080, TargetPort: 80}),
		"web-login":      withPorts("proxy", cellv1.Port{Name: "web", Port: 8080, TargetPort: 80}), // the operator checks it
		"udp-web-login":  withPorts("proxy", cellv1.Port{Name: "web", Port: 80, Protocol: corev1.ProtocolUDP}),
	} {
		if err := k8s.Create(ctx, &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "pv"}, Spec: spec}, client.DryRunAll); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A port opens on the cell's address through a Service of its own, reaches
// the app's pods past the namespace's network rule, and is reserved for one
// app: a second app waits for it until the first lets it go.
func TestAppPorts(t *testing.T) {
	ctx := context.Background()
	spec := plainSpec("voice")
	spec.Access.Ports = []cellv1.Port{
		{Name: "media", Port: 7882, Protocol: corev1.ProtocolUDP},
		{Name: "rtc", Port: 17881, Protocol: corev1.ProtocolTCP, TargetPort: 7881},
	}
	voice := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "voice"}, Spec: spec}
	if err := k8s.Create(ctx, voice); err != nil {
		t.Fatal(err)
	}
	kubelet(t, "app-voice", "voice")
	var svc, web corev1.Service
	eventually(t, func() error {
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-voice", Name: "port-rtc"}, &svc); err != nil {
			return err
		}
		return k8s.Get(ctx, client.ObjectKey{Namespace: "app-voice", Name: "voice"}, &web)
	})
	p := svc.Spec.Ports
	if len(p) != 1 || p[0].Port != 17881 || p[0].TargetPort.IntValue() != 7881 || p[0].Protocol != corev1.ProtocolTCP {
		t.Errorf("ports %+v", p)
	}
	if fmt.Sprint(svc.Spec.ExternalIPs) != "[10.0.0.5]" || fmt.Sprint(svc.Spec.Selector) != fmt.Sprint(web.Spec.Selector) {
		t.Errorf("external IPs %v, selector %v (web %v)", svc.Spec.ExternalIPs, svc.Spec.Selector, web.Spec.Selector)
	}
	var np networkingv1.NetworkPolicy
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-voice", Name: "port-media"}, &np); err != nil {
		t.Fatal(err)
	}
	if r := np.Spec.Ingress; len(r) != 1 || len(r[0].From) != 0 || len(r[0].Ports) != 1 ||
		*r[0].Ports[0].Protocol != corev1.ProtocolUDP || r[0].Ports[0].Port.IntValue() != 7882 {
		t.Errorf("network rule %+v", r)
	}
	portState(t, "voice", "media", "Open", "")
	if pv := appPorts(t, "voice"); pv["media"].Address != "192.0.2.10" {
		t.Errorf("address %+v", pv["media"])
	}

	// The machine starts to listen on the port itself: it closes, and opens
	// again once the machine lets go of it.
	hostPorts := func(ports string) {
		t.Helper()
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.HostPortsConfigMap}}
		if err := k8s.Patch(ctx, cm, client.RawPatch(types.MergePatchType, []byte(`{"data":{"address":"10.0.0.5","ports":"`+ports+`"}}`))); err != nil {
			t.Fatal(err)
		}
	}
	hostPorts("tcp/2222 udp/5353 udp/7882")
	portState(t, "voice", "media", "Blocked", "listens on port 7882/udp")
	gone(t, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "app-voice", Name: "port-media"}})
	hostPorts("tcp/2222 udp/5353")
	portState(t, "voice", "media", "Open", "")

	// A second app wants the same port.
	spec2 := plainSpec("voice2")
	spec2.Access.Ports = []cellv1.Port{{Name: "media", Port: 7882, Protocol: corev1.ProtocolUDP}}
	voice2 := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "voice2"}, Spec: spec2}
	if err := k8s.Create(ctx, voice2); err != nil {
		t.Fatal(err)
	}
	kubelet(t, "app-voice2", "voice2")
	portState(t, "voice2", "media", "Blocked", "taken by app voice")
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-voice2", Name: "port-media"}, &svc); !apierrors.IsNotFound(err) {
		t.Errorf("service for a taken port: %v", err)
	}

	// Closing a port takes its Service, rule and reservation away, even
	// while the update it came with waits for its host.
	taken := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: "hosttaken", Name: "taken"},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: "taken.cell.localhost"}}}}
	for _, o := range []client.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "hosttaken"}}, taken} {
		if err := k8s.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(voice), voice); err != nil {
			return err
		}
		voice.Spec.Version = "1.1"
		voice.Spec.Access.Subdomain = "taken"
		voice.Spec.Access.Ports = voice.Spec.Access.Ports[:1]
		return k8s.Update(ctx, voice)
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() error {
		if ports := appPorts(t, "voice"); len(ports) != 1 || ports["media"].State != "Open" {
			return fmt.Errorf("ports %+v", ports)
		}
		return nil
	})
	gone(t, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "app-voice", Name: "port-rtc"}},
		&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "app-voice", Name: "port-rtc"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "port-tcp-17881"}})

	// Removing the first app closes its ports even while the identity
	// service is down, and hands the port to the second once it is done.
	ident.mu.Lock()
	ident.down = true
	ident.mu.Unlock()
	if err := k8s.Delete(ctx, voice); err != nil {
		t.Fatal(err)
	}
	gone(t, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "app-voice", Name: "port-media"}})
	ident.mu.Lock()
	ident.down = false
	ident.mu.Unlock()
	gone(t, voice, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "app-voice", Name: "port-media"}},
		&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "app-voice", Name: "port-media"}})
	portState(t, "voice2", "media", "Open", "")
	if err := k8s.Delete(ctx, voice2); err != nil {
		t.Fatal(err)
	}
	gone(t, voice2, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "port-udp-7882"}})
}

// A TCP port of an app behind the login closes while a change rolls out,
// which may move the web listener onto it, and opens again once the login
// check passes on the new workload; a UDP port stays open.
func TestLoginPortsCloseDuringChange(t *testing.T) {
	ctx := context.Background()
	spec := plainSpec("guard")
	spec.Access.Auth.Mode = "proxy"
	spec.Access.Ports = []cellv1.Port{
		{Name: "admin", Port: 17885, Protocol: corev1.ProtocolTCP, TargetPort: 7885},
		{Name: "media", Port: 17886, Protocol: corev1.ProtocolUDP},
	}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "guard"}, Spec: spec}
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, app) })
	dep := kubelet(t, "app-guard", "guard")
	portState(t, "guard", "admin", "Open", "")
	portState(t, "guard", "media", "Open", "")

	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(app), app); err != nil {
			return err
		}
		app.Spec.Version = "1.1"
		return k8s.Update(ctx, app)
	}); err != nil {
		t.Fatal(err)
	}
	gone(t, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "app-guard", Name: "port-admin"}})
	portState(t, "guard", "admin", "Waiting", "opens once the app runs its change")
	portState(t, "guard", "media", "Open", "")
	var media corev1.Service
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-guard", Name: "port-media"}, &media); err != nil {
		t.Errorf("udp port closed during the change: %v", err)
	}

	eventually(t, func() error {
		var d appsv1.Deployment
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(dep), &d); err != nil || d.Generation == dep.Generation {
			return fmt.Errorf("deployment not changed yet: %v", err)
		}
		return nil
	})
	kubelet(t, "app-guard", "guard")
	portState(t, "guard", "admin", "Open", "")
}

func appPorts(t *testing.T, app string) map[string]cellv1.PortStatus {
	t.Helper()
	var a cellv1.App
	if err := k8s.Get(context.Background(), client.ObjectKey{Name: app}, &a); err != nil {
		t.Fatal(err)
	}
	m := map[string]cellv1.PortStatus{}
	for _, p := range a.Status.Ports {
		m[p.Name] = p
	}
	return m
}

func portState(t *testing.T, app, port, state, msg string) {
	t.Helper()
	eventually(t, func() error {
		var a cellv1.App
		if err := k8s.Get(context.Background(), client.ObjectKey{Name: app}, &a); err != nil {
			return err
		}
		for _, p := range a.Status.Ports {
			if p.Name == port && p.State == state && strings.Contains(p.Message, msg) {
				return nil
			}
		}
		return fmt.Errorf("ports %+v, want %s %s", a.Status.Ports, port, state)
	})
}

// The web port behind the login stays closed however the web service
// reaches it (by number, unset, by a container port's name, next to a UDP
// port of the same number), and only on pods the web service can pick.
func TestSkipsLogin(t *testing.T) {
	ctx := context.Background()
	sel := map[string]string{"app": "wb", "component": "web"}
	svc := func(name string, ports ...corev1.ServicePort) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "app-wb", Name: name}, Spec: corev1.ServiceSpec{Selector: sel, Ports: ports}}
	}
	web := func(target intstr.IntOrString) corev1.ServicePort {
		return corev1.ServicePort{Name: "web", Port: 80, TargetPort: target}
	}
	for _, o := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-wb"}},
		svc("num", corev1.ServicePort{Name: "x", Port: 9000}, web(intstr.FromInt32(3000))),
		svc("unset", web(intstr.IntOrString{})),
		svc("named", web(intstr.FromString("http"))),
		svc("renumbered", corev1.ServicePort{Name: "web", Port: 8000, TargetPort: intstr.FromInt32(3000)}),
		svc("mixed", corev1.ServicePort{Name: "quic", Port: 80, Protocol: corev1.ProtocolUDP, TargetPort: intstr.FromInt32(5000)}, web(intstr.FromInt32(6000))),
	} {
		if err := k8s.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	r := &AppReconciler{Client: k8s}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "wb"}, Spec: cellv1.AppSpec{Access: cellv1.Access{Port: 80, Auth: cellv1.Auth{Mode: "proxy"}}}}
	check := func(name, web string, selector map[string]string, proto corev1.Protocol, target int32, want bool) {
		t.Helper()
		skips, wait, err := r.skipsLogin(ctx, app, web, selector, cellv1.Port{Name: "p", Port: 17000, Protocol: proto, TargetPort: target})
		if err != nil || wait != "" || (skips != "") != want {
			t.Errorf("%s: skips %v (wait %q, %v), want %v", name, skips, wait, err, want)
		}
	}
	check("numbered", "num", sel, corev1.ProtocolTCP, 3000, true)
	check("other pod port", "num", sel, corev1.ProtocolTCP, 80, false)
	check("udp", "num", sel, corev1.ProtocolUDP, 3000, false)
	check("unset", "unset", sel, corev1.ProtocolTCP, 80, true)
	check("tcp next to udp", "mixed", sel, corev1.ProtocolTCP, 6000, true)
	check("udp's target", "mixed", sel, corev1.ProtocolTCP, 5000, false)
	check("other pods", "num", map[string]string{"app": "wb", "component": "turn"}, corev1.ProtocolTCP, 3000, false)
	check("some of its pods", "num", map[string]string{"app": "wb"}, corev1.ProtocolTCP, 3000, true)
	if _, wait, _ := r.skipsLogin(ctx, app, "named", sel, cellv1.Port{Port: 17000, Protocol: corev1.ProtocolTCP, TargetPort: 8080}); wait == "" {
		t.Error("a named target without pods does not wait")
	}
	if _, wait, _ := r.skipsLogin(ctx, app, "renumbered", sel, cellv1.Port{Port: 17000, Protocol: corev1.ProtocolTCP, TargetPort: 3000}); wait == "" {
		t.Error("a web service without the web port does not wait")
	}
	if _, wait, _ := r.skipsLogin(ctx, app, "gone", sel, cellv1.Port{Port: 17000, Protocol: corev1.ProtocolTCP}); wait == "" {
		t.Error("a missing web service does not wait")
	}
	stable := map[string]string{"app": "wb", "component": "web", "track": "stable"}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app-wb", Name: "wb", Labels: stable}, Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "web", Image: "wb", Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}}}}}}
	if err := k8s.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	check("named", "named", sel, corev1.ProtocolTCP, 8080, true)
	// A second pod resolves the name to another number: that one counts too.
	pod2 := pod.DeepCopy()
	pod2.ObjectMeta = metav1.ObjectMeta{Namespace: "app-wb", Name: "wb2", Labels: sel}
	pod2.Spec.Containers[0].Ports[0].ContainerPort = 9090
	if err := k8s.Create(ctx, pod2); err != nil {
		t.Fatal(err)
	}
	check("second pod", "named", sel, corev1.ProtocolTCP, 9090, true)
	check("neither pod", "named", sel, corev1.ProtocolTCP, 7000, false)
	check("pod the port misses", "named", stable, corev1.ProtocolTCP, 9090, false)
	// Kubernetes resolves a name on a native sidecar too, and only on a
	// port of the service port's protocol.
	always := corev1.ContainerRestartPolicyAlways
	side := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "app-wb", Name: "wb3", Labels: sel}, Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "proxy", Image: "wb", RestartPolicy: &always, Ports: []corev1.ContainerPort{{Name: "side", ContainerPort: 6060}}}},
		Containers:     []corev1.Container{{Name: "web", Image: "wb", Ports: []corev1.ContainerPort{{Name: "side", ContainerPort: 6161, Protocol: corev1.ProtocolUDP}}}}}}
	for _, o := range []client.Object{side, svc("sidecar", web(intstr.FromString("side")))} {
		if err := k8s.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	check("native sidecar", "sidecar", sel, corev1.ProtocolTCP, 6060, true)
	check("udp port of the name", "sidecar", sel, corev1.ProtocolTCP, 6161, false)
	// A web service without a selector reaches pods the cell cannot tell.
	if err := k8s.Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "app-wb", Name: "manual"},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{web(intstr.FromString("http"))}}}); err != nil {
		t.Fatal(err)
	}
	check("no selector", "manual", sel, corev1.ProtocolTCP, 7000, true)
	check("no selector, udp", "manual", sel, corev1.ProtocolUDP, 7000, false)
	app.Spec.Access.Auth.Mode = "none"
	check("no login", "num", sel, corev1.ProtocolTCP, 3000, false)
}

// An app's own service named like a port's stays the app's: the port does
// not open instead of taking it over.
func TestPortNameClash(t *testing.T) {
	ctx := context.Background()
	spec := plainSpec("clash")
	spec.Access.Ports = []cellv1.Port{{Name: "media", Port: 17883, Protocol: corev1.ProtocolUDP},
		// A service named past Kubernetes' rules blocks its port alone.
		{Name: "bad", Port: 17887, Protocol: corev1.ProtocolUDP, Service: "app-port-media/web"},
		// One the machine itself listens on stays the machine's (sshd here).
		{Name: "ssh", Port: 2222, Protocol: corev1.ProtocolTCP}}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "port-media"}, Spec: spec}
	if err := k8s.Create(ctx, app); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx, app) })
	kubelet(t, "app-port-media", "port-media")
	portState(t, "port-media", "media", "Blocked", "of its own")
	portState(t, "port-media", "bad", "Blocked", "not a service name")
	portState(t, "port-media", "ssh", "Blocked", "the cell's machine listens on")
	var web corev1.Service
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "app-port-media", Name: "port-media"}, &web); err != nil {
		t.Fatal(err)
	}
	if web.Labels["cell.internal/port"] != "" || len(web.Spec.ExternalIPs) != 0 {
		t.Errorf("the web service was taken over: %+v", web)
	}
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: "cell-system", Name: "port-udp-17883"}, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Errorf("a blocked port holds its reservation: %v", err)
	}
}

// A port that inherits the app's service closes when that service changes:
// open, it would keep reaching the pods of the old one.
func TestPortFollowsService(t *testing.T) {
	ctx := context.Background()
	media := cellv1.Port{Name: "media", Port: 17888, Protocol: corev1.ProtocolUDP}
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "follow"}, Spec: cellv1.AppSpec{
		Access: cellv1.Access{Service: "old", Auth: cellv1.Auth{Mode: "none"}, Ports: []cellv1.Port{media}}}}
	objs := append(portObjects(app, media, "10.0.0.5", map[string]string{"app": "old"}), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-follow"}})
	r := &AppReconciler{Client: fakeClient(k8s.Scheme(), objs...)}
	open := func() error {
		t.Helper()
		if err := r.closeChanged(ctx, app, cell.Config{}); err != nil {
			t.Fatal(err)
		}
		return r.Get(ctx, client.ObjectKey{Namespace: "app-follow", Name: "port-media"}, &corev1.Service{})
	}
	if err := open(); err != nil {
		t.Fatalf("an unchanged port closed: %v", err)
	}
	app.Spec.Access.Service = "new"
	if err := open(); !apierrors.IsNotFound(err) {
		t.Errorf("a port on the old service stays open: %v", err)
	}
}

// A port's service reads the app's name only, so no change moves the port
// onto other pods behind an approver's back (E-214).
func TestPortServiceStable(t *testing.T) {
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "moving"}, Spec: cellv1.AppSpec{Version: "1.0", Access: cellv1.Access{
		Ports: []cellv1.Port{{Name: "media", Port: 17889, Protocol: corev1.ProtocolUDP, Service: "media-{{ .app.version }}"}}}}}
	r := &AppReconciler{Client: fakeClient(k8s.Scheme())}
	if err := r.ensurePorts(context.Background(), app, cell.Config{}, "moving"); err != nil {
		t.Fatal(err)
	}
	if st := app.Status.Ports[0]; st.State != cellv1.PortBlocked || !strings.Contains(st.Message, "app's name") {
		t.Errorf("a port on a service named by the version: %+v", st)
	}
}

// Ports stay closed until the cell's machine has said what it listens on
// itself, and a port it listens on stays closed.
func TestPortOffHostListeners(t *testing.T) {
	ctx := context.Background()
	app := &cellv1.App{ObjectMeta: metav1.ObjectMeta{Name: "host"}, Spec: cellv1.AppSpec{Access: cellv1.Access{Ports: []cellv1.Port{
		{Name: "ssh", Port: 2222, Protocol: corev1.ProtocolTCP}}}}}
	r := &AppReconciler{Client: fakeClient(k8s.Scheme())}
	state := func() cellv1.PortStatus {
		t.Helper()
		if err := r.ensurePorts(ctx, app, cell.Config{Address: "10.0.0.5"}, "web"); err != nil {
			t.Fatal(err)
		}
		return app.Status.Ports[0]
	}
	if st := state(); st.State != cellv1.PortWaiting || !strings.Contains(st.Message, "machine") {
		t.Errorf("before the machine reports: %+v", st)
	}
	// A report for another address, say before the installer moved the
	// cell, says nothing about this one.
	report := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.HostPortsConfigMap},
		Data: map[string]string{"address": "10.0.0.9", "ports": "tcp/22"}}
	if err := r.Create(ctx, report); err != nil {
		t.Fatal(err)
	}
	if st := state(); st.State != cellv1.PortWaiting || !strings.Contains(st.Message, "10.0.0.5") {
		t.Errorf("on a report for another address: %+v", st)
	}
	report.Data = map[string]string{"address": "10.0.0.5", "ports": "tcp/22 tcp/2222"}
	if err := r.Update(ctx, report); err != nil {
		t.Fatal(err)
	}
	if st := state(); st.State != cellv1.PortBlocked || !strings.Contains(st.Message, "listens on port 2222/tcp") {
		t.Errorf("on a port the machine listens on: %+v", st)
	}

	// A port open before the machine took it closes before the app's
	// workload has to be ready: a stalled change does not keep it open.
	for _, o := range append(portObjects(app, app.Spec.Access.Ports[0], "10.0.0.5", map[string]string{"app": "host"}),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-host"}}) {
		if err := r.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	app.Status.Ports = nil
	if err := r.closeChanged(ctx, app, cell.Config{Address: "10.0.0.5"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKey{Namespace: "app-host", Name: "port-ssh"}, &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Errorf("the port stays open on the machine's own: %v", err)
	}
	if st := app.Status.Ports; len(st) != 1 || st[0].State != cellv1.PortBlocked {
		t.Errorf("status %+v", st)
	}
}
