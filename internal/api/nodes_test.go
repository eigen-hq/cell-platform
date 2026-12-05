package api

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func node(name string, server, ready bool, ip string) *corev1.Node {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}, Annotations: map[string]string{"k3s.io/external-ip": ip}},
		Status: corev1.NodeStatus{
			Capacity:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi")},
			NodeInfo:   corev1.NodeSystemInfo{OSImage: "Ubuntu 24.04.5 LTS", KubeletVersion: "v1.37.2+k3s1"},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}},
		},
	}
	if server {
		n.Labels["node-role.kubernetes.io/control-plane"] = "true"
	}
	if ready {
		n.Status.Conditions[0].Status = corev1.ConditionTrue
	}
	return n
}

func TestNodes(t *testing.T) {
	pod := func(ns, name, node string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: corev1.PodSpec{NodeName: node},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	}
	// The API reads pods only in the apps' namespaces, once the operator has
	// bound its role there, and in cell-system (E-70).
	readable := map[string]bool{"cell-system": true, "app-notes": true, "app-files": true}
	funcs := interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		o := (&client.ListOptions{}).ApplyOptions(opts)
		if _, ok := list.(*corev1.PodList); ok && !readable[o.Namespace] {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("namespace %q", o.Namespace))
		}
		return c.List(ctx, list, opts...)
	}}
	h := newHarnessWith(t, funcs, node("b-worker", false, false, "203.0.113.2"), node("z-server", true, true, "203.0.113.1"),
		installed("notes", "oidc"), installed("files", "oidc"), installed("fresh", "oidc"),
		pod("app-notes", "notes-0", "b-worker"), pod("app-notes", "notes-1", "b-worker"), pod("app-files", "files-0", "z-server"),
		pod("cell-system", "cell-api-0", "z-server"), pod("kube-system", "coredns-0", "b-worker"))
	_, h.server.Metrics = newFakeStore(t, map[string]string{
		"node_cpu_usage_seconds_total":  `[{"metric":{"node":"z-server"},"value":[1795000000,"0.5"]},{"metric":{"node":"gone"},"value":[1795000000,"1"]}]`,
		"node_memory_working_set_bytes": `[{"metric":{"node":"z-server"},"value":[1795000000,"1073741824"]}]`,
	})
	code, body := h.do("GET", "/v0/nodes", "agent", nil)
	list, _ := body.([]any)
	if code != 200 || len(list) != 2 {
		t.Fatalf("nodes: %d %v", code, body)
	}
	first, second := list[0].(map[string]any), list[1].(map[string]any)
	if first["name"] != "z-server" || first["role"] != "server" || first["ready"] != true || first["address"] != "203.0.113.1" ||
		first["cpu"] != 4.0 || first["memory"] != float64(8<<30) || second["role"] != "agent" || second["ready"] != false ||
		fmt.Sprint(first["apps"]) != "[files]" || first["system"] != true || fmt.Sprint(second["apps"]) != "[notes]" || second["system"] != false {
		t.Errorf("nodes: %v", list)
	}
	if first["cpuUsed"] != 0.5 || first["memoryUsed"] != float64(1<<30) || second["cpuUsed"] != nil || second["memoryUsed"] != nil {
		t.Errorf("usage: %v", list)
	}
	if code, _ := h.do("GET", "/v0/nodes", "none", nil); code != 403 {
		t.Errorf("no role lists nodes: %d", code)
	}
}

// A ready machine without usage is flagged only when others have theirs
// and it had time for a measurement.
func TestMarkUnmeasured(t *testing.T) {
	now := time.Now()
	used := 1.0
	old, fresh := now.Add(-time.Hour), now.Add(-time.Minute)
	nodes := []nodeView{
		{Name: "measured", Ready: true, Since: old, CPUUsed: &used},
		{Name: "blocked", Ready: true, Since: old},
		{Name: "new", Ready: true, Since: fresh},
		{Name: "down", Ready: false, Since: old},
	}
	markUnmeasured(nodes, now)
	for _, v := range nodes {
		if v.Unmeasured != (v.Name == "blocked") {
			t.Errorf("%s: unmeasured %v", v.Name, v.Unmeasured)
		}
	}
	none := []nodeView{{Name: "a", Ready: true, Since: old}, {Name: "b", Ready: true, Since: old}}
	markUnmeasured(none, now)
	if none[0].Unmeasured || none[1].Unmeasured {
		t.Errorf("no metrics at all: %v", none)
	}
}

