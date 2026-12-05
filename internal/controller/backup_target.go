package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

const (
	checkJobName   = "backup-target-check"
	recheckJobName = "backup-target-recheck"
	backupGateway  = "backup-gateway"
	// checkSeconds bounds the check: a target that does not answer fails it.
	checkSeconds = 120
	// The target in use is checked again every recheckEvery, and
	// recheckAgain after a failed check: one failure alone warns nobody.
	recheckEvery = time.Hour
	recheckAgain = 10 * time.Minute
)

// annotationTarget on the gateway's pod template restarts it with a new
// target: rclone reads its configuration only at start.
var annotationTarget = cellv1.GroupVersion.Group + "/backup-target"

// BackupTargetReconciler sets the target an admin asked for through the
// API (Secret cell.BackupTargetRequest) once a Job could write to it and
// delete again, and tells what the target is in ConfigMap
// cell.BackupTargetStatus, whoever set it (bootstrap too). A failed check
// leaves the target as it was; that is the rollback.
type BackupTargetReconciler struct {
	client.Client
	// Reader reads the request and the status past the cache: right after
	// a check ended, the cache may still show its request, and a stale
	// read would start the check again.
	Reader      client.Reader
	RcloneImage string
	Now         func() time.Time
	// ScanHostKeys reads an SFTP server's host keys; nil: scanHostKeys.
	ScanHostKeys func(ctx context.Context, host string, port int) ([]byte, error)
}

func (r *BackupTargetReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func system(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: cell.SystemNamespace, Name: name}
}

func (r *BackupTargetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	one := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: system(cell.BackupTargetStatus)}}
	})
	named := func(names ...string) builder.Predicates {
		return builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetNamespace() == cell.SystemNamespace && slices.Contains(names, o.GetName())
		}))
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("backup-target").
		Watches(&corev1.Secret{}, one, named(cell.BackupTargetSecret, cell.BackupTargetRequest)).
		Watches(&batchv1.Job{}, one, named(checkJobName, recheckJobName)).
		Complete(r)
}

func (r *BackupTargetReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	var target corev1.Secret
	if err := r.Get(ctx, system(cell.BackupTargetSecret), &target); err != nil {
		// Bootstrap writes it before the operator runs; the watch brings it.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	var before cell.BackupTarget
	var cm corev1.ConfigMap
	answered := ""
	if err := r.Reader.Get(ctx, system(cell.BackupTargetStatus), &cm); err == nil {
		answered = cm.Data[cell.BackupTargetStatusRequestKey]
		if raw := cm.Data[cell.BackupTargetStatusKey]; raw != "" {
			if err := json.Unmarshal([]byte(raw), &before); err != nil {
				return ctrl.Result{}, err
			}
		}
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	check, done, recheck, after := before.Check, false, before.Recheck, time.Duration(0)
	var req corev1.Secret
	err := r.Reader.Get(ctx, system(cell.BackupTargetRequest), &req)
	switch {
	case apierrors.IsNotFound(err):
		// A switch without its request would hold the gateway forever.
		if err := r.clearSwitching(ctx); err != nil {
			return ctrl.Result{}, err
		}
		// A check without its request can never end otherwise.
		if check != nil && check.State == cell.CheckRunning {
			ended := *check
			ended.State, ended.Message, ended.At = cell.CheckFailed, "the request went away before the check ended; ask again", r.now().UTC().Truncate(time.Millisecond)
			check = &ended
			if err := r.deleteJob(ctx, checkJobName); err != nil {
				return ctrl.Result{}, err
			}
		}
		if recheck, after, err = r.recheck(ctx, &target, recheck); err != nil {
			return ctrl.Result{}, err
		}
	case err != nil:
		return ctrl.Result{}, err
	default:
		if check, done, err = r.check(ctx, &target, &req); err != nil {
			return ctrl.Result{}, err
		}
		answered = string(req.UID)
		// A target that just passed needs no recheck for an hour.
		if done && check.State == cell.CheckPassed {
			recheck = check
		}
	}
	status := cell.DescribeBackupTarget(target.Data)
	status.Check, status.Recheck = check, recheck
	raw, err := json.Marshal(status)
	if err != nil {
		return ctrl.Result{}, err
	}
	data := map[string]string{cell.BackupTargetStatusKey: string(raw)}
	if answered != "" {
		data[cell.BackupTargetStatusRequestKey] = answered
	}
	apply := corev1ac.ConfigMap(cell.BackupTargetStatus, cell.SystemNamespace).WithData(data)
	if err := r.Apply(ctx, apply, client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		return ctrl.Result{}, err
	}
	if !done {
		if check != nil && check.State == cell.CheckRunning {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return ctrl.Result{RequeueAfter: after}, nil
	}
	// The request goes last: until it is gone, a retry repeats the steps
	// above, each of which may run twice.
	if err := r.deleteJob(ctx, checkJobName); err != nil {
		return ctrl.Result{}, err
	}
	uid := req.UID
	return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, &req, client.Preconditions{UID: &uid}))
}

func (r *BackupTargetReconciler) clearSwitching(ctx context.Context) error {
	l, err := readLock(ctx, r.Reader)
	if err != nil || l.switching == "" {
		return err
	}
	l.switching = ""
	return l.write(ctx, r)
}

func (r *BackupTargetReconciler) deleteJob(ctx context.Context, name string) error {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: name}}
	return client.IgnoreNotFound(r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
}

