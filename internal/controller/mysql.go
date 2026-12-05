package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// An app's MariaDB or MySQL (E-301): Deployment, Service and volume
// cell-mysql in its namespace, running the engine's official image. Its
// first start makes the app's user and database from Secret cell-mysql
// (username, password) and root from Secret cell-mysql-root. A
// backup takes a dump into the app's restic snapshot; a restore loads it
// while the app is stopped, the database running.
const (
	mysqlName = "cell-mysql"
	// mysqlRoot holds the root password, which only the platform's dump
	// and load use.
	mysqlRoot = "cell-mysql-root"
	mysqlPort = 3306
	// dumpStage holds the dump in a backup or restore job; a claim name
	// never starts with a dot.
	dumpStage = resticDataRoot + "/.database"
)

// labelDatabase marks the database's Deployment, pods and volume: restic
// leaves the volume (it takes the dump), a restore leaves the database
// running to load it.
var labelDatabase = cellv1.GroupVersion.Group + "/database"

// annEngine on the volume names the engine whose files it holds.
var annEngine = cellv1.GroupVersion.Group + "/engine"

// MariaDBImage and MySQLImage are the engines' images, set once at start
// from MARIADB_IMAGE and MYSQL_IMAGE (pinned by digest, E-76).
var MariaDBImage, MySQLImage string

// mysqlEngine is what differs between the two: image, client tools and
// the prefix of the image's variables.
type mysqlEngine struct {
	image, client, dump, env string
	// upgrade makes a newer server upgrade the data files of an older one
	// at its start; MySQL does that by itself.
	upgrade []corev1.EnvVar
	// args of the server: MySQL keeps a binary log for 30 days by default,
	// which fills a small volume; the dump is the way back, not the log.
	args []string
}

func engineOf(app *cellv1.App) mysqlEngine {
	if app.Spec.Needs.Database.Engine == "mariadb" {
		return mysqlEngine{image: MariaDBImage, client: "mariadb", dump: "mariadb-dump", env: "MARIADB_", upgrade: []corev1.EnvVar{{Name: "MARIADB_AUTO_UPGRADE", Value: "1"}}}
	}
	return mysqlEngine{image: MySQLImage, client: "mysql", dump: "mysqldump", env: "MYSQL_", args: []string{"--skip-log-bin"}}
}

// mysqlUser is the app's user: MySQL takes at most 32 characters, and
// root is the server's.
func mysqlUser(app *cellv1.App) string {
	u := dbName(app)
	if u == "root" {
		u = "app_root"
	}
	if len(u) > 32 {
		u = u[:32]
	}
	return u
}

// ensureMySQL runs the app's MariaDB or MySQL until it answers and returns
// what templates see as .database, or removes the server of an app that no
// longer has one (its volume and credentials stay, like a database's).
func (r *AppReconciler) ensureMySQL(ctx context.Context, app *cellv1.App) (map[string]any, string, error) {
	ns := Namespace(app.Name)
	if !app.MySQL() {
		return nil, "", r.dropMySQL(ctx, ns)
	}
	// The server's own schemas are no app's.
	if slices.Contains([]string{"mysql", "sys", "information_schema", "performance_schema"}, dbName(app)) {
		return nil, "an app named " + app.Name + " cannot have a MariaDB or MySQL database: the server has a schema of that name", nil
	}
	if slices.ContainsFunc(app.Spec.Needs.Volumes, func(v cellv1.Volume) bool { return v.Name == mysqlName }) {
		return nil, "volume " + mysqlName + " is the database's: give the app's volume another name", nil
	}
	// A volume an earlier app of the namespace left holds another engine's
	// files: neither server reads the other's.
	var pvc corev1.PersistentVolumeClaim
	err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: mysqlName}, &pvc)
	if client.IgnoreNotFound(err) != nil {
		return nil, "", err
	}
	if e := pvc.Annotations[annEngine]; err == nil && e != app.Spec.Needs.Database.Engine {
		return nil, fmt.Sprintf("volume %s holds a %s database, not %s: remove it to start afresh", mysqlName, cmp.Or(e, "database of unknown engine"), app.Spec.Needs.Database.Engine), nil
	}
	// Its own Secret: one a Postgres of the namespace left stays Postgres's.
	// The root password apart: a chart may take the app's Secret whole.
	cred, err := r.ensureSecret(ctx, ns, mysqlName, corev1.SecretTypeOpaque,
		map[string]string{"username": mysqlUser(app), "password": token()})
	if err != nil {
		return nil, "", err
	}
	if _, err := r.ensureSecret(ctx, ns, mysqlRoot, corev1.SecretTypeOpaque, map[string]string{"rootPassword": token()}); err != nil {
		return nil, "", err
	}
	applied, err := r.apply(ctx, mysqlWorkload(app)...)
	if err != nil {
		return nil, "", err
	}
	var d appsv1.Deployment
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(findKind(applied, "Deployment").Object, &d); err != nil {
		return nil, "", err
	}
	if !rolledOut(&d) {
		return nil, "starting", nil
	}
	return map[string]any{"host": mysqlName + "." + ns + ".svc.cluster.local", "port": fmt.Sprint(mysqlPort),
		"name": dbName(app), "user": string(cred["username"]), "secretName": mysqlName, "scheme": "mysql"}, "", nil
}