// An admin gets a join command; its key is a k3s bootstrap token that
// expires in an hour, and the script it fetches joins with that key.
func TestJoin(t *testing.T) {
	h := newHarness(t)
	if code, _ := h.do("POST", "/v0/nodes/joins", "admin", nil); code != 409 {
		t.Errorf("join on a one-machine cell: %d", code)
	}
	if code, _ := h.do("GET", "/v0/nodes/join.sh", "", nil); code != 409 {
		t.Errorf("script on a one-machine cell: %d", code)
	}
	h.server.Join = &Join{Server: "203.0.113.1", APIHost: "api.x", CAHash: "ab12", Script: []byte("K3S_VERSION=v1\nsay hi\n")}
	if code, _ := h.do("POST", "/v0/nodes/joins", "agent", nil); code != 403 {
		t.Errorf("agent creates a join key: %d", code)
	}

	code, body := h.do("POST", "/v0/nodes/joins", "admin", nil)
	m := regexp.MustCompile(`^([a-z0-9]{6})\.([a-z0-9]{16})$`).FindStringSubmatch(field(body, "key").(string))
	if code != 201 || m == nil || field(body, "command") != `curl -fsSL https://api.x/v0/nodes/join.sh | bash` ||
		field(body, "expiresAt") != "2026-11-19T13:00:00Z" {
		t.Fatalf("join: %d %v", code, body)
	}
	var s corev1.Secret
	if err := h.kube.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: "bootstrap-token-" + m[1]}, &s); err != nil {
		t.Fatal(err)
	}
	d := s.StringData
	if s.Type != corev1.SecretTypeBootstrapToken || d["token-id"] != m[1] || d["token-secret"] != m[2] ||
		d["auth-extra-groups"] != "system:bootstrappers:k3s:default-node-token" || d["usage-bootstrap-authentication"] != "true" {
		t.Errorf("join key: %v %v", s.Type, d)
	}
	if exp, err := time.Parse(time.RFC3339, d["expiration"]); err != nil || !exp.Equal(time.Date(2026, 11, 19, 13, 0, 0, 0, time.UTC)) {
		t.Errorf("expiration: %q", d["expiration"])
	}

	code, body = h.do("GET", "/v0/nodes/join.sh", "", nil)
	script, _ := body.(string)
	if code != 200 || !strings.HasPrefix(script, "#!/usr/bin/env bash\n") || !strings.Contains(script, "\nCELL_JOIN_SERVER=203.0.113.1\n") ||
		!strings.Contains(script, "\nCELL_JOIN_TOKEN=K10ab12::$key\n") || !strings.Contains(script, "K3S_VERSION=v1\nsay hi\nCELL_JOIN_SCRIPT\n") ||
		strings.Contains(script, m[2]) {
		t.Errorf("script: %d %q", code, script)
	}
}

// The join script takes the key from the terminal, or from CELL_JOIN_KEY
// for a run without one, and fails loud with neither (E-64).
func TestJoinScriptKey(t *testing.T) {
	h := newHarness(t)
	h.server.Join = &Join{Server: "203.0.113.1", APIHost: "api.x", CAHash: "ab12",
		Script: []byte(`printf '%s|%s|%s' "$CELL_JOIN_SERVER" "$CELL_JOIN_TOKEN" "${CELL_JOIN_KEY-unset}"` + "\n")}
	_, body := h.do("GET", "/v0/nodes/join.sh", "", nil)
	script, _ := body.(string)
	// Not root, the script runs the join through sudo: a stand-in runs it
	// as this user.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\ncase $1 in --preserve-env=*) shift ;; esac\nexec \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(env ...string) (string, error) {
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(env, "PATH="+bin+":/usr/bin:/bin")
		// No terminal: as with curl piped into sudo-rs, which runs it in the
		// background.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run("CELL_JOIN_KEY= abc123.xxxxxxxxxxxxxxxx\r\n")
	if err != nil || out != "203.0.113.1|K10ab12::abc123.xxxxxxxxxxxxxxxx|unset" {
		t.Errorf("key from the environment: %v %q", err, out)
	}
	if out, err := run(); err == nil || !strings.Contains(out, "no terminal to ask for the join key") ||
		!strings.Contains(out, `  curl -fsSL https://api.x/v0/nodes/join.sh | bash`) {
		t.Errorf("no terminal and no key: %v %q", err, out)
	}
	if out, err := run("CELL_JOIN_KEY=abc123.xxxxxxxxxxxxxxxX"); err == nil || !strings.Contains(out, "not a join key") {
		t.Errorf("malformed key: %v %q", err, out)
	}
}