// check runs the check of a request and, once it passed, sets the target
// (target is updated in place). done: the request is answered.
func (r *BackupTargetReconciler) check(ctx context.Context, target, req *corev1.Secret) (*cell.BackupCheck, bool, error) {
	q := cell.RequestFrom(req.Data)
	// The API checked it too; the request is checked here again, whoever
	// wrote it (the installer does as well).
	invalid := q.Check()
	prefix := q.Prefix
	if prefix == "" {
		prefix = string(target.Data["prefix"])
	}
	if prefix == "" {
		cfg, err := cell.LoadConfig(ctx, r)
		if err != nil {
			return nil, false, err
		}
		prefix = cfg.Domain
	}
	root := q.Root(prefix)
	running := &cell.BackupCheck{State: cell.CheckRunning, Target: q.Where(root), By: string(req.Data["requester"])}
	ended := func(state, msg string) (*cell.BackupCheck, bool, error) {
		c := *running
		// After the time it was asked at, also when the API's clock is
		// ahead: the console tells checks apart by it.
		c.State, c.Message, c.At = state, msg, r.now().UTC().Truncate(time.Millisecond)
		if !c.At.After(running.At) {
			c.At = running.At.Add(time.Millisecond)
		}
		return &c, true, nil
	}
	at, err := time.Parse(time.RFC3339Nano, string(req.Data["requestedAt"]))
	if err != nil {
		return ended(cell.CheckFailed, "the request has no valid time; ask again")
	}
	running.At = at
	if invalid != nil {
		return ended(cell.CheckFailed, invalid.Error())
	}
	conf, key := q.Conf(), []byte(q.PrivateKey)
	// An SFTP server's host keys, read once at the first check: from then
	// on the cell trusts only those (E-121).
	known := []byte(nil)
	if q.Type == cell.TargetSFTP {
		if known = req.Data["knownHosts"]; len(known) == 0 {
			scan := r.ScanHostKeys
			if scan == nil {
				scan = scanHostKeys
			}
			if known, err = scan(ctx, q.Host, q.Port); err != nil {
				return ended(cell.CheckFailed, err.Error())
			}
		}
	}
	// The check Job reads the conf and the host keys from the request.
	if string(req.Data["rclone.conf"]) != conf || !bytes.Equal(req.Data["knownHosts"], known) {
		req.Data["rclone.conf"] = []byte(conf)
		setKey(req.Data, "knownHosts", known)
		if err := r.Update(ctx, req); err != nil {
			return nil, false, err
		}
	}

	job := checkJob(checkJobName, cell.BackupTargetRequest, r.RcloneImage, root)
	if ok, err := ensureChild(ctx, r, job, string(req.UID)); err != nil || !ok {
		return running, false, err
	}
	finished, out, err := jobResult(ctx, r, job)
	if !finished {
		return running, false, err
	}
	if err != nil {
		return ended(cell.CheckFailed, checkMessage(job, out, q.AccessKey, q.SecretKey, q.Password, cell.Obscure(q.Password)))
	}

	waiting := func(msg string) (*cell.BackupCheck, bool, error) {
		w := *running
		w.Message = cell.CheckSwitching + msg
		return &w, false, nil
	}
	// Passed. The target switches only under the gateway's lock (see
	// gateway_lock.go), and each step below may run again after a crash.
	uid := string(req.UID)
	l, err := readLock(ctx, r.Reader)
	if err != nil {
		return nil, false, err
	}
	switched := string(target.Data["rclone.conf"]) == conf && string(target.Data["root"]) == root &&
		bytes.Equal(target.Data["knownHosts"], known) && bytes.Equal(target.Data["privateKey"], key)
	if l.switching != uid && (!switched || l.switching != "") {
		// Only one request exists: another request's switching is stale.
		// Taken first, so no new run starts: a steady stream of runs cannot
		// hold the switch off.
		l.switching = uid
		if err := l.write(ctx, r); err != nil {
			return nil, false, err
		}
	}
	if l.switching == uid {
		// Runs that started before wait to the end.
		var live []string
		for _, u := range l.users {
			in, err := usesGateway(ctx, r.Reader, u)
			if err != nil {
				return nil, false, err
			}
			if in {
				live = append(live, u)
			}
		}
		if len(live) != len(l.users) {
			l.users = live
			if err := l.write(ctx, r); err != nil {
				return nil, false, err
			}
		}
		if len(live) > 0 {
			return waiting(fmt.Sprintf("switching once %d running backups, restores or changes are done", len(live)))
		}
		// The target the gateway and bootstrap read, with the password and
		// gateway key kept (they derive the apps' keys and encrypt backups).
		if !switched {
			if target.Data == nil {
				target.Data = map[string][]byte{}
			}
			target.Data["rclone.conf"], target.Data["root"], target.Data["prefix"] = []byte(conf), []byte(root), []byte(prefix)
			setKey(target.Data, "knownHosts", known)
			setKey(target.Data, "privateKey", key)
			if err := r.Update(ctx, target); err != nil {
				return nil, false, err
			}
		}
		// The SSH files only where there are any: an S3 target keeps its hash.
		files := conf + "\n" + root
		if len(known)+len(key) > 0 {
			files += "\n" + string(known) + "\n" + string(key)
		}
		sum, err := r.restartGateway(ctx, files)
		if err != nil {
			return nil, false, err
		}
		if ok, err := r.gatewayRolledOut(ctx, sum); err != nil || !ok {
			if err != nil {
				return nil, false, err
			}
			return waiting("the backup gateway restarts with the new target")
		}
		// The first backups go in before the lock opens; they wait for it.
		if err := r.backUpAll(ctx, uid); err != nil {
			return nil, false, err
		}
		l.switching = ""
		if err := l.write(ctx, r); err != nil {
			return nil, false, err
		}
	} else if err := r.backUpAll(ctx, uid); err != nil {
		// Switched before a restart: the first backups and the request are left.
		return nil, false, err
	}
	return ended(cell.CheckPassed, "")
}

