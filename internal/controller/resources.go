package controller

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
)

// LoginProxyImage is the login proxy in front of a proxy app (oauth2-proxy,
// E-207), set once at start from OAUTH2_PROXY_IMAGE.
var LoginProxyImage string

// PostgresImage is the operand image of every app database, set once at
// start from POSTGRES_IMAGE (pinned by digest, E-76). Empty (tests): the
// database operator picks its own default.
var PostgresImage string

// Names of objects the operator creates in an app namespace.
const (
	caConfigMap   = "cell-ca"
	dbCluster     = "db"
	dbCredentials = "db-credentials"
	oidcSecret    = "oidc"
	filesConfig   = "files"
	authMiddle    = "login"
	loginProxy    = "login-proxy"
	loginPort     = 4180
	// componentLabel marks the login proxy's pods and those of the jobs
	// that reach the backup gateway (backupClient).
	componentLabel = "app.kubernetes.io/component"
	backupClient   = "cell-backup"
	hibernateKey   = "cnpg.io/hibernation"
	helmDeployer   = "helm-deployer"
	appNetwork     = "cell-ingress"
	appEgress      = "cell-egress"
	cacheName      = "cell-cache"
	hostRoutes     = "cell-hosts"
	movedRoutes    = "cell-moved"
	cachePort      = 6379
	// traefikHTTPS is the ingress pods' HTTPS port (k3s's Traefik,
	// websecure) behind the Service's 443.
	traefikHTTPS = 8443
)

// Namespace of an app.
func Namespace(app string) string { return "app-" + app }

func labels(app *cellv1.App) map[string]string {
	return map[string]string{
		cellv1.LabelApp:                app.Name,
		"app.kubernetes.io/name":       app.Name,
		"app.kubernetes.io/managed-by": "cell-operator",
	}
}

func meta(app *cellv1.App, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: Namespace(app.Name), Labels: labels(app)}
}

// grants give the operator and the API their rights in the app's namespace
// (E-70): the operator's ClusterRole holds no writes in it, the API's no reads.
func grants(app *cellv1.App) []client.Object {
	bind := func(account, role string) client.Object {
		return &rbacv1.RoleBinding{
			ObjectMeta: meta(app, account),
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: account, Namespace: cell.SystemNamespace}},
		}
	}
	return []client.Object{bind("cell-operator", "cell-operator-app"), bind("cell-api", "cell-api-app")}
}

// namespaceObj is the app's namespace. Pods in it may not be privileged or
// use the host's paths, network or processes, whoever writes them (the
// operator or a chart): an app cannot reach past its namespace.
func namespaceObj(app *cellv1.App, retained bool) *corev1.Namespace {
	l := labels(app)
	l["pod-security.kubernetes.io/enforce"] = "baseline"
	if retained {
		l[cellv1.LabelRetained] = "true"
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: Namespace(app.Name), Labels: l}}
	if app.Spec.Owner != "" {
		ns.Annotations = map[string]string{cellv1.AnnotationOwner: app.Spec.Owner}
	}
	return ns
}

// network lets into an app's pods only its own namespace, the ingress
// (kube-system), the platform (cell-system: MCP gateway, operator) and the
// database operator. Other apps cannot reach it, so the login proxy's
// headers only ever come through the ingress or the gateway. A personal
// app's pods (all but its database's) reach out only to its namespace,
// DNS, the ingress (the cell's hosts resolve to it), public addresses on
// 80 and 443 and, with a bucket, the object storage's S3 port: nothing
// else of the cell (E-191, A-24, E-303). A copy's pods reach less (E-318):
// only its namespace, DNS and its bucket, and if it signs in by OIDC the
// ingress's HTTPS port, the way to the identity; its backup jobs the
// gateway.
func network(app *cellv1.App) []client.Object {
	objs := []client.Object{ingressPolicy(app)}
	copied := app.Spec.CopyOf != nil
	if app.Spec.Owner == "" && !copied {
		return objs
	}
	kube := func(key, value string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: "kube-system"}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{key: value}},
		}
	}
	public := networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0",
		Except: []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"}}}
	if app.Spec.Access.Auth.Mode == "proxy" {
		// The login proxy redeems the sign-in at the identity inside the cell.
		objs = append(objs, &networkingv1.NetworkPolicy{
			ObjectMeta: meta(app, loginProxy),
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{componentLabel: loginProxy}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress: []networkingv1.NetworkPolicyEgressRule{{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: cell.SystemNamespace}},
						PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "keycloak"}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Port: ptr(intstr.FromInt32(8080))}},
				}},
			},
		})
	}
	egress := []networkingv1.NetworkPolicyEgressRule{
		{To: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}, kube("k8s-app", "kube-dns"), kube("app.kubernetes.io/name", "traefik")}},
		{To: []networkingv1.NetworkPolicyPeer{public}, Ports: []networkingv1.NetworkPolicyPort{{Port: ptr(intstr.FromInt32(443))}, {Port: ptr(intstr.FromInt32(80))}}},
	}
	if copied {
		egress = []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}, kube("k8s-app", "kube-dns")}}}
		// The identity's address is the ingress's, so the copy reaches every
		// app's address with it, behind its sign-in as from outside: an app
		// that cannot reach the identity may not even start (Forgejo checks
		// its sign-in source at start).
		// ponytail: the whole ingress; a route of the identity's own if a
		// copy calling other apps turns up.
		if app.Spec.Access.Auth.Mode == "oidc" {
			egress = append(egress, networkingv1.NetworkPolicyEgressRule{
				To:    []networkingv1.NetworkPolicyPeer{kube("app.kubernetes.io/name", "traefik")},
				Ports: []networkingv1.NetworkPolicyPort{{Port: ptr(intstr.FromInt32(traefikHTTPS))}},
			})
		}
		objs = append(objs, &networkingv1.NetworkPolicy{
			ObjectMeta: meta(app, backupClient),
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{componentLabel: backupClient}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress: []networkingv1.NetworkPolicyEgressRule{{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: cell.SystemNamespace}},
						PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "backup-gateway"}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Port: ptr(intstr.FromInt32(8080))}},
				}},
			},
		})
	}
	return append(objs, &networkingv1.NetworkPolicy{
		ObjectMeta: meta(app, appEgress),
		Spec: networkingv1.NetworkPolicySpec{
			// Every pod of the namespace, also the cache's, which carry no app
			// label. Only the database's are left out: its operator's instance
			// manager talks to the Kubernetes API, and the app's own user is
			// no superuser, so it cannot make Postgres connect out.
			PodSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "cnpg.io/cluster", Operator: metav1.LabelSelectorOpDoesNotExist}}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      append(egress, bucketEgress(app)...),
		},
	})
}

