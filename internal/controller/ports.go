package controller

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

const (
	// portOfLabel names the app that reserved a port of the cell's address.
	portOfLabel = "cell.internal/port-of"
	// portLabel marks the Service and network rule of an app's port.
	portLabel = "cell.internal/port"
	// portSpecAnnotation on them holds the port they were made for.
	portSpecAnnotation = "cell.internal/port-spec"
)

// portSpec is what a port's Service and rule are made from, the service
// it inherits from the app's access included.
func portSpec(a cellv1.Access, p cellv1.Port) string {
	if p.Service == "" {
		p.Service = a.Service
	}
	return fmt.Sprintf("%d/%s to %d of %q", p.Port, p.Protocol, p.Target(), p.Service)
}

// portReservation names the reservation of a port: one per port and
// protocol on the cell's address.
func portReservation(p cellv1.Port) string {
	return fmt.Sprintf("port-%s-%d", strings.ToLower(string(p.Protocol)), p.Port)
}

// portObjects open port p on address to the pods of selector: a Service
// that takes the port on the address (kube-proxy forwards it, as for the
// ingress, E-53), and a rule that lets it through the namespace's network
// rule, which admits only the cell. It admits every source on the port's
// target, nothing else.
func portObjects(app *cellv1.App, p cellv1.Port, address string, selector map[string]string) []client.Object {
	m := meta(app, "port-"+p.Name)
	m.Labels[portLabel] = p.Name
	m.Annotations = map[string]string{portSpecAnnotation: portSpec(app.Spec.Access, p)}
	svc := &corev1.Service{ObjectMeta: m, Spec: corev1.ServiceSpec{
		Selector: selector,
		Ports:    []corev1.ServicePort{{Name: p.Name, Port: p.Port, Protocol: p.Protocol, TargetPort: intstr.FromInt32(p.Target())}},
	}}
	if address != "" {
		svc.Spec.ExternalIPs = []string{address}
	}
	np := &networkingv1.NetworkPolicy{ObjectMeta: m, Spec: networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: selector},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		Ingress: []networkingv1.NetworkPolicyIngressRule{{Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: ptr(p.Protocol), Port: ptr(intstr.FromInt32(p.Target()))},
		}}},
	}}
	return []client.Object{svc, np}
}

// ensurePorts opens the app's ports (E-206) on the pods behind each port's
// service (default web, the web service) and closes the ones it no longer
// declares. A port another app holds, or one whose service is missing,
// stays closed without holding up the app; app.Status.Ports says why. Only
// an open port holds its reservation, so the mesh reaches only open ports.
func (r *AppReconciler) ensurePorts(ctx context.Context, app *cellv1.App, cfg cell.Config, web string) error {
	hostHolds, err := r.hostPorts(ctx, cfg)
	if err != nil {
		return err
	}
	var states []cellv1.PortStatus
	var keep []string
	open := map[string]string{}
	for _, p := range app.Spec.Access.Ports {
		st, held := hostHolds(p)
		if !held {
			if st, err = r.openPort(ctx, app, cfg, web, p); err != nil {
				return err
			}
		}
		if st.State == cellv1.PortOpen || st.State == cellv1.PortInternal {
			keep, open["port-"+p.Name] = append(keep, portReservation(p)), portSpec(app.Spec.Access, p)
		}
		states = append(states, st)
	}
	if _, err := r.closePorts(ctx, app, open); err != nil {
		return err
	}
	app.Status.Ports = states
	return r.release(ctx, portOfLabel, app.Name, keep...)
}