// recheck checks the target in use as a new one is checked (E-262), so a
// target that stopped taking copies shows before a backup fails. last is
// the check before; it stays while the next runs. after: when to look again.
func (r *BackupTargetReconciler) recheck(ctx context.Context, target *corev1.Secret, last *cell.BackupCheck) (*cell.BackupCheck, time.Duration, error) {
	t := cell.DescribeBackupTarget(target.Data)
	if !t.Configured {
		return nil, 0, r.deleteJob(ctx, recheckJobName)
	}
	now := r.now().UTC().Truncate(time.Millisecond)
	every, run := recheckEvery, "first"
	if last != nil && last.Target == t.Where {
		if last.State == cell.CheckFailed {
			every = recheckAgain
		}
		if wait := every - now.Sub(last.At); wait > 0 {
			return last, wait, nil
		}
		// One run per check before: a retry finds its Job.
		run = strconv.FormatInt(last.At.UnixMilli(), 10)
	}
	job := checkJob(recheckJobName, cell.BackupTargetSecret, r.RcloneImage, string(target.Data["root"]))
	if ok, err := ensureChild(ctx, r, job, run); err != nil || !ok {
		return last, 5 * time.Second, err
	}
	finished, out, err := jobResult(ctx, r, job)
	if !finished {
		return last, 5 * time.Second, err
	}
	c, every := &cell.BackupCheck{State: cell.CheckPassed, Target: t.Where, At: now, By: "the cell"}, recheckEvery
	if err != nil {
		c.State, c.Message, every = cell.CheckFailed, checkMessage(job, out, confSecrets(string(target.Data["rclone.conf"]))...), recheckAgain
	}
	return c, every, r.deleteJob(ctx, recheckJobName)
}

// confSecrets are the keys in an rclone.conf the target holds, a password
// also as it was entered.
func confSecrets(conf string) []string {
	var out []string
	for _, l := range strings.Split(conf, "\n") {
		k, v, ok := strings.Cut(l, " = ")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if ok && slices.Contains([]string{"access_key_id", "secret_access_key", "pass"}, k) {
			out = append(out, v)
		}
		if ok && k == "pass" {
			out = append(out, cell.Reveal(v))
		}
	}
	return out
}