// bucketEgress lets a personal app with a bucket reach the object
// storage's S3 port; its key reaches only its own bucket.
func bucketEgress(app *cellv1.App) []networkingv1.NetworkPolicyEgressRule {
	if !app.Spec.Needs.Bucket {
		return nil
	}
	return []networkingv1.NetworkPolicyEgressRule{{
		To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: cell.SystemNamespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": bucketBlock}},
		}},
		Ports: []networkingv1.NetworkPolicyPort{{Port: ptr(intstr.FromInt32(bucketS3Port))}},
	}}
}

func ingressPolicy(app *cellv1.App) *networkingv1.NetworkPolicy {
	from := []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}
	for _, ns := range []string{"kube-system", cell.SystemNamespace, "cnpg-system"} {
		from = append(from, networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{corev1.LabelMetadataName: ns},
		}})
	}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: meta(app, appNetwork),
		Spec: networkingv1.NetworkPolicySpec{
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: from}},
		},
	}
}

// caBundle holds the cell CA alone (ca.crt) and together with the public
// roots of the operator image (ca-certificates.crt), so apps trust both.
func caBundle(app *cellv1.App, cellCA, systemCAs []byte) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: meta(app, caConfigMap),
		Data:       map[string]string{"ca.crt": string(cellCA), "ca-certificates.crt": trustBundle(systemCAs, cellCA)},
	}
}

// dbName names the app's database and its owner. A copy keeps its
// original's (E-318): its database is the original's, recovered.
func dbName(app *cellv1.App) string { return strings.ReplaceAll(app.BackupApp(), "-", "_") }

// database is the app's single-instance CloudNativePG cluster as created.
// The owner role is managed, so its password always follows the
// db-credentials secret (also after restoring another cell's database).
// archive names the WAL archive; empty means the cell has no backup target.
func database(app *cellv1.App, archive string) *unstructured.Unstructured {
	size := app.Spec.Needs.Database.Size.String()
	if app.Spec.Needs.Database.Size.IsZero() {
		size = "1Gi"
	}
	spec := map[string]any{
		"instances": int64(1),
		"storage":   map[string]any{"size": size},
		"affinity":  map[string]any{"nodeAffinity": nodeAffinity(app)},
		"bootstrap": map[string]any{"initdb": map[string]any{
			"database": dbName(app), "owner": dbName(app),
			"secret": map[string]any{"name": dbCredentials},
		}},
		"managed": map[string]any{"roles": []any{ownerRole(app)}},
	}
	if PostgresImage != "" {
		spec["imageName"] = PostgresImage
	}
	if m := app.Spec.Needs.Database.Memory; m != nil {
		spec["resources"] = map[string]any{"requests": map[string]any{"memory": m.String()}, "limits": map[string]any{"memory": m.String()}}
	}
	if archive != "" {
		spec["plugins"] = []any{archiverPlugin(archive)}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "Cluster",
		"metadata":   map[string]any{"name": dbCluster, "namespace": Namespace(app.Name), "labels": toAny(labels(app))},
		"spec":       spec,
	}}
}

func ownerRole(app *cellv1.App) map[string]any {
	return map[string]any{
		"name": dbName(app), "ensure": "present", "login": true,
		"passwordSecret": map[string]any{"name": dbCredentials},
	}
}