// dropMySQL removes the server's Deployment and Service of ns, only the
// operator's own (a chart's of the name stays).
// ponytail: two reads per pass that mostly find nothing.
func (r *AppReconciler) dropMySQL(ctx context.Context, ns string) error {
	for _, o := range []client.Object{&corev1.Service{}, &appsv1.Deployment{}} {
		err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: mysqlName}, o)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if _, ours := o.GetLabels()[labelDatabase]; !ours || o.GetLabels()["app.kubernetes.io/managed-by"] != "cell-operator" {
			continue
		}
		if err := r.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func mysqlWorkload(app *cellv1.App) []client.Object {
	db, e := app.Spec.Needs.Database, engineOf(app)
	size := db.Size
	if size.IsZero() {
		size = resource.MustParse("1Gi")
	}
	request, limit := resource.MustParse("256Mi"), resource.MustParse("1Gi")
	if db.Memory != nil {
		request, limit = *db.Memory, *db.Memory
	}
	m := meta(app, mysqlName)
	m.Labels[labelDatabase] = app.Name
	vm := *m.DeepCopy()
	vm.Annotations = map[string]string{annEngine: db.Engine}
	// No app label on the pods: the app's Service never selects them.
	pods := map[string]string{labelDatabase: app.Name}
	from := func(secret, key string) *corev1.EnvVarSource {
		return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: key}}
	}
	port := intstr.FromInt32(mysqlPort)
	return []client.Object{
		&corev1.PersistentVolumeClaim{
			ObjectMeta: vm,
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}},
			},
		},
		&appsv1.Deployment{
			ObjectMeta: m,
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr(int32(1)),
				Selector: &metav1.LabelSelector{MatchLabels: pods},
				// The volume mounts on one pod at a time.
				Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: pods},
					Spec: corev1.PodSpec{EnableServiceLinks: ptr(false), Affinity: placement(app), Containers: []corev1.Container{{
						Name:  "database",
						Image: e.image,
						Args:  e.args,
						Env: append([]corev1.EnvVar{
							{Name: e.env + "ROOT_PASSWORD", ValueFrom: from(mysqlRoot, "rootPassword")},
							{Name: e.env + "DATABASE", Value: dbName(app)},
							{Name: e.env + "USER", ValueFrom: from(mysqlName, "username")},
							{Name: e.env + "PASSWORD", ValueFrom: from(mysqlName, "password")},
						}, e.upgrade...),
						Ports: []corev1.ContainerPort{{Name: "mysql", ContainerPort: mysqlPort}},
						// The image's first start runs a server without
						// network to set up: the port opens once it is done.
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: port}}, PeriodSeconds: 5},
						// A directory of the volume: the root of a fresh ext4
						// volume holds lost+found, and MySQL sets up only an
						// empty data directory.
						VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/var/lib/mysql", SubPath: "data"}},
						// ponytail: one size for every app; a field in
						// needs.database when an app needs more.
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceMemory: request},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: limit},
						},
					}}, Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: mysqlName}}}}},
				},
			},
		},
		&corev1.Service{
			ObjectMeta: m,
			Spec:       corev1.ServiceSpec{Selector: pods, Ports: []corev1.ServicePort{{Name: "mysql", Port: mysqlPort, TargetPort: port}}},
		},
	}
}