// backUpAll starts a backup of every app with data at once: the database
// archive of the new target starts with a base backup, and until one is
// there the new target restores nothing. They wait for the gateway's
// lock to open. Named after the request, so a retry adds none.
func (r *BackupTargetReconciler) backUpAll(ctx context.Context, request string) error {
	if len(request) > 8 {
		request = request[:8]
	}
	var apps cellv1.AppList
	if err := r.List(ctx, &apps); err != nil {
		return err
	}
	for i := range apps.Items {
		app := &apps.Items[i]
		if !app.HasData() || !app.DeletionTimestamp.IsZero() || app.Spec.Owner != "" {
			continue // nothing to keep, going, or personal (E-189)
		}
		if err := createOnce(ctx, r, &cellv1.Backup{
			ObjectMeta: metav1.ObjectMeta{
				Name:   app.Name + "-target-" + request,
				Labels: map[string]string{cellv1.LabelApp: app.Name},
			},
			Spec: cellv1.BackupSpec{App: app.Name, Reason: "first backup to the new backup target"},
		}); err != nil {
			return err
		}
	}
	return nil
}

// restartGateway rolls the gateway when its target changed and returns
// the target's hash, which the new pods carry.
func (r *BackupTargetReconciler) restartGateway(ctx context.Context, target string) (string, error) {
	var gw appsv1.Deployment
	if err := r.Get(ctx, system(backupGateway), &gw); err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(target))
	sum := hex.EncodeToString(h[:])[:16]
	if gw.Spec.Template.Annotations[annotationTarget] == sum {
		return sum, nil
	}
	patch := client.MergeFrom(gw.DeepCopy())
	if gw.Spec.Template.Annotations == nil {
		gw.Spec.Template.Annotations = map[string]string{}
	}
	gw.Spec.Template.Annotations[annotationTarget] = sum
	return sum, r.Patch(ctx, &gw, patch)
}

// gatewayRolledOut tells, past the cache, whether every gateway pod runs
// the target with this hash: no pod of the old one serves any more.
func (r *BackupTargetReconciler) gatewayRolledOut(ctx context.Context, sum string) (bool, error) {
	var gw appsv1.Deployment
	if err := r.Reader.Get(ctx, system(backupGateway), &gw); err != nil {
		return false, err
	}
	want := int32(1)
	if gw.Spec.Replicas != nil {
		want = *gw.Spec.Replicas
	}
	st := gw.Status
	return gw.Spec.Template.Annotations[annotationTarget] == sum && st.ObservedGeneration >= gw.Generation &&
		st.Replicas == want && st.UpdatedReplicas == want && st.ReadyReplicas == want && st.AvailableReplicas == want, nil
}

// checkScript writes a small object under the target's root, reads it
// back, finds it in a listing and deletes it, as backups and restores do:
// that fails on a wrong key, a missing bucket and a key that may only read
// or may not list. ROOT and OBJECT are env values, never part of the script.
const checkScript = `set -eu
want="written by the cell to check its backup target; safe to delete"
echo "$want" | rclone rcat "target:$ROOT/$OBJECT"
got=$(rclone cat "target:$ROOT/$OBJECT") || exit 1
[ "$got" = "$want" ] || { echo "reading the test object back gave other content" >&2; exit 1; }
list=$(rclone lsf "target:$ROOT") || exit 1
printf '%s\n' "$list" | grep -qxF "$OBJECT" || { echo "the test object is missing from the listing: the key may not list the bucket" >&2; exit 1; }
rclone deletefile "target:$ROOT/$OBJECT"`