// recoveryDatabase is the cluster recovered to the end of a base backup,
// archiving into a new WAL archive.
func recoveryDatabase(app *cellv1.App, from cellv1.DatabaseBackup, archive, restoreUID string) *unstructured.Unstructured {
	u := database(app, archive)
	u.SetAnnotations(map[string]string{restoreAnnotation: restoreUID})
	spec := u.Object["spec"].(map[string]any)
	spec["bootstrap"] = map[string]any{"recovery": map[string]any{
		"source": "origin", "database": dbName(app), "owner": dbName(app),
		"secret":         map[string]any{"name": dbCredentials},
		"recoveryTarget": map[string]any{"backupID": from.BackupID, "targetImmediate": true},
	}}
	spec["externalClusters"] = []any{map[string]any{
		"name": "origin",
		"plugin": map[string]any{"name": barmanPlugin, "parameters": map[string]any{
			"barmanObjectName": cryptStore, "serverName": from.ServerName,
		}},
	}}
	return u
}

func toAny(m map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// versionDigest is the digest of the current version, empty without one.
func versionDigest(app *cellv1.App) string { return string(app.Spec.Digests[app.Spec.Version]) }

// digestSuffix pins the image to the digest of the current version, if there
// is one. A digest of another version never applies.
func digestSuffix(app *cellv1.App) string {
	if d := versionDigest(app); d != "" {
		return "@" + d
	}
	return ""
}

// imageWorkload is the Deployment, Service, volumes and files of an image app.
// bridgeImage, if set, adds the loopback bridge of local cells (see bridge.go).
// credentials is the version of the app's credentials Secret: pods start
// again when it changes. routed are the service ports the app's published
// routes still reach.
func imageWorkload(app *cellv1.App, src cellv1.ImageSource, bridgeImage, credentials string, routed []int32) []client.Object {
	var objs []client.Object
	tag := src.Tag
	if tag == "" {
		tag = app.Spec.Version
	}
	image := src.Repository + ":" + tag + digestSuffix(app)
	// Every container trusts the cell CA and sees the app's files.
	shared := []corev1.EnvVar{
		{Name: "SSL_CERT_FILE", Value: "/etc/ssl/certs/ca-certificates.crt"},
		{Name: "REQUESTS_CA_BUNDLE", Value: "/etc/ssl/certs/ca-certificates.crt"},
		{Name: "NODE_EXTRA_CA_CERTS", Value: "/etc/cell/ca.crt"},
	}
	mounts := []corev1.VolumeMount{
		{Name: caConfigMap, MountPath: "/etc/ssl/certs/ca-certificates.crt", SubPath: "ca-certificates.crt", ReadOnly: true},
		{Name: caConfigMap, MountPath: "/etc/cell/ca.crt", SubPath: "ca.crt", ReadOnly: true},
	}
	volumes := []corev1.Volume{{Name: caConfigMap, VolumeSource: corev1.VolumeSource{
		ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: caConfigMap}},
	}}}

	var appMounts, fileMounts []corev1.VolumeMount
	for _, v := range app.Spec.Needs.Volumes {
		objs = append(objs, &corev1.PersistentVolumeClaim{
			ObjectMeta: meta(app, v.Name),
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: v.Size}},
			},
		})
		volumes = append(volumes, corev1.Volume{Name: "vol-" + v.Name, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: v.Name},
		}})
		if v.MountPath != "" {
			appMounts = append(appMounts, corev1.VolumeMount{Name: "vol-" + v.Name, MountPath: v.MountPath})
		}
	}

	hash := sha256.New()
	if len(src.Files) > 0 {
		cm := &corev1.ConfigMap{ObjectMeta: meta(app, filesConfig), Data: map[string]string{}}
		var items []corev1.KeyToPath
		for i, f := range src.Files {
			key := fmt.Sprintf("f%d", i)
			cm.Data[key] = f.Content
			mode := int32(0o644)
			if f.Executable {
				mode = 0o755
			}
			items = append(items, corev1.KeyToPath{Key: key, Path: key, Mode: &mode})
			fileMounts = append(fileMounts, corev1.VolumeMount{Name: filesConfig, MountPath: f.Path, SubPath: key, ReadOnly: true})
			_, _ = fmt.Fprintf(hash, "%s\x00%s\x00%v\x00", f.Path, f.Content, f.Executable)
		}
		objs = append(objs, cm)
		volumes = append(volumes, corev1.Volume{Name: filesConfig, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: filesConfig}, Items: items},
		}})
	}

	// Credentials come last: no env of the manifest replaces them (E-199).
	var creds []corev1.EnvVar
	for _, c := range app.Spec.Needs.Credentials {
		creds = append(creds, corev1.EnvVar{Name: c.Name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: cell.AppCredentialsSecret}, Key: c.Name,
		}}})
	}
	containers := []corev1.Container{{
		Name:         "app",
		Image:        image,
		Command:      src.Command,
		Args:         src.Args,
		Env:          mergeEnv(shared, src.Env, creds),
		Ports:        []corev1.ContainerPort{{Name: "http", ContainerPort: app.Spec.Access.Port}},
		VolumeMounts: slices.Concat(mounts, appMounts, fileMounts),
		Resources:    src.Resources,
	}}
	names := []string{"app"}
	for _, c := range src.Containers {
		img, env := c.Repository+":"+c.Tag, mergeEnv(shared, c.Env, creds)
		if c.Repository == "" {
			// The app's image: its settings too.
			img, env = image, mergeEnv(shared, src.Env, c.Env, creds)
			if c.Tag != "" {
				img = src.Repository + ":" + c.Tag
			}
		}
		own := slices.Concat(mounts, fileMounts)
		for _, m := range c.Mounts {
			own = append(own, corev1.VolumeMount{Name: "vol-" + m.Volume, MountPath: m.Path})
		}
		containers = append(containers, corev1.Container{
			Name: c.Name, Image: img, Command: c.Command, Args: c.Args,
			Env: env, VolumeMounts: own, Resources: c.Resources,
		})
		names = append(names, c.Name)
	}

	// No service links: Kubernetes would set <SERVICE>_PORT=tcp://... for
	// the app's own Service, which apps read as their own settings (Memos
	// takes MEMOS_PORT as its port).
	pod := corev1.PodSpec{Containers: containers, Volumes: volumes, EnableServiceLinks: ptr(false), Affinity: placement(app)}
	// The services of a Compose file call each other by name; in one pod
	// they are all at localhost, the app itself also as "app".
	if len(src.Containers) > 0 {
		pod.HostAliases = []corev1.HostAlias{{IP: "127.0.0.1", Hostnames: names}}
	}
	if bridgeImage != "" {
		pod.Containers = append(pod.Containers, corev1.Container{
			Name:  "localhost-bridge",
			Image: bridgeImage,
		})
		// The bridge listens on 443; allow it without root.
		pod.SecurityContext = &corev1.PodSecurityContext{Sysctls: []corev1.Sysctl{{Name: "net.ipv4.ip_unprivileged_port_start", Value: "0"}}}
	}
	selector := map[string]string{cellv1.LabelApp: app.Name}
	annotations := map[string]string{cellv1.GroupVersion.Group + "/files-hash": hex.EncodeToString(hash.Sum(nil))[:16]}
	if credentials != "" {
		annotations[cellv1.AnnotationCredentialsVersion] = credentials
	}
	objs = append(objs,
		&appsv1.Deployment{
			ObjectMeta: meta(app, app.Name),
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr(int32(1)),
				Selector: &metav1.LabelSelector{MatchLabels: selector},
				// Volumes are ReadWriteOnce: never run old and new pod together.
				Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels:      labels(app),
						Annotations: annotations,
					},
					Spec: pod,
				},
			},
		},
		&corev1.Service{
			ObjectMeta: meta(app, app.Name),
			Spec: corev1.ServiceSpec{
				Selector: selector,
				// By number: any container of the pod may serve it (a web
				// server in front of the app).
				Ports: servicePorts(app, routed),
			},
		},
	)
	return objs
}

