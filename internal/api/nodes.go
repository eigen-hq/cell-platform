package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// Join is what a new machine needs to join the cell (E-44).
type Join struct {
	// Server is the address machines reach the cell's server on.
	Server string
	// APIHost serves the join script (api.<domain>).
	APIHost string
	// CAHash is the SHA-256 of the cluster CA, in hex; the joining machine
	// checks the server against it.
	CAHash string
	// Script is versions.env and node.sh, run on the new machine.
	Script []byte
}

const (
	joinTTL = time.Hour
	// joinGroup is the group k3s gives machines that join with a token.
	joinGroup = "system:bootstrappers:k3s:default-node-token"
)

type nodeView struct {
	Name    string    `json:"name"`
	Role    string    `json:"role"` // server | agent
	Ready   bool      `json:"ready"`
	Since   time.Time `json:"since"` // ready (or not) since
	Address string    `json:"address"`
	CPU     int64     `json:"cpu"`    // cores
	Memory  int64     `json:"memory"` // bytes
	Disk    int64     `json:"disk"`   // bytes
	// In use; absent while no measurement is there.
	CPUUsed    *float64 `json:"cpuUsed,omitempty"`    // cores
	MemoryUsed *int64   `json:"memoryUsed,omitempty"` // bytes
	DiskUsed   *int64   `json:"diskUsed,omitempty"`   // bytes, of Disk
	// DiskGrowth is how many bytes a day the disk grows (E-266).
	DiskGrowth *int64 `json:"diskGrowth,omitempty"`
	// Unmeasured: ready for a while, yet without the usage the other
	// machines report: the machine's collector sends nothing (E-87).
	Unmeasured bool `json:"unmeasured,omitempty"`
	// Apps with a pod on the machine; System: the cell's own services run there.
	Apps    []string  `json:"apps"`
	System  bool      `json:"system"`
	OS      string    `json:"os"`
	Version string    `json:"version"`
	Joined  time.Time `json:"joined"`
	// Gone: an admin declared the machine gone; the operator moves its apps
	// off it (E-229).
	Gone bool `json:"gone,omitempty"`
	// What an admin says about it (E-350).
	Site    string `json:"site,omitempty"`
	Trusted bool   `json:"trusted,omitempty"`
	// Arch is the CPU architecture (amd64, arm64).
	Arch string `json:"arch"`
	// Leaving: an admin removes it (E-352).
	Leaving *leaving `json:"leaving,omitempty"`
}

// leaving is how far the removal of a machine got: moving its apps and
// data off, then stopping k3s on it.
type leaving struct {
	Since time.Time `json:"since"`
	By    string    `json:"by"`
	Stage string    `json:"stage"` // moving | stopping
	// Data is what the copies of volumes still on it hold, in bytes.
	Data int64 `json:"data"`
}

func viewNode(n *corev1.Node) nodeView {
	v := nodeView{Name: n.Name, Role: "agent", CPU: n.Status.Capacity.Cpu().Value(), Memory: n.Status.Capacity.Memory().Value(),
		Disk: n.Status.Capacity.StorageEphemeral().Value(), Apps: []string{},
		OS: n.Status.NodeInfo.OSImage, Version: n.Status.NodeInfo.KubeletVersion, Joined: n.CreationTimestamp.UTC(),
		Arch: n.Labels[corev1.LabelArchStable]}
	if n.Labels["node-role.kubernetes.io/control-plane"] == "true" {
		v.Role = "server"
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			v.Ready = c.Status == corev1.ConditionTrue
			v.Since = c.LastTransitionTime.UTC()
		}
	}
	v.Address = n.Annotations["k3s.io/external-ip"]
	for _, kind := range []corev1.NodeAddressType{corev1.NodeExternalIP, corev1.NodeInternalIP} {
		for _, a := range n.Status.Addresses {
			if v.Address == "" && a.Type == kind {
				v.Address = a.Address
			}
		}
	}
	return v
}