func TestDeclareGone(t *testing.T) {
	away := func(name string, since time.Duration) *corev1.Node {
		n := node(name, false, false, "203.0.113.9")
		n.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC).Add(-since))
		return n
	}
	h := newHarness(t, node("server", true, true, "203.0.113.1"), node("ready", false, true, "203.0.113.2"),
		away("dead", time.Hour), away("blip", 5*time.Minute))
	for name, want := range map[string]int{"server": 409, "ready": 409, "blip": 409, "nope": 404} {
		if status, body := h.do("POST", "/v0/nodes/"+name+"/gone", "admin", nil); status != want {
			t.Errorf("%s: status %d, want %d: %v", name, status, want, body)
		}
	}
	if status, _ := h.do("POST", "/v0/nodes/dead/gone", "viewer", nil); status != 403 {
		t.Errorf("viewer: status %d, want 403", status)
	}
	// The cell ships the list empty.
	if err := h.kube.Create(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-machines-gone"}}); err != nil {
		t.Fatal(err)
	}
	status, body := h.do("POST", "/v0/nodes/dead/gone", "admin", nil)
	if status != 202 || body.(map[string]any)["gone"] != true {
		t.Fatalf("status %d, body %v", status, body)
	}
	var cm corev1.ConfigMap
	if err := h.kube.Get(context.Background(), client.ObjectKey{Namespace: "cell-system", Name: "cell-machines-gone"}, &cm); err != nil {
		t.Fatal(err)
	}
	if got := cm.Data["dead"]; got != "1795089600 admin-user" {
		t.Errorf("recorded %q", got)
	}
	_, list := h.do("GET", "/v0/nodes", "viewer", nil)
	for _, n := range list.([]any) {
		m := n.(map[string]any)
		if gone := m["gone"] == true; gone != (m["name"] == "dead") {
			t.Errorf("%s: gone %v", m["name"], gone)
		}
	}
	// With no other machine ready, nothing could take the apps.
	h2 := newHarness(t, node("server", true, false, "203.0.113.1"), away("dead", time.Hour))
	if status, body := h2.do("POST", "/v0/nodes/dead/gone", "admin", nil); status != 409 {
		t.Errorf("no other machine: status %d: %v", status, body)
	}
}