// servicePorts are the web port of an image app's service, each other port
// an extra host reaches on it (E-228), the port of its context check
// (E-241) and the ports its published routes still reach: routes follow
// once the changed workload is ready, so a moved host or web port keeps its
// old port until then.
func servicePorts(app *cellv1.App, routed []int32) []corev1.ServicePort {
	var want []int32
	if c := app.Spec.ContextCheck; c != nil && c.Port != 0 {
		want = append(want, c.Port)
	}
	for _, h := range app.Spec.Access.Hosts {
		if svc, err := cellv1.ServiceName(cmp.Or(h.Service, app.Spec.Access.Service), app.Name); err == nil && svc == app.Name {
			want = append(want, cmp.Or(h.Port, app.Spec.Access.Port))
		}
	}
	ports := []corev1.ServicePort{{Name: "http", Port: app.Spec.Access.Port, TargetPort: intstr.FromInt32(app.Spec.Access.Port)}}
	for _, port := range append(want, routed...) {
		if !slices.ContainsFunc(ports, func(p corev1.ServicePort) bool { return p.Port == port }) {
			ports = append(ports, corev1.ServicePort{Name: fmt.Sprintf("port-%d", port), Port: port, TargetPort: intstr.FromInt32(port)})
		}
	}
	return ports
}

// envRef matches $(VAR), or $$, which escapes a dollar ($$(VAR) is no reference).
var envRef = regexp.MustCompile(`\$\$|\$\(([^)]+)\)`)

// mergeEnv joins env lists. A later variable replaces an earlier one of the
// same name (Kubernetes rejects two of one name); defaults come last and
// never replace what the app sets. Kubernetes expands $(VAR) only from
// variables before it, so each variable moves behind the ones it references;
// the rest keeps its order.
func mergeEnv(defaults []corev1.EnvVar, lists ...[]corev1.EnvVar) []corev1.EnvVar {
	var vars []corev1.EnvVar
	at := func(name string) int {
		return slices.IndexFunc(vars, func(e corev1.EnvVar) bool { return e.Name == name })
	}
	for _, l := range lists {
		for _, e := range l {
			if i := at(e.Name); i >= 0 {
				vars[i] = e
			} else {
				vars = append(vars, e)
			}
		}
	}
	for _, e := range defaults {
		if at(e.Name) < 0 {
			vars = append(vars, e)
		}
	}
	out := make([]corev1.EnvVar, 0, len(vars))
	seen := make([]bool, len(vars))
	var visit func(int)
	visit = func(i int) {
		if seen[i] { // placed, or a cycle that no order resolves
			return
		}
		seen[i] = true
		for _, m := range envRef.FindAllStringSubmatch(vars[i].Value, -1) {
			if j := at(m[1]); m[1] != "" && j >= 0 {
				visit(j)
			}
		}
		out = append(out, vars[i])
	}
	for i := range vars {
		visit(i)
	}
	return out
}