func (s *Server) listNodes(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	ctx := r.Context()
	var nodes corev1.NodeList
	if err := s.Kube.List(ctx, &nodes); err != nil {
		return err
	}
	on, err := s.running(ctx)
	if err != nil {
		return err
	}
	said, err := cell.ReadMachines(ctx, s.Kube)
	if err != nil {
		return err
	}
	out := []nodeView{}
	byName := map[string]*nodeView{}
	for i := range nodes.Items {
		out = append(out, viewNode(&nodes.Items[i]))
	}
	for i := range out {
		v := &out[i]
		byName[v.Name] = v
		v.Site, v.Trusted = said[v.Name].Site, said[v.Name].Trusted
		v.Apps = append(v.Apps, on[v.Name]...)
		v.System = slices.Contains(on[v.Name], "")
		v.Apps = slices.DeleteFunc(v.Apps, func(a string) bool { return a == "" })
	}
	var gone corev1.ConfigMap
	if err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.MachinesGone}, &gone); client.IgnoreNotFound(err) != nil {
		return err
	}
	for name := range gone.Data {
		if v := byName[name]; v != nil {
			v.Gone = true
		}
	}
	disks, _ := s.disks(ctx)
	for i := range nodes.Items {
		n := &nodes.Items[i]
		since, by, ok := strings.Cut(said[n.Name].Leaving, " ")
		if !ok {
			continue
		}
		unix, _ := strconv.ParseInt(since, 10, 64)
		l := &leaving{Since: time.Unix(unix, 0).UTC(), By: by, Stage: "moving", Data: disks[n.Name].Held}
		if n.Labels[cell.LabelLeave] != "" {
			l.Stage = "stopping"
		}
		byName[n.Name].Leaving = l
	}
	s.nodeUsage(r, byName)
	markUnmeasured(out, time.Now())
	for i := range out {
		slices.Sort(out[i].Apps)
	}
	// The server first, then by name.
	slices.SortFunc(out, func(a, b nodeView) int {
		if a.Role != b.Role {
			return strings.Compare(b.Role, a.Role)
		}
		return strings.Compare(a.Name, b.Name)
	})
	writeJSON(w, http.StatusOK, out)
	return nil
}

// cellPods are the pods of the apps and of the cell's own services that
// run or wait to; the API reads no other namespace (E-70).
func (s *Server) cellPods(ctx context.Context) ([]corev1.Pod, error) {
	var apps cellv1.AppList
	if err := s.Kube.List(ctx, &apps); err != nil {
		return nil, err
	}
	var pods corev1.PodList
	if err := s.Kube.List(ctx, &pods, client.InNamespace(cell.SystemNamespace)); err != nil {
		return nil, err
	}
	for _, a := range apps.Items {
		var list corev1.PodList
		if err := s.appList(ctx, &list, "app-"+a.Name); err != nil {
			return nil, err
		}
		pods.Items = append(pods.Items, list.Items...)
	}
	return slices.DeleteFunc(pods.Items, func(p corev1.Pod) bool {
		return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
	}), nil
}

// running maps each machine to the apps with a running pod on it, "" for
// the cell's own services.
func (s *Server) running(ctx context.Context) (map[string][]string, error) {
	pods, err := s.cellPods(ctx)
	if err != nil {
		return nil, err
	}
	on := map[string][]string{}
	for _, p := range pods {
		if p.Spec.NodeName == "" {
			continue
		}
		app, ok := strings.CutPrefix(p.Namespace, "app-")
		if !ok {
			app = ""
		}
		if !slices.Contains(on[p.Spec.NodeName], app) {
			on[p.Spec.NodeName] = append(on[p.Spec.NodeName], app)
		}
	}
	return on, nil
}