// checkJob checks a target with rclone: the request's (with the
// rclone.conf the operator wrote into it) or the one in use. It mounts the
// SSH files as the gateway does, so the Job itself holds no secret. Each
// Job writes a test object of its own name: a check and a recheck may run
// at once.
func checkJob(name, secret, image, root string) *batchv1.Job {
	fromRequest := func(volume string, optional bool, items ...corev1.KeyToPath) corev1.Volume {
		return corev1.Volume{Name: volume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: secret, DefaultMode: ptr(int32(0o400)), Optional: ptr(optional), Items: items}}}
	}
	l := map[string]string{"app.kubernetes.io/name": name}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cell.SystemNamespace, Labels: l},
		Spec: batchv1.JobSpec{
			BackoffLimit:          ptr(int32(0)),
			ActiveDeadlineSeconds: ptr(int64(checkSeconds)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: l},
				Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Volumes: []corev1.Volume{
					fromRequest("target", false, corev1.KeyToPath{Key: "rclone.conf", Path: "rclone.conf"}),
					// Only for SFTP; a key that is missing is left out.
					fromRequest("ssh", true, corev1.KeyToPath{Key: "knownHosts", Path: "known_hosts"}, corev1.KeyToPath{Key: "privateKey", Path: "key"}),
				}, Containers: []corev1.Container{{
					Name:    "rclone",
					Image:   image,
					Command: []string{"sh", "-c", checkScript},
					Env: []corev1.EnvVar{
						{Name: "ROOT", Value: root},
						{Name: "OBJECT", Value: "." + name},
						{Name: "RCLONE_CONFIG", Value: "/target/rclone.conf"},
						// S3: a key that may not create buckets must pass; a missing
						// bucket then fails the write. Other backends ignore it.
						{Name: "RCLONE_CONFIG_TARGET_NO_CHECK_BUCKET", Value: "true"},
						{Name: "RCLONE_RETRIES", Value: "1"},
						{Name: "RCLONE_LOW_LEVEL_RETRIES", Value: "1"},
						{Name: "RCLONE_CONTIMEOUT", Value: "15s"},
						{Name: "RCLONE_TIMEOUT", Value: "30s"},
					},
					// The failure is in the logs; the operator reads it from the
					// pod's status, without access to logs.
					TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
					VolumeMounts:             []corev1.VolumeMount{{Name: "target", MountPath: "/target", ReadOnly: true}, {Name: "ssh", MountPath: "/ssh", ReadOnly: true}},
				}}},
			},
		},
	}
}

var logPrefix = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} (?:[A-Z]+ *: *)?`)

// checkMessage is why a check failed in one line: the last line rclone
// logged, without its time, the keys blanked out.
func checkMessage(job *batchv1.Job, out string, secrets ...string) string {
	line := ""
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			line = l
		}
	}
	line = logPrefix.ReplaceAllString(line, "")
	for _, s := range secrets {
		if s != "" {
			line = strings.ReplaceAll(line, s, "***")
		}
	}
	if line == "" {
		for _, c := range job.Status.Conditions {
			if c.Type == batchv1.JobFailed && c.Reason == batchv1.JobReasonDeadlineExceeded {
				return "no answer within 2 minutes: is the endpoint right and reachable from the cell?"
			}
		}
		return "the check failed without saying why"
	}
	if r := []rune(line); len(r) > 300 {
		line = string(r[:300]) + "..."
	}
	return line
}

// setKey sets a key of a Secret's data, or deletes it when v is empty.
func setKey(data map[string][]byte, k string, v []byte) {
	if len(v) == 0 {
		delete(data, k)
	} else {
		data[k] = v
	}
}

var errHostKey = errors.New("host key read")

// refuseOwnAddresses keeps the host-key scan, which runs in the operator,
// off what listens only on the operator's loopback and off the cloud
// metadata service (link-local). It sees the address after DNS, so a name
// that resolves there is refused too. Private networks stay open, the cell's
// pod and service network included: a NAS lives there. An admin can thus
// learn whether such an address answers as an SSH server; the scan never
// logs in or sends a credential.
func refuseOwnAddresses(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	if ip = ip.Unmap(); ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
		return fmt.Errorf("%s is an address of the cell itself or link-local", ip)
	}
	return nil
}

// scanControl guards every dial of scanHostKeys; a test swaps it.
var scanControl = refuseOwnAddresses

// scanHostKeys reads the SSH host keys of host:port in known_hosts form,
// one connection per kind of key. It ends each after the server's key: it
// never logs in.
func scanHostKeys(ctx context.Context, host string, port int) ([]byte, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	var lines []string
	for _, algo := range []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA} {
		d := net.Dialer{Timeout: 10 * time.Second, Control: scanControl}
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("reading the SSH host keys: %w", err)
		}
		var key ssh.PublicKey
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		_, _, _, err = ssh.NewClientConn(conn, addr, &ssh.ClientConfig{HostKeyAlgorithms: []string{algo},
			HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error { key = k; return errHostKey }})
		_ = conn.Close()
		switch {
		case key != nil:
			if line := knownhosts.Line([]string{addr}, key); !slices.Contains(lines, line) {
				lines = append(lines, line)
			}
		case errors.Is(err, os.ErrDeadlineExceeded):
			return nil, fmt.Errorf("reading the SSH host keys: %s did not answer as an SSH server", addr)
		}
		// Otherwise the server has no key of this kind.
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("reading the SSH host keys: %s offered none the cell takes", addr)
	}
	return []byte(strings.Join(lines, "\n") + "\n"), nil
}