// CacheImage is the Valkey image of every app cache, set once at start from
// VALKEY_IMAGE (pinned by digest, E-76).
var CacheImage string

// cacheWorkload is the app's Valkey: a Deployment and Service cell-cache,
// its password in the Secret cell-cache. The pods carry no app label, so the
// app's Service never selects them.
func cacheWorkload(app *cellv1.App) []client.Object {
	mem := app.Spec.Needs.Cache.Memory
	if mem.IsZero() {
		mem = resource.MustParse("256Mi")
	}
	pods := map[string]string{cellv1.GroupVersion.Group + "/cache": app.Name}
	port := intstr.FromInt32(cachePort)
	return []client.Object{
		&appsv1.Deployment{
			ObjectMeta: meta(app, cacheName),
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr(int32(1)),
				Selector: &metav1.LabelSelector{MatchLabels: pods},
				// Never two caches at once: a queue or a lock would split.
				Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: pods},
					Spec: corev1.PodSpec{EnableServiceLinks: ptr(false), Affinity: placement(app), Containers: []corev1.Container{{
						Name:  "valkey",
						Image: CacheImage,
						// Memory only: no snapshots, no append log. A quarter of
						// the limit stays free for the server itself.
						Args: []string{"--requirepass", "$(PASSWORD)", "--maxmemory", fmt.Sprint(mem.Value() * 3 / 4),
							"--maxmemory-policy", "noeviction", "--save", "", "--appendonly", "no"},
						Env: []corev1.EnvVar{{Name: "PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: cacheName}, Key: "password"}}}},
						Ports:          []corev1.ContainerPort{{Name: "valkey", ContainerPort: cachePort}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: port}}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceMemory: mem},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: mem},
						},
					}}},
				},
			},
		},
		&corev1.Service{
			ObjectMeta: meta(app, cacheName),
			Spec:       corev1.ServiceSpec{Selector: pods, Ports: []corev1.ServicePort{{Name: "valkey", Port: cachePort, TargetPort: port}}},
		},
	}
}

// serverLabel marks the cell's first machine, where the platform runs
// (E-61, E-240).
const serverLabel = "node-role.kubernetes.io/control-plane"

// elsewhere has an app's pods prefer joined machines, which carry the load,
// so the first machine keeps its room for the platform (E-240). A cell of
// one machine runs them there.
func elsewhere() *corev1.Affinity {
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
			Weight: 100,
			Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: serverLabel, Operator: corev1.NodeSelectorOpDoesNotExist},
			}},
		}},
	}}
}

// placement keeps the app's pods on the machines it may run on (E-350):
// those its images run on (E-112), in its site, trusted ones for a
// sensitive app and never a trusted one for a personal app; among them it
// prefers joined machines (E-240). cell.Allows is the same rule.
// ponytail: one architecture or both known ones; a third needs In.
func placement(app *cellv1.App) *corev1.Affinity {
	a := elsewhere()
	in := func(key string, v ...string) corev1.NodeSelectorRequirement {
		return corev1.NodeSelectorRequirement{Key: key, Operator: corev1.NodeSelectorOpIn, Values: v}
	}
	var req []corev1.NodeSelectorRequirement
	if len(app.Spec.Architectures) == 1 {
		req = append(req, in(corev1.LabelArchStable, string(app.Spec.Architectures[0])))
	}
	if site := app.Spec.Placement.Site; site != "" {
		req = append(req, in(cell.LabelSite, site))
	}
	if app.Spec.Placement.Sensitive {
		req = append(req, in(cell.LabelTrusted, "true"))
	}
	if app.Spec.Owner != "" {
		req = append(req, corev1.NodeSelectorRequirement{Key: cell.LabelTrusted, Operator: corev1.NodeSelectorOpDoesNotExist})
	}
	if len(req) > 0 {
		a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: req}}}
	}
	return a
}

// nodeAffinity is placement's node affinity as plain JSON values, for the
// database's cluster and a chart's workloads.
func nodeAffinity(app *cellv1.App) map[string]any {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(placement(app).NodeAffinity)
	if err != nil {
		panic(err) // a typed NodeAffinity always converts
	}
	return m
}