// describeMachine sets what an admin says about a machine (E-350): its
// site and whether it is trusted. The operator puts it on the machine,
// where the scheduler places apps by it. It moves nothing: a change that
// would leave an app on a machine it may no longer run on is refused, the
// app's placement changes first (through its approval).
func (s *Server) describeMachine(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	ctx := r.Context()
	name := r.PathValue("name")
	var req struct {
		Site    *string `json:"site"`
		Trusted *bool   `json:"trusted"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	var node corev1.Node
	if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &node); apierrors.IsNotFound(err) {
		return errorf(http.StatusNotFound, "no machine %q", name)
	} else if err != nil {
		return err
	}
	said, err := cell.ReadMachines(ctx, s.Kube)
	if err != nil {
		return err
	}
	m := said[name]
	if req.Site != nil {
		m.Site = strings.TrimSpace(*req.Site)
	}
	if req.Trusted != nil {
		m.Trusted = *req.Trusted
	}
	if errs := validation.IsValidLabelValue(m.Site); len(errs) > 0 {
		return errorf(http.StatusBadRequest, "site %q: a short name of letters, digits, '-', '_' and '.', starting and ending with a letter or digit, at most 63 characters", m.Site)
	}
	on, err := s.running(ctx)
	if err != nil {
		return err
	}
	for _, name := range on[node.Name] {
		var app cellv1.App
		if name == "" {
			continue
		}
		if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &app); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return err
		}
		if !cell.Allows(&app.Spec, &node, m) {
			return errorf(http.StatusConflict, "%s runs on %s and could not stay: %s. Change where %s runs first", name, node.Name, why(&app.Spec, m), name)
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{"data": map[string]string{name: string(raw)}})
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MachinesConfig}}
	if err := s.Kube.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return err
	}
	v := viewNode(&node)
	v.Site, v.Trusted = m.Site, m.Trusted
	writeJSON(w, http.StatusOK, v)
	return nil
}

// why says in plain words why an app of spec may not run on a machine
// described as m (its architecture aside).
func why(spec *cellv1.AppSpec, m cell.Machine) string {
	p := spec.Placement
	switch {
	case p.Site != "" && p.Site != m.Site:
		return "it stays in site " + p.Site
	case p.Sensitive && !m.Trusted:
		return "it is sensitive and runs only on trusted machines"
	case spec.Owner != "" && m.Trusted:
		return "it is a personal app, and those never run on trusted machines"
	}
	return "its images do not run on this machine"
}

// nodeUsage adds what the machines use: processor and memory from the
// metrics store, disk from Longhorn (cells on one's own machines). Either may
// be missing, a local cell has no Longhorn; then the view leaves it out.
func (s *Server) nodeUsage(r *http.Request, nodes map[string]*nodeView) {
	ctx := r.Context()
	cpu, mem, err := s.nodesNow(ctx)
	if err != nil {
		s.log().Warn("no machine usage from the metrics store", "error", err)
	}
	growth, err := cell.DiskGrowth(ctx, func(ctx context.Context, q string) ([]cell.Series, error) {
		return s.query(ctx, "/api/v1/query", url.Values{"query": {q}})
	})
	if err != nil {
		s.log().Warn("no disk growth from the metrics store", "error", err)
	}
	for name, v := range nodes {
		c, okC := cpu[name]
		m, okM := mem[name]
		if okC && okM {
			b := int64(m)
			v.CPUUsed, v.MemoryUsed = &c, &b
		}
		if g, ok := growth[name]; ok {
			day := int64(g)
			v.DiskGrowth = &day
		}
	}
	disks := &unstructured.UnstructuredList{}
	disks.SetGroupVersionKind(schema.GroupVersionKind{Group: "longhorn.io", Version: "v1beta2", Kind: "NodeList"})
	if err := s.Kube.List(ctx, disks, client.InNamespace("longhorn-system")); err != nil {
		return // no Longhorn: the disk stays the machine's capacity, without use
	}
	for _, d := range disks.Items {
		v := nodes[d.GetName()]
		status, _, _ := unstructured.NestedMap(d.Object, "status", "diskStatus")
		if v == nil || len(status) == 0 {
			continue
		}
		var size, free int64
		for _, disk := range status {
			m, _ := disk.(map[string]any)
			size += number(m["storageMaximum"])
			free += number(m["storageAvailable"])
		}
		if size > 0 {
			used := size - free
			v.Disk, v.DiskUsed = size, &used
		}
	}
}

// metricsGrace is how long a machine may be ready without a measurement:
// its collector starts with the machine, reads every 15 s and the processor
// needs two readings.
const metricsGrace = 2 * time.Minute

// markUnmeasured flags ready machines without a measurement while others
// have one; without any, the metrics store itself is away.
func markUnmeasured(nodes []nodeView, now time.Time) {
	if !slices.ContainsFunc(nodes, func(v nodeView) bool { return v.CPUUsed != nil }) {
		return
	}
	for i := range nodes {
		v := &nodes[i]
		v.Unmeasured = v.Ready && v.CPUUsed == nil && now.Sub(v.Since) > metricsGrace
	}
}

func number(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

// goneAfter is how long a machine must be away before it may be declared
// gone: a reboot or a short outage is not a dead machine.
const goneAfter = 30 * time.Minute

// declareGone takes an admin's word that a machine is dead and will not come
// back (E-229). The operator then moves its apps to the other machines and
// restores from the last backup what was on it alone; what no backup holds
// starts empty. Declaring it again retries a move that failed.
func (s *Server) declareGone(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ctx := r.Context()
	name := r.PathValue("name")
	var nodes corev1.NodeList
	if err := s.Kube.List(ctx, &nodes); err != nil {
		return err
	}
	var node *nodeView
	others := false
	for i := range nodes.Items {
		v := viewNode(&nodes.Items[i])
		if v.Name == name {
			node = &v
		} else if v.Ready {
			others = true
		}
	}
	switch {
	case node == nil:
		return errorf(http.StatusNotFound, "no machine %q", name)
	case node.Role == "server":
		return errorf(http.StatusConflict, "%s is the cell's server: the cell does not run without it", name)
	case node.Ready:
		return errorf(http.StatusConflict, "%s is ready: only a machine that is away can be declared gone", name)
	case s.now().Sub(node.Since) < goneAfter:
		return errorf(http.StatusConflict, "%s is away only since %s: wait until it is away for %s", name,
			node.Since.Format(time.RFC3339), goneAfter)
	case !others:
		return errorf(http.StatusConflict, "no other machine is ready to take the apps of %s", name)
	}
	patch, err := json.Marshal(map[string]any{"data": map[string]string{name: fmt.Sprintf("%d %s", s.now().Unix(), c.Username)}})
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: cell.MachinesGone}}
	if err := s.Kube.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return err
	}
	node.Gone = true
	writeJSON(w, http.StatusAccepted, node)
	return nil
}

// createJoin makes a join key, valid for an hour (policy cell-api-join-keys
// allows no longer), and the command that joins a machine with it.
func (s *Server) createJoin(w http.ResponseWriter, r *http.Request, c *Caller) error {
	if s.Join == nil {
		return errorf(http.StatusConflict, "this cell takes no more machines (it runs on one machine only)")
	}
	id, secret := randomToken(6), randomToken(16)
	expires := s.now().Add(joinTTL).UTC().Truncate(time.Second)
	err := s.Kube.Create(r.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bootstrap-token-" + id, Namespace: metav1.NamespaceSystem},
		Type:       corev1.SecretTypeBootstrapToken,
		StringData: map[string]string{
			"token-id": id, "token-secret": secret, "expiration": expires.Format(time.RFC3339),
			"usage-bootstrap-authentication": "true", "usage-bootstrap-signing": "true",
			"auth-extra-groups": joinGroup, "description": "machine join, created by " + c.Username,
		},
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		// The key is pasted when the script asks for it: it stays out of
		// URLs (logs) and off the command line (shell history, ps), E-64.
		"command":   joinCommand(s.Join.APIHost),
		"key":       id + "." + secret,
		"expiresAt": expires,
	})
	return nil
}

// joinScript is the script the join command runs on the new machine. It
// needs no login and holds nothing secret (the server's address and the CA's
// hash). It asks for the join key on the terminal (or takes CELL_JOIN_KEY,
// for a run without one), and k3s on the server checks the key when the
// machine joins. Once the machine is in, the operator deletes the key
// (E-64).
//
// Piped into bash as the user, it runs the join through sudo itself, with
// the terminal as its input: so sudo keeps it in the foreground (sudo-rs
// runs a piped "| sudo bash" in the background, where reading the terminal
// stops it for good) and it can ask for the password and the key.
func (s *Server) joinScript(w http.ResponseWriter, _ *http.Request, _ *Caller) error {
	if s.Join == nil {
		return errorf(http.StatusConflict, "this cell takes no more machines (it runs on one machine only)")
	}
	cmd := joinCommand(s.Join.APIHost)
	w.Header().Set("Content-Type", "text/x-shellscript")
	w.Header().Set("Cache-Control", "no-store")
	if _, err := fmt.Fprintf(w, `#!/usr/bin/env bash
# Joins this machine to the cell (E-44):
#
#   %s
#
# It asks for the join key from the console on the terminal: the key stays
# off the command line (E-64).
set -euo pipefail
# Read as a whole before running: a download cut short runs nothing.
{
f=$(mktemp)
trap 'rm -f "$f"' EXIT
cat >"$f" <<'CELL_JOIN_SCRIPT'
key=${CELL_JOIN_KEY:-}
if [ -z "$key" ]; then
  if ! [ -t 0 ]; then
    echo "error: no terminal to ask for the join key on: run this in a terminal (or set CELL_JOIN_KEY):" >&2
    echo '  %s' >&2
    exit 1
  fi
  printf 'Join key (from the console): ' >&2
  IFS= read -rs key || { echo "error: no join key" >&2; exit 1; }
  printf '\n' >&2
fi
key=${key//[[:space:]]/}
[[ $key =~ ^[a-z0-9]{6}\.[a-z0-9]{16}$ ]] || { echo "error: that is not a join key from the console" >&2; exit 1; }
CELL_JOIN_SERVER=%s
CELL_JOIN_TOKEN=K10%s::$key
unset CELL_JOIN_KEY key
`, cmd, cmd, s.Join.Server, s.Join.CAHash); err != nil {
		return err
	}
	if _, err := w.Write(s.Join.Script); err != nil {
		return err
	}
	_, err := fmt.Fprint(w, `CELL_JOIN_SCRIPT
# The join gets the terminal as its input only as the terminal's foreground
# job: in the background, reading it would stop the join for good.
fg=$(ps -o pgid=,tpgid= -p $$ 2>/dev/null | awk '{print ($1 == $2)}') || fg=0
run=(bash "$f")
[ "$(id -u)" -eq 0 ] || run=(sudo ${CELL_JOIN_KEY:+--preserve-env=CELL_JOIN_KEY} bash "$f")
if [ "$fg" = 1 ] && { true </dev/tty; } 2>/dev/null; then
  "${run[@]}" </dev/tty
else
  "${run[@]}" </dev/null
fi
}
`)
	return err
}

// joinCommand is the command the console shows.
func joinCommand(apiHost string) string {
	return fmt.Sprintf(`curl -fsSL https://%s/v0/nodes/join.sh | bash`, apiHost)
}

// randomToken returns n characters from [a-z0-9].
func randomToken(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		c, _ := rand.Int(rand.Reader, big.NewInt(int64(len(chars)))) // crypto/rand never fails
		b[i] = chars[c.Int64()]
	}
	return string(b)
}