// An admin puts machines in sites and trusts them (E-350); nothing moves,
// so a change that would strand an app is refused, and an app's new
// placement needs a machine that fits it.
func TestPlacement(t *testing.T) {
	pod := func(ns, name, node string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: corev1.PodSpec{NodeName: node},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	}
	wiki, notes := installed("wiki", "oidc"), installed("notes", "proxy")
	wiki.Spec.Placement.Site = "fra"
	notes.Spec.Owner = "alice"
	h := newHarness(t, node("server", true, true, "203.0.113.1"), node("m2", false, true, "203.0.113.2"), wiki, notes,
		pod("app-wiki", "wiki-0", "m2"), pod("app-notes", "notes-0", "server"),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-machines"}, Data: map[string]string{"m2": `{"site":"fra"}`}})
	for _, c := range []struct {
		name, who string
		body      map[string]any
		want      int
	}{
		{"m2", "admin", map[string]any{"site": "hel"}, 409},                    // wiki stays in fra
		{"server", "admin", map[string]any{"trusted": true}, 409},              // a personal app runs there
		{"m2", "admin", map[string]any{"site": "two words"}, 400},              // not a label value
		{"m2", "viewer", map[string]any{"trusted": true}, 403},                 // admins only
		{"nope", "admin", map[string]any{"trusted": true}, 404},                // no such machine
		{"m2", "admin", map[string]any{"trusted": true}, 200},                  // the site stays
		{"server", "admin", map[string]any{"site": "fra"}, 200},                // nothing site-bound runs there
		{"m2", "admin", map[string]any{"site": " fra ", "trusted": true}, 200}, // trimmed
	} {
		if status, body := h.do("PATCH", "/v0/nodes/"+c.name, c.who, c.body); status != c.want {
			t.Errorf("%s %v: status %d, want %d: %v", c.name, c.body, status, c.want, body)
		}
	}
	var cm corev1.ConfigMap
	if err := h.kube.Get(context.Background(), client.ObjectKey{Namespace: "cell-system", Name: "cell-machines"}, &cm); err != nil {
		t.Fatal(err)
	}
	if cm.Data["m2"] != `{"site":"fra","trusted":true}` || cm.Data["server"] != `{"site":"fra"}` {
		t.Errorf("recorded %v", cm.Data)
	}
	_, list := h.do("GET", "/v0/nodes", "viewer", nil)
	for _, n := range list.([]any) {
		m := n.(map[string]any)
		if m["site"] != "fra" || (m["trusted"] == true) != (m["name"] == "m2") {
			t.Errorf("%s: site %v, trusted %v", m["name"], m["site"], m["trusted"])
		}
	}
	// No machine is in site hel; m2 is the one trusted machine in fra.
	if status, body := h.do("PATCH", "/v0/apps/wiki", "admin", map[string]any{"patch": map[string]any{"placement": map[string]any{"site": "hel"}}}); status != 409 ||
		!strings.Contains(fmt.Sprint(body), "a machine in site hel") {
		t.Errorf("no machine in hel: %d %v", status, body)
	}
	if status, body := h.do("PATCH", "/v0/apps/wiki", "admin", map[string]any{"patch": map[string]any{"placement": map[string]any{"sensitive": true}}, "reason": "HR data"}); status != 202 ||
		strings.Contains(fmt.Sprint(body), "moves from") {
		t.Errorf("sensitive, stays on m2: %d %v", status, body)
	}
}

// Removing a machine says up front what moves where, and refuses what has
// nowhere to go (E-352).
func TestRemoval(t *testing.T) {
	mem := func(n *corev1.Node, size string) *corev1.Node {
		n.Status.Allocatable = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(size)}
		return n
	}
	pod := func(ns, name, node, request string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: corev1.PodSpec{NodeName: node,
			Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(request)}}}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	}
	wiki := installed("wiki", "oidc")
	wiki.Spec.Placement.Site = "fra"
	h := newHarness(t, mem(node("server", true, true, "203.0.113.1"), "8Gi"), mem(node("m2", false, true, "203.0.113.2"), "8Gi"),
		mem(node("m3", false, true, "203.0.113.3"), "4Gi"), mem(node("away", false, false, "203.0.113.4"), "8Gi"), wiki,
		pod("app-wiki", "wiki-0", "m2", "2Gi"),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-machines"}, Data: map[string]string{"m2": `{"site":"fra"}`}})
	plan := func(name string) map[string]any {
		t.Helper()
		status, body := h.do("GET", "/v0/nodes/"+name+"/removal", "viewer", nil)
		if status != 200 {
			t.Fatalf("%s: %d %v", name, status, body)
		}
		return body.(map[string]any)
	}
	for name, want := range map[string]string{"server": "the cell's server", "away": "declared gone instead", "m2": "wiki has no other machine it may run on"} {
		if got := fmt.Sprint(plan(name)["refusal"]); !strings.Contains(got, want) {
			t.Errorf("%s: refusal %q, want %q", name, got, want)
		}
	}
	if status, _ := h.do("POST", "/v0/nodes/m2/removal", "admin", nil); status != 409 {
		t.Errorf("refused plan: %d", status)
	}
	// m3 joins site fra, but has room for 4 GiB only: 2 fit.
	if status, body := h.do("PATCH", "/v0/nodes/m3", "admin", map[string]any{"site": "fra"}); status != 200 {
		t.Fatalf("site: %d %v", status, body)
	}
	p := plan("m2")
	if p["refusal"] != nil || fmt.Sprint(p["apps"]) != "[map[name:wiki to:[m3]]]" {
		t.Errorf("plan: %v", p)
	}
	if !strings.Contains(fmt.Sprint(p["risks"]), "wiki may then run only on m3") {
		t.Errorf("risks: %v", p["risks"])
	}
	if status, _ := h.do("POST", "/v0/nodes/m2/removal", "viewer", nil); status != 403 {
		t.Errorf("viewer removes: %d", status)
	}
	if status, body := h.do("POST", "/v0/nodes/m2/removal", "admin", nil); status != 202 {
		t.Fatalf("remove: %d %v", status, body)
	}
	_, list := h.do("GET", "/v0/nodes", "viewer", nil)
	for _, n := range list.([]any) {
		m := n.(map[string]any)
		if l, _ := m["leaving"].(map[string]any); (l != nil) != (m["name"] == "m2") || l != nil && (l["stage"] != "moving" || l["by"] != "admin-user") {
			t.Errorf("%s: leaving %v", m["name"], m["leaving"])
		}
	}
	if got := fmt.Sprint(plan("m2")["refusal"]); !strings.Contains(got, "leaving the cell already") {
		t.Errorf("twice: %q", got)
	}
	if status, _ := h.do("DELETE", "/v0/nodes/m2/removal", "admin", nil); status != 204 {
		t.Errorf("keep: %d", status)
	}
	if status, _ := h.do("DELETE", "/v0/nodes/m2/removal", "admin", nil); status != 409 {
		t.Errorf("keep twice: %d", status)
	}
	// Memory: wiki asks for more than m3 has left.
	h2 := newHarness(t, mem(node("server", true, true, "203.0.113.1"), "8Gi"), mem(node("m2", false, true, "203.0.113.2"), "8Gi"),
		installed("wiki", "oidc"), pod("app-wiki", "wiki-0", "m2", "9Gi"), pod("cell-system", "api-0", "server", "1Gi"))
	status, body := h2.do("GET", "/v0/nodes/m2/removal", "viewer", nil)
	if status != 200 || !strings.Contains(fmt.Sprint(body.(map[string]any)["refusal"]), "wiki needs 9Gi of memory; the most another machine it may run on has left is 7Gi (server)") {
		t.Errorf("memory: %d %v", status, body)
	}
}