// helmWorkload is the chart source and Flux HelmRelease of a Helm app.
// PersistentVolumeClaims of the chart are kept on uninstall (data stays).
//
// The source's name is derived from what it points to (repository, and for
// OCI chart and version). Any source change therefore renames the source,
// which changes the HelmRelease spec: readiness for the HelmRelease's
// current generation then always means "deployed from the current source".
func helmWorkload(app *cellv1.App, src cellv1.HelmSource, credentials string) ([]client.Object, error) {
	ns := Namespace(app.Name)
	m := func(apiVersion, kind, name string, spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": apiVersion, "kind": kind,
			"metadata": map[string]any{"name": name, "namespace": ns, "labels": toAny(labels(app))},
			"spec":     spec,
		}}
	}
	release := map[string]any{
		"interval": "10m",
		// Flux deploys the chart as the app's own deployer, which may change
		// only the app's namespace (not the cluster, as Flux itself may).
		"serviceAccountName": helmDeployer,
		// Never left suspended by the operator, and drift (e.g. workloads a
		// restore scaled to zero) is put back to the chart's state.
		"suspend":        false,
		"driftDetection": map[string]any{"mode": "enabled"},
		// A failed install or upgrade is tried again every five minutes
		// instead of stalling for good: the cause is often gone by then (a
		// volume that attaches again, E-243).
		"install": map[string]any{"strategy": map[string]any{"name": "RetryOnFailure"}},
		"upgrade": map[string]any{"strategy": map[string]any{"name": "RetryOnFailure"}},
	}
	patches := []any{map[string]any{
		"target": map[string]any{"kind": "PersistentVolumeClaim"},
		"patch":  "apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n  name: any\n  annotations:\n    helm.sh/resource-policy: keep\n",
	}}
	// The chart's pods run where the app may run, joined machines first
	// (E-240, E-350).
	for _, kind := range []string{"Deployment", "StatefulSet", "Job"} {
		api := "apps/v1"
		if kind == "Job" {
			api = "batch/v1"
		}
		patch, err := json.Marshal(map[string]any{"apiVersion": api, "kind": kind, "metadata": map[string]any{"name": "any"},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"affinity": map[string]any{"nodeAffinity": nodeAffinity(app)}}}}})
		if err != nil {
			return nil, err
		}
		patches = append(patches, map[string]any{"target": map[string]any{"kind": kind}, "patch": string(patch)})
	}
	// Its pods restart when people enter a credential anew, as an image
	// app's do.
	if credentials != "" {
		for _, kind := range []string{"Deployment", "StatefulSet", "DaemonSet"} {
			patches = append(patches, map[string]any{
				"target": map[string]any{"kind": kind},
				"patch":  fmt.Sprintf("apiVersion: apps/v1\nkind: %s\nmetadata:\n  name: any\nspec:\n  template:\n    metadata:\n      annotations:\n        %s: %q\n", kind, cellv1.AnnotationCredentialsVersion, credentials),
			})
		}
	}
	release["postRenderers"] = []any{map[string]any{"kustomize": map[string]any{"patches": patches}}}
	if src.Values != nil {
		var values map[string]any
		if err := json.Unmarshal(src.Values.Raw, &values); err != nil {
			return nil, fmt.Errorf("helm values: %w", err)
		}
		release["values"] = values
	}
	var source *unstructured.Unstructured
	if strings.HasPrefix(src.Repo, "oci://") {
		name := sourceName(app, src.Repo, src.Chart, src.Version)
		source = m("source.toolkit.fluxcd.io/v1", "OCIRepository", name, map[string]any{
			"interval": "1h",
			"url":      strings.TrimSuffix(src.Repo, "/") + "/" + src.Chart,
			"ref":      map[string]any{"tag": src.Version},
			"layerSelector": map[string]any{
				"mediaType": "application/vnd.cncf.helm.chart.content.v1.tar+gzip", "operation": "copy",
			},
		})
		release["chartRef"] = map[string]any{"kind": "OCIRepository", "name": name}
	} else {
		name := sourceName(app, src.Repo)
		source = m("source.toolkit.fluxcd.io/v1", "HelmRepository", name, map[string]any{"interval": "1h", "url": src.Repo})
		release["chart"] = map[string]any{"spec": map[string]any{
			"chart": src.Chart, "version": src.Version,
			"sourceRef": map[string]any{"kind": "HelmRepository", "name": name},
		}}
	}
	if app.Spec.CopyOf != nil {
		// The chart names the copy's volumes as its original's, so the
		// backup's volumes find theirs (E-318).
		release["releaseName"] = app.BackupApp()
	}
	deployer := &corev1.ServiceAccount{ObjectMeta: meta(app, helmDeployer)}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: meta(app, helmDeployer),
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "admin"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: helmDeployer, Namespace: ns}},
	}
	return []client.Object{deployer, binding, source, m("helm.toolkit.fluxcd.io/v2", "HelmRelease", app.Name, release)}, nil
}

func sourceName(app *cellv1.App, parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return app.Name + "-" + hex.EncodeToString(h[:])[:8]
}

// certificate for the app's hosts from the cell issuer, in the Secret of
// its name. The operator owns it (instead of the ingress annotation) so it
// can wait for its issuance.
func certificate(app *cellv1.App, name string, hosts []string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": map[string]any{"name": name, "namespace": Namespace(app.Name), "labels": toAny(labels(app))},
		"spec": map[string]any{
			"secretName": name,
			"dnsNames":   toAnySlice(hosts),
			"issuerRef":  map[string]any{"kind": "ClusterIssuer", "name": cell.Issuer},
		},
	}}
}