func (r *AppReconciler) openPort(ctx context.Context, app *cellv1.App, cfg cell.Config, web string, p cellv1.Port) (cellv1.PortStatus, error) {
	st := cellv1.PortStatus{Name: p.Name, State: cellv1.PortBlocked}
	what := fmt.Sprintf("port %d/%s", p.Port, strings.ToLower(string(p.Protocol)))
	ns := Namespace(app.Name)
	// The port's service, its own or the web one, reads the app's name only:
	// no change moves an open port onto other pods.
	tmpl := cmp.Or(p.Service, app.Spec.Access.Service)
	name, err := cellv1.ServiceName(tmpl, app.Name)
	if err != nil {
		st.Message = "service " + tmpl + ": a port's service reads only the app's name and namespace: " + err.Error()
		return st, nil
	}
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		st.Message = "service " + name + " is not a service name: " + strings.Join(errs, "; ")
		return st, nil
	}
	var target corev1.Service
	switch err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &target); {
	case apierrors.IsNotFound(err):
		st.State, st.Message = cellv1.PortWaiting, "waiting for service "+name
		return st, nil
	case err != nil:
		return st, err
	}
	if len(target.Spec.Selector) == 0 {
		st.Message = "service " + name + " selects no pods of its own: name one that does in the port's service"
		return st, nil
	}
	switch skips, wait, err := r.skipsLogin(ctx, app, web, target.Spec.Selector, p); {
	case err != nil || wait != "":
		st.State, st.Message = cellv1.PortWaiting, wait
		return st, err
	case skips != "":
		st.Message = skips
		return st, nil
	}
	// The app's own objects of that name stay: applying would take them over.
	for _, o := range []client.Object{&corev1.Service{}, &networkingv1.NetworkPolicy{}} {
		err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: "port-" + p.Name}, o)
		if err == nil && o.GetLabels()[portLabel] != p.Name {
			st.Message = fmt.Sprintf("the app has a service or network rule port-%s of its own: give the port another name", p.Name)
			return st, nil
		}
		if client.IgnoreNotFound(err) != nil {
			return st, err
		}
	}
	taken, err := r.reserve(ctx, app, portReservation(p), portOfLabel, what)
	if err != nil || taken != "" {
		st.Message = taken
		return st, err
	}
	if _, err := r.apply(ctx, portObjects(app, p, cfg.Address, target.Spec.Selector)...); err != nil {
		return st, err
	}
	if cfg.Address == "" {
		st.State, st.Message = cellv1.PortInternal, fmt.Sprintf("the cell has no outside address: reached inside it at port-%s.%s:%d", p.Name, ns, p.Port)
		return st, nil
	}
	st.State, st.Address = cellv1.PortOpen, cfg.PublicAddress
	return st, nil
}

// skipsLogin says why port p, opened on the pods of selector, would skip
// the cell login: it reaches the pod port the web service sends the login's
// traffic to (access.port over TCP); wait says what the answer waits for.
func (r *AppReconciler) skipsLogin(ctx context.Context, app *cellv1.App, web string, selector map[string]string, p cellv1.Port) (skips, wait string, err error) {
	skip := func(web bool) string {
		if !web {
			return ""
		}
		return fmt.Sprintf("pod port %d is the web port behind the cell login: opened, it would skip the login", p.Target())
	}
	if app.Spec.Access.Auth.Mode == "none" || p.Protocol != corev1.ProtocolTCP {
		return "", "", nil
	}
	var svc corev1.Service
	switch err := r.Get(ctx, client.ObjectKey{Namespace: Namespace(app.Name), Name: web}, &svc); {
	case apierrors.IsNotFound(err):
		return "", "waiting for service " + web, nil
	case err != nil:
		return "", "", err
	}
	if len(svc.Spec.Selector) == 0 {
		return "service " + web + " picks its pods without a selector: the cell cannot tell whether a TCP port would skip its login", "", nil
	}
	// Selectors that agree on every label they share can pick the same pod.
	for k, v := range selector {
		if w, ok := svc.Spec.Selector[k]; ok && w != v {
			return "", "", nil
		}
	}
	for _, sp := range svc.Spec.Ports {
		if sp.Port != app.Spec.Access.Port || sp.Protocol != corev1.ProtocolTCP {
			continue
		}
		if sp.TargetPort.Type == intstr.Int {
			return skip(sp.TargetPort.IntVal == p.Target()), "", nil // the API server sets it to the port when unset
		}
		// The pods both services pick: those the port reaches of the web's.
		both := map[string]string{}
		maps.Copy(both, svc.Spec.Selector)
		maps.Copy(both, selector)
		var pods corev1.PodList
		if err := r.List(ctx, &pods, client.InNamespace(svc.Namespace), client.MatchingLabels(both)); err != nil {
			return "", "", err
		}
		// Each pod resolves the name on its own: any of them may be the one.
		found := false
		for _, pod := range pods.Items {
			// As Kubernetes resolves it: native sidecars (init containers
			// that keep running) count, and only a port of the protocol.
			cs := slices.Clone(pod.Spec.Containers)
			for _, c := range pod.Spec.InitContainers {
				if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
					cs = append(cs, c)
				}
			}
			for _, c := range cs {
				for _, cp := range c.Ports {
					if cp.Name == sp.TargetPort.StrVal && cp.Protocol == sp.Protocol {
						found = true
						if cp.ContainerPort == p.Target() {
							return skip(true), "", nil
						}
					}
				}
			}
		}
		if !found {
			return "", "waiting for the pods of service " + web, nil
		}
		return "", "", nil
	}
	// The web route reaches nothing there either: what serves the login's
	// pods is unknown until the service serves the web port again.
	return "", fmt.Sprintf("waiting for service %s to serve TCP port %d, the web port", web, app.Spec.Access.Port), nil
}