// The dump and its load reach the server as root, with the password in an
// option file, never on the command line. Both wait for the server: after
// a move it starts on a fresh volume, and a new pod's first connections are
// refused until the network policy admits it.
const (
	waitScript = `printf '[client]\npassword=%s\n' "$ROOT_PASSWORD" > /tmp/my.cnf
i=0
until "$CLIENT" --defaults-extra-file=/tmp/my.cnf -h "$HOST" -u root -e 'SELECT 1' >/dev/null 2>/tmp/err; do
  i=$((i + 1)); [ "$i" -lt 120 ] || { cat /tmp/err; echo "the database does not answer"; exit 1; }
  sleep 5
done
`
	dumpScript = waitScript + `"$DUMPER" --defaults-extra-file=/tmp/my.cnf -h "$HOST" -u root --single-transaction --routines --triggers --events \
  --add-drop-database --databases "$DATABASE" > "$STAGE/dump.sql.part"
mv "$STAGE/dump.sql.part" "$STAGE/dump.sql"`
	loadScript = waitScript + `"$CLIENT" --defaults-extra-file=/tmp/my.cnf -h "$HOST" -u root < "$STAGE/dump.sql"`
)

// withDump stages the app's MariaDB or MySQL in a backup or restore job: a
// backup dumps the app's database into /data/.database before restic runs,
// a restore lets restic fill it and loads the dump (it drops and makes the
// database again).
func withDump(job *batchv1.Job, app *cellv1.App, restore bool) {
	// Beside the database server, unless the app's volumes hold the job on
	// a machine (onNode wins): the dump then needs no traffic between
	// machines.
	if spec := &job.Spec.Template.Spec; pinnedNode(spec) == "" {
		spec.Affinity = &corev1.Affinity{PodAffinity: &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{labelDatabase: app.Name}}, TopologyKey: corev1.LabelHostname,
		}}}}
	}
	e := engineOf(app)
	script := dumpScript
	if restore {
		script = loadScript
	}
	c := corev1.Container{
		Name:    "database",
		Image:   e.image,
		Command: []string{"sh", "-c", "set -eu\n" + script},
		Env: []corev1.EnvVar{
			{Name: "ROOT_PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: mysqlRoot}, Key: "rootPassword"}}},
			{Name: "HOST", Value: mysqlName}, {Name: "DATABASE", Value: dbName(app)},
			{Name: "DUMPER", Value: e.dump}, {Name: "CLIENT", Value: e.client}, {Name: "STAGE", Value: dumpStage},
		},
	}
	stageIn(job, "dump", dumpStage, corev1.EnvVar{Name: "DUMP", Value: app.Spec.Needs.Database.Engine}, c, restore)
}

// stageIn adds a part of the app restic does not read itself to a backup or
// restore job, through an emptyDir at path: a backup runs c before restic,
// a restore after it. marker tells restic's script that the part is there.
func stageIn(job *batchv1.Job, volume, path string, marker corev1.EnvVar, c corev1.Container, restore bool) {
	spec := &job.Spec.Template.Spec
	spec.Volumes = append(spec.Volumes, corev1.Volume{Name: volume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	mount := corev1.VolumeMount{Name: volume, MountPath: path}
	c.VolumeMounts = append(c.VolumeMounts, mount)
	c.TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
	restic := &spec.Containers[0]
	if restore {
		// restic first, then the parts in parallel.
		if i := len(spec.InitContainers); i == 0 || spec.InitContainers[i-1].Name != "restic" {
			spec.InitContainers = append(spec.InitContainers, spec.Containers[0])
			spec.Containers = nil
		}
		restic = &spec.InitContainers[len(spec.InitContainers)-1]
		spec.Containers = append(spec.Containers, c)
	} else {
		spec.InitContainers = append(spec.InitContainers, c)
	}
	restic.VolumeMounts = append(restic.VolumeMounts, mount)
	restic.Env = append(restic.Env, marker)
}

// lostMySQL tells whether a move lost the volume of the app's MariaDB or
// MySQL, known by its label (a chart's volume of the name is the chart's).
func lostMySQL(rs *cellv1.Restore, app *cellv1.App) bool {
	return app.MySQL() && slices.ContainsFunc(rs.Status.Lost, isMySQLClaim)
}

func isMySQLClaim(l cellv1.LostClaim) bool {
	_, ok := l.Labels[labelDatabase]
	return l.Name == mysqlName && ok
}