// extraHost is a host of access.hosts as the routes serve it.
type extraHost struct {
	cellv1.Host
	FQDN, Service string
	// PortName names the TCP port of a service the app makes, when it has
	// a name.
	PortName string
}

// extraHosts resolves the app's hosts of access.hosts: their names, kinds,
// ports and services. A host's service reads the app's name only, like a
// port's: no change moves a host onto other pods. wait says what is wrong.
func extraHosts(app *cellv1.App, cfg cell.Config) (hosts []extraHost, wait string) {
	for _, h := range app.Spec.Access.Hosts {
		tmpl := cmp.Or(h.Service, app.Spec.Access.Service)
		svc, err := cellv1.ServiceName(tmpl, app.Name)
		if err != nil {
			return nil, "host " + h.Name + ": service " + tmpl + " reads only the app's name and namespace: " + err.Error()
		}
		if errs := validation.IsDNS1123Label(svc); len(errs) > 0 {
			return nil, "host " + h.Name + ": " + svc + " is not a service name: " + strings.Join(errs, "; ")
		}
		h.Kind, h.Port = cmp.Or(h.Kind, "http"), cmp.Or(h.Port, app.Spec.Access.Port)
		hosts = append(hosts, extraHost{Host: h, FQDN: cfg.Host(h.Subdomain), Service: svc})
	}
	return hosts, ""
}

// ingress publishes the app under its subdomain and its extra hosts with its
// certificate: http hosts on its Ingress, tcp hosts on a TCP route whose TLS
// ends at the ingress. Proxy apps (never with extra hosts) go through the
// login proxy's middleware (loginProxyObjects). A live own domain (E-330)
// leads to the app as its subdomain does, with its own certificate; the
// subdomain stays the first rule.
func ingress(app *cellv1.App, host, svc string, extra []extraHost, domain string) []client.Object {
	prefix := networkingv1.PathTypePrefix
	rule := func(host, path, service string, port int32) networkingv1.IngressRule {
		return networkingv1.IngressRule{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
			Paths: []networkingv1.HTTPIngressPath{{Path: path, PathType: &prefix, Backend: networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{Name: service, Port: networkingv1.ServiceBackendPort{Number: port}},
			}}},
		}}}
	}
	ing := &networkingv1.Ingress{
		ObjectMeta: meta(app, app.Name),
		Spec: networkingv1.IngressSpec{
			IngressClassName: ptr("traefik"),
			TLS:              []networkingv1.IngressTLS{{Hosts: []string{host}, SecretName: app.Name + "-tls"}},
			Rules:            []networkingv1.IngressRule{rule(host, "/", svc, app.Spec.Access.Port)},
		},
	}
	names := []string{host}
	var routes []any
	for _, h := range extra {
		names = append(names, h.FQDN)
		if h.Kind == "tcp" {
			port := any(int64(h.Port))
			if h.PortName != "" {
				port = h.PortName
			}
			routes = append(routes, map[string]any{
				"match":    "HostSNI(`" + h.FQDN + "`)",
				"services": []any{map[string]any{"name": h.Service, "port": port}},
			})
			continue
		}
		r := rule(h.FQDN, "/", h.Service, h.Port)
		if h.PortName != "" {
			r.HTTP.Paths[0].Backend.Service.Port = networkingv1.ServiceBackendPort{Name: h.PortName}
		}
		ing.Spec.Rules = append(ing.Spec.Rules, r)
		ing.Spec.TLS[0].Hosts = append(ing.Spec.TLS[0].Hosts, h.FQDN)
	}
	if domain != "" {
		ing.Spec.Rules = append(ing.Spec.Rules, rule(domain, "/", svc, app.Spec.Access.Port))
		ing.Spec.TLS = append(ing.Spec.TLS, networkingv1.IngressTLS{Hosts: []string{domain}, SecretName: domainCert(app, domain)})
	}
	objs := []client.Object{certificate(app, app.Name+"-tls", names), ing}
	if routes != nil {
		objs = append(objs, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRouteTCP",
			"metadata": map[string]any{"name": hostRoutes, "namespace": Namespace(app.Name), "labels": toAny(labels(app))},
			"spec": map[string]any{
				"entryPoints": []any{"websecure"},
				"routes":      routes,
				"tls":         map[string]any{"secretName": app.Name + "-tls"},
			},
		}})
	}
	ing.Annotations = map[string]string{}
	if app.Spec.Access.Auth.Mode != "proxy" {
		return objs
	}
	ing.Annotations["traefik.ingress.kubernetes.io/router.middlewares"] = Namespace(app.Name) + "-" + authMiddle + "@kubernetescrd"
	return objs
}