// hostPorts reads what the cell's machine listens on itself at the cell's
// address (E-206), as cmd/hostports last reported it: an app port there
// would take its traffic. holds says whether the machine keeps port p closed
// and why: it listens on it, or has not reported yet. A local cell opens no
// port on the machine.
func (r *AppReconciler) hostPorts(ctx context.Context, cfg cell.Config) (holds func(cellv1.Port) (cellv1.PortStatus, bool), err error) {
	if cfg.Address == "" {
		return func(cellv1.Port) (cellv1.PortStatus, bool) { return cellv1.PortStatus{}, false }, nil
	}
	var cm corev1.ConfigMap
	if err := r.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.HostPortsConfigMap}, &cm); client.IgnoreNotFound(err) != nil {
		return nil, err
	}
	// A report for another address (the installer moved the cell) counts
	// as none: the reporter restarts on the new one.
	ports, reported := cm.Data["ports"]
	reported = reported && cm.Data["address"] == cfg.Address
	host := strings.Fields(ports)
	return func(p cellv1.Port) (cellv1.PortStatus, bool) {
		proto := strings.ToLower(string(p.Protocol))
		switch {
		case !reported:
			return cellv1.PortStatus{Name: p.Name, State: cellv1.PortWaiting, Message: "waiting for the cell's machine to report the ports it listens on itself at " + cfg.Address}, true
		case slices.Contains(host, fmt.Sprintf("%s/%d", proto, p.Port)):
			return cellv1.PortStatus{Name: p.Name, State: cellv1.PortBlocked,
				Message: fmt.Sprintf("the cell's machine listens on port %d/%s itself: opened, the app would take its traffic; pick another port", p.Port, proto)}, true
		}
		return cellv1.PortStatus{}, false
	}, nil
}

// closeChanged closes the ports the app no longer declares as they are, and
// the ones the cell's machine took, before any step of a change can hold it
// up; ensurePorts opens the declared ones once their workload runs.
func (r *AppReconciler) closeChanged(ctx context.Context, app *cellv1.App, cfg cell.Config) error {
	hostHolds, err := r.hostPorts(ctx, cfg)
	if err != nil {
		return err
	}
	// A TCP port behind the login closes too while the workload changes: the
	// change may move the web listener onto it, and ensurePorts checks that
	// on the new workload before it opens the port again.
	changing := app.Spec.Access.Auth.Mode != "none" && app.Status.WorkloadGeneration != app.Generation
	keep, held, hostStates := map[string]string{}, []string{}, map[string]cellv1.PortStatus{}
	for _, p := range app.Spec.Access.Ports {
		if st, ok := hostHolds(p); ok {
			hostStates[p.Name] = st
			continue
		}
		if !changing || p.Protocol != corev1.ProtocolTCP {
			keep["port-"+p.Name] = portSpec(app.Spec.Access, p)
		}
		held = append(held, portReservation(p))
	}
	// Ports live in a namespace an earlier install made, with the rights
	// granted with it; a new app has none to close.
	kept := map[string]bool{}
	switch err := r.Get(ctx, client.ObjectKey{Name: Namespace(app.Name)}, &corev1.Namespace{}); {
	case err == nil:
		if kept, err = r.closePorts(ctx, app, keep); err != nil {
			return err
		}
	case !apierrors.IsNotFound(err):
		return err
	}
	// The status follows: a closed port waits for the change to run.
	was := app.Status.Ports
	app.Status.Ports = nil
	for _, p := range app.Spec.Access.Ports {
		st, ok := hostStates[p.Name]
		if !ok {
			st = cellv1.PortStatus{Name: p.Name, State: cellv1.PortWaiting, Message: "opens once the app runs its change"}
		}
		if i := slices.IndexFunc(was, func(s cellv1.PortStatus) bool { return s.Name == p.Name }); i >= 0 && kept["port-"+p.Name] {
			st = was[i]
		}
		app.Status.Ports = append(app.Status.Ports, st)
	}
	return r.release(ctx, portOfLabel, app.Name, held...)
}