// loginProxyObjects put an oauth2-proxy in front of a proxy app (E-207):
// Traefik asks it about every request (forward auth); it sends who is not
// signed in to the identity and passes the person on as headers. Its own
// paths (/oauth2: callback, sign-out) bypass the check. It redeems the
// sign-in at the identity inside the cell; the browser goes to the public
// one. An app open to some accounts lets in only those with its access
// role, checked again at each token refresh (5 minutes). It sends a sign-in
// back to the host it started at: the subdomain or the app's live own
// domain.
func loginProxyObjects(app *cellv1.App, host, domain, authHost string) []client.Object {
	// No app label: the app's services select by it.
	pods := map[string]string{componentLabel: loginProxy}
	issuer := keycloak.Issuer("https://" + authHost)
	inside := "http://keycloak." + cell.SystemNamespace + ".svc.cluster.local:8080/realms/" + keycloak.Realm + "/protocol/openid-connect/"
	args := []string{
		"--provider=keycloak-oidc", "--client-id=" + app.Name,
		"--whitelist-domain=" + host,
		"--oidc-issuer-url=" + issuer, "--skip-oidc-discovery", "--login-url=" + issuer + "/protocol/openid-connect/auth",
		"--redeem-url=" + inside + "token", "--oidc-jwks-url=" + inside + "certs",
		"--profile-url=" + inside + "userinfo", "--validate-url=" + inside + "userinfo",
		"--upstream=static://202", "--reverse-proxy", "--set-xauthrequest", "--skip-provider-button",
		"--code-challenge-method=S256", "--cookie-refresh=5m", "--cookie-expire=24h",
		// People need no mail address: the username stands in for it.
		"--scope=openid profile", "--oidc-email-claim=preferred_username", "--insecure-oidc-allow-unverified-email", "--email-domain=*",
		fmt.Sprintf("--http-address=0.0.0.0:%d", loginPort),
	}
	if domain != "" {
		args = append(args, "--whitelist-domain="+domain)
	}
	if len(app.Spec.Access.Groups) > 0 || app.Spec.Owner != "" {
		args = append(args, "--allowed-role="+app.Name+":access")
	}
	callback := func(host string) networkingv1.IngressRule {
		return networkingv1.IngressRule{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
			Paths: []networkingv1.HTTPIngressPath{{Path: "/oauth2", PathType: ptr(networkingv1.PathTypePrefix), Backend: networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{Name: loginProxy, Port: networkingv1.ServiceBackendPort{Number: loginPort}},
			}}},
		}}}
	}
	callbacks := &networkingv1.Ingress{
		ObjectMeta: meta(app, loginProxy),
		Spec: networkingv1.IngressSpec{
			IngressClassName: ptr("traefik"),
			TLS:              []networkingv1.IngressTLS{{Hosts: []string{host}, SecretName: app.Name + "-tls"}},
			Rules:            []networkingv1.IngressRule{callback(host)},
		},
	}
	if domain != "" {
		callbacks.Spec.TLS = append(callbacks.Spec.TLS, networkingv1.IngressTLS{Hosts: []string{domain}, SecretName: domainCert(app, domain)})
		callbacks.Spec.Rules = append(callbacks.Spec.Rules, callback(domain))
	}
	secret := func(env, key string) corev1.EnvVar {
		return corev1.EnvVar{Name: env, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: loginProxy}, Key: key}}}
	}
	port := intstr.FromInt32(loginPort)
	return []client.Object{
		&appsv1.Deployment{
			ObjectMeta: meta(app, loginProxy),
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr(int32(1)),
				Selector: &metav1.LabelSelector{MatchLabels: pods},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: pods},
					// The login stays with the platform (E-240).
					Spec: corev1.PodSpec{EnableServiceLinks: ptr(false), AutomountServiceAccountToken: ptr(false), NodeSelector: map[string]string{serverLabel: "true"}, Containers: []corev1.Container{{
						Name: "proxy", Image: LoginProxyImage, Args: args,
						Env:            []corev1.EnvVar{secret("OAUTH2_PROXY_CLIENT_SECRET", "client-secret"), secret("OAUTH2_PROXY_COOKIE_SECRET", "cookie-secret")},
						Ports:          []corev1.ContainerPort{{Name: "http", ContainerPort: loginPort}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/ping", Port: port}}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
						},
						SecurityContext: &corev1.SecurityContext{
							RunAsUser: ptr(int64(65532)), RunAsNonRoot: ptr(true), ReadOnlyRootFilesystem: ptr(true),
							AllowPrivilegeEscalation: ptr(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}}},
				},
			},
		},
		&corev1.Service{
			ObjectMeta: meta(app, loginProxy),
			Spec:       corev1.ServiceSpec{Selector: pods, Ports: []corev1.ServicePort{{Name: "http", Port: loginPort, TargetPort: port}}},
		},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
			"metadata": map[string]any{"name": authMiddle, "namespace": Namespace(app.Name), "labels": toAny(labels(app))},
			"spec": map[string]any{"forwardAuth": map[string]any{
				"address":             fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/", loginProxy, Namespace(app.Name), loginPort),
				"trustForwardHeader":  true,
				"authResponseHeaders": toAnySlice(proxyHeaders),
			}},
		}},
		callbacks,
	}
}

// proxyHeaders name the person the login proxy let in (auth mode proxy).
// Apps may trust them; the MCP gateway sets the first and removes the rest.
var proxyHeaders = []string{cell.UserHeader, "X-Auth-Request-User", "X-Auth-Request-Email", "X-Auth-Request-Groups"}

func toAnySlice(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

func ptr[T any](v T) *T { return &v }