// closePorts deletes the Services and rules of the app's ports but those
// keep names with the port they were made for (none: all); kept names the
// Services that stay.
func (r *AppReconciler) closePorts(ctx context.Context, app *cellv1.App, keep map[string]string) (kept map[string]bool, err error) {
	ns, sel := client.InNamespace(Namespace(app.Name)), client.HasLabels{portLabel}
	var svcs corev1.ServiceList
	if err := r.List(ctx, &svcs, ns, sel); err != nil {
		return nil, err
	}
	var nps networkingv1.NetworkPolicyList
	if err := r.List(ctx, &nps, ns, sel); err != nil {
		return nil, err
	}
	var objs []client.Object
	for i := range svcs.Items {
		objs = append(objs, &svcs.Items[i])
	}
	for i := range nps.Items {
		objs = append(objs, &nps.Items[i])
	}
	kept = map[string]bool{}
	for _, o := range objs {
		if spec, ok := keep[o.GetName()]; ok && spec == o.GetAnnotations()[portSpecAnnotation] {
			_, svc := o.(*corev1.Service)
			kept[o.GetName()] = kept[o.GetName()] || svc
			continue
		}
		if err := r.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
			return nil, err
		}
	}
	return kept, nil
}

// reserve takes the reservation name (a ConfigMap in the system namespace,
// labeled label=app) for the app. Creating it is atomic, so of two apps
// that want one name only one ever gets it, whatever their caches show. It
// belongs to the App, so the garbage collector removes it with the App
// whatever the cache shows. taken says why the app cannot have it; what
// names the reserved thing in that message.
func (r *AppReconciler) reserve(ctx context.Context, app *cellv1.App, name, label, what string) (taken string, err error) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: cell.SystemNamespace,
		Labels: map[string]string{label: app.Name},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: cellv1.GroupVersion.String(), Kind: "App", Name: app.Name, UID: app.UID,
		}},
	}}
	switch err := r.Get(ctx, client.ObjectKeyFromObject(cm), cm); {
	case apierrors.IsNotFound(err):
		if err := r.Create(ctx, cm); apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("%s was just reserved, checking by whom", what)
		} else if err != nil {
			return "", err
		}
	case err != nil:
		return "", err
	}
	if owner := cm.Labels[label]; owner != app.Name {
		return fmt.Sprintf("%s is taken by app %s", what, owner), nil
	}
	if refs := cm.OwnerReferences; len(refs) != 1 || refs[0].UID != app.UID {
		return fmt.Sprintf("%s is still reserved by an earlier installation of %s", what, app.Name), nil
	}
	return "", nil
}

// release gives up the app's reservations under label except keep (none:
// all, when the app is removed).
func (r *AppReconciler) release(ctx context.Context, label, app string, keep ...string) error {
	var cms corev1.ConfigMapList
	if err := r.List(ctx, &cms, client.InNamespace(cell.SystemNamespace), client.MatchingLabels{label: app}); err != nil {
		return err
	}
	for i := range cms.Items {
		cm := &cms.Items[i]
		if slices.Contains(keep, cm.Name) {
			continue
		}
		if err := r.Delete(ctx, cm, client.Preconditions{UID: &cm.UID}); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}
