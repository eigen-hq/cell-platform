package health

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/mailcheck"
)

func limited(ns, name, container string, limit string, statuses ...corev1.ContainerStatus) corev1.Pod {
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: container}}}, Status: corev1.PodStatus{ContainerStatuses: statuses}}
	if limit != "" {
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(limit)}
	}
	return p
}

// Kills for lack of memory and restart loops rise at their level and are
// held, not raised, between it and the level that clears them (E-260).
func TestContainerWarnings(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	ended := func(reason string, ago time.Duration) *corev1.ContainerStateTerminated {
		return &corev1.ContainerStateTerminated{Reason: reason, Message: "secret app output", FinishedAt: metav1.NewTime(now.Add(-ago))}
	}
	backoff := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	rs := checkContainers([]corev1.Pod{
		limited("app-a", "a-1", "app", "512Mi", corev1.ContainerStatus{Name: "app", RestartCount: 5, State: backoff,
			LastTerminationState: corev1.ContainerState{Terminated: ended("OOMKilled", 2*time.Minute)}}),
		limited("app-b", "b-1", "app", "", corev1.ContainerStatus{Name: "app", RestartCount: 1,
			LastTerminationState: corev1.ContainerState{Terminated: ended("OOMKilled", 30*time.Minute)}}),
		limited("app-c", "c-1", "app", "", corev1.ContainerStatus{Name: "app", RestartCount: 1,
			LastTerminationState: corev1.ContainerState{Terminated: ended("OOMKilled", 2*time.Hour)}}),
		limited("cell-system", "api-1", "api", "", corev1.ContainerStatus{Name: "api", RestartCount: 4, State: backoff,
			LastTerminationState: corev1.ContainerState{Terminated: ended("Error", time.Minute)}}),
		limited("app-d", "d-1", "app", "", corev1.ContainerStatus{Name: "app", RestartCount: 4,
			State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			LastTerminationState: corev1.ContainerState{Terminated: ended("Error", 5*time.Minute)}}),
		limited("app-e", "e-1", "app", "", corev1.ContainerStatus{Name: "app", RestartCount: 2, State: backoff,
			LastTerminationState: corev1.ContainerState{Terminated: ended("Error", time.Minute)}}),
	}, now)
	a := byID(rs, "oom/app-a")
	if a.Hold || !a.Notify || a.Layer != App || a.Component != "a" || !strings.Contains(a.Detail, "a-1/app killed at 11:58 UTC (limit 512 MiB)") {
		t.Errorf("a recent kill: %+v", a)
	}
	if r := byID(rs, "restarts/app-a"); r.Severity != "missing" {
		t.Errorf("a loop of kills counts twice: %+v", r)
	}
	if b := byID(rs, "oom/app-b"); !b.Hold {
		t.Errorf("a kill half an hour ago raises: %+v", b)
	}
	if c := byID(rs, "oom/app-c"); c.Severity != "missing" {
		t.Errorf("a kill two hours ago: %+v", c)
	}
	if api := byID(rs, "restarts/cell-system"); api.Hold || api.Layer != Platform || !strings.Contains(api.Detail, "api-1/api, 4 restarts") {
		t.Errorf("a loop: %+v", api)
	}
	if d := byID(rs, "restarts/app-d"); !d.Hold {
		t.Errorf("a container that runs again since 5 minutes: %+v", d)
	}
	if e := byID(rs, "restarts/app-e"); e.Severity != "missing" {
		t.Errorf("two restarts are no loop: %+v", e)
	}
	for _, r := range rs {
		if strings.Contains(r.Detail, "secret") {
			t.Errorf("quotes the app: %+v", r)
		}
	}
}

func TestMemoryWarning(t *testing.T) {
	sample := func(pod string, v string) cell.Series {
		return cell.Series{Metric: map[string]string{"namespace": "app-n", "pod": pod, "container": "app"}, Value: []any{1.0, v}}
	}
	gap := false // n-1's collector restarted within the window
	query := func(_ context.Context, q string) ([]cell.Series, error) {
		switch q {
		case memoryLow:
			// 950 MiB, 850 MiB and 500 MiB of 1 GiB; one without a limit.
			return []cell.Series{sample("n-1", "996147200"), sample("n-2", "891289600"), sample("n-3", "524288000"), sample("x-1", "99999999999")}, nil
		case memoryWhole:
			if gap {
				return []cell.Series{sample("n-2", "1"), sample("n-3", "1")}, nil
			}
			return []cell.Series{sample("n-1", "1"), sample("n-2", "1"), sample("n-3", "1")}, nil
		}
		t.Fatalf("query %q", q)
		return nil, nil
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	up := func(ago time.Duration) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: "app", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now.Add(-ago))}}}
	}
	pods := []corev1.Pod{limited("app-n", "n-1", "app", "1Gi", up(time.Hour)), limited("app-n", "n-2", "app", "1Gi", up(time.Hour)),
		limited("app-n", "n-3", "app", "1Gi", up(time.Hour)), limited("app-n", "x-1", "app", "", up(time.Hour))}
	r := byID(checkMemory(context.Background(), pods, query, now), "memory/app-n")
	if r.Hold || !strings.Contains(r.Detail, "n-1/app at 950 MiB of 1 GiB") || !strings.Contains(r.Detail, "n-2/app") || strings.Contains(r.Detail, "n-3") || strings.Contains(r.Detail, "x-1") {
		t.Errorf("near the limit: %+v", r)
	}
	held := byID(checkMemory(context.Background(), pods[1:], query, now), "memory/app-n")
	if !held.Hold {
		t.Errorf("between the levels: %+v", held)
	}
	down := checkMemory(context.Background(), pods, func(context.Context, string) ([]cell.Series, error) { return nil, errors.New("refused") }, now)
	if len(down) != 1 || len(down[0].Keep) != 1 || down[0].Keep[0] != "memory/" || down[0].Severity != Warn {
		t.Errorf("store away: %+v", down)
	}
	gap = true
	if r := byID(checkMemory(context.Background(), pods, query, now), "memory/app-n"); !r.Hold {
		t.Errorf("a gap in the window keeps the warning and opens none: %+v", r)
	}
	gap = false
	// No sample at all of a container while its collector is away.
	away := func(_ context.Context, q string) ([]cell.Series, error) { return nil, nil }
	if r := byID(checkMemory(context.Background(), pods, away, now), "memory/app-n"); !r.Hold || !strings.Contains(r.Detail, "n-1/app not measured right now") {
		t.Errorf("an unmeasured container keeps the warning and opens none: %+v", r)
	}
	// A container that started within the window: the window holds the
	// instance before it, whose limit may have been another.
	fresh := []corev1.Pod{limited("app-n", "n-1", "app", "1Gi", up(4*time.Minute))}
	if r := checkMemory(context.Background(), fresh, query, now); len(r) != 0 {
		t.Errorf("a fresh container: %+v", r)
	}
}

func TestCertificateWarning(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	cert := func(ns, name string, issued time.Time) client.Object {
		u := &unstructured.Unstructured{Object: map[string]any{
			"status": map[string]any{"notBefore": issued.Format(time.RFC3339), "notAfter": issued.Add(90 * 24 * time.Hour).Format(time.RFC3339)}}}
		u.SetAPIVersion("cert-manager.io/v1")
		u.SetKind("Certificate")
		u.SetNamespace(ns)
		u.SetName(name)
		return u
	}
	day := 24 * time.Hour
	rs := checkCertificates(context.Background(), fake.NewClientBuilder().WithObjects(
		cert("app-o", "fresh", now.Add(-60*day)),      // 30 days left: renewing now
		cert("app-o", "late", now.Add(-80*day)),       // 10 left
		cert("cell-system", "held", now.Add(-73*day)), // 17 left
		cert("app-o", "gone", now.Add(-91*day)),
	).Build(), now)
	if r := byID(rs, "cert/app-o/fresh"); r.Severity != "missing" {
		t.Errorf("a certificate in its renewal: %+v", r)
	}
	if r := byID(rs, "cert/app-o/late"); r.Hold || r.Component != "o" || !strings.Contains(r.Detail, "late expires 15 Dec 2026 12:00 UTC, in 10 days") {
		t.Errorf("a late one: %+v", r)
	}
	if r := byID(rs, "cert/cell-system/held"); !r.Hold || r.Layer != Platform {
		t.Errorf("between the levels: %+v", r)
	}
	if r := byID(rs, "cert/app-o/gone"); r.Hold || !strings.HasPrefix(r.Detail, "gone expired") {
		t.Errorf("an expired one: %+v", r)
	}
	// A list that fails keeps the open warnings with their mail marks.
	failing := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return errors.New("timeout")
	}}).Build()
	st := Track(Status{}, rs, now)
	for i := range st.Findings {
		st.Findings[i].Warned = "mailed"
	}
	st = Track(st, checkCertificates(context.Background(), failing, now), now.Add(time.Minute))
	if f := st.Findings; len(f) != 3 || f[1].ID != "cert/app-o/late" || f[1].Warned != "mailed" || f[2].ID != "certificates" {
		t.Errorf("a failed list: %+v", f)
	}
}

// The disk of a machine warns well before Longhorn's line and says what
// takes its space.
func TestDiskWarning(t *testing.T) {
	const gib = int64(1) << 30
	obj := func(kind, name string, fields map[string]any) client.Object {
		u := &unstructured.Unstructured{Object: fields}
		u.SetAPIVersion("longhorn.io/v1beta2")
		u.SetKind(kind)
		u.SetNamespace("longhorn-system")
		u.SetName(name)
		return u
	}
	disk := func(name string, used int64) client.Object {
		return obj("Node", name, map[string]any{"status": map[string]any{"diskStatus": map[string]any{
			"default": map[string]any{"storageMaximum": 100 * gib, "storageAvailable": (100 - used) * gib}}}})
	}
	nodes := []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "m1"}, Status: corev1.NodeStatus{Images: []corev1.ContainerImage{{SizeBytes: 10 * gib}, {SizeBytes: 2 * gib}}}}}
	c := fake.NewClientBuilder().WithObjects(disk("m1", 70), disk("m2", 62), disk("m3", 50),
		obj("Volume", "pvc-1", map[string]any{"status": map[string]any{"actualSize": 20 * gib}}),
		obj("Volume", "pvc-2", map[string]any{"status": map[string]any{"actualSize": 5 * gib}}),
		obj("Replica", "pvc-1-r1", map[string]any{"spec": map[string]any{"nodeID": "m1", "volumeName": "pvc-1"}}),
		obj("Replica", "pvc-2-r1", map[string]any{"spec": map[string]any{"nodeID": "m2", "volumeName": "pvc-2"}}),
	).Build()
	rs := checkDisks(context.Background(), c, nodes, nil)
	m1 := byID(rs, "disk/m1")
	if m1.Hold || m1.Grace != diskGrace || m1.Detail != "70% of 100 GiB used, Longhorn places no volume past 75%; volumes 20 GiB, images 12 GiB packed, the rest 38 GiB (unpacked images, logs, the system, files outside the cell)" {
		t.Errorf("m1: %+v", m1)
	}
	if m2 := byID(rs, "disk/m2"); !m2.Hold {
		t.Errorf("m2 between the levels: %+v", m2)
	}
	// A disk below the levels is read all the same: it replaces the
	// kubelet's report of it.
	if m3 := byID(rs, "disk/m3"); m3.Severity != OK {
		t.Errorf("m3: %+v", m3)
	}

	// A disk that reaches Longhorn's line within two days at its rate
	// warns now; a slow one only says when (E-266).
	rs = checkDisks(context.Background(), c, nodes, map[string]float64{"m3": float64(15 * gib), "m2": float64(gib) / 2})
	if m3 := byID(rs, "disk/m3"); m3.Severity != Warn || m3.Hold || !strings.Contains(m3.Detail, "; grows 15 GiB a day, past 75% in about 40 hours") {
		t.Errorf("m3 fills soon: %+v", m3)
	}
	if m2 := byID(rs, "disk/m2"); !m2.Hold || !strings.Contains(m2.Detail, "grows 512 MiB a day, past 75% in about 26 days") {
		t.Errorf("m2 fills slowly: %+v", m2)
	}
}

// The growth is the lower of the last 6 and 24 hours, a day's worth.
func TestDiskGrowth(t *testing.T) {
	q := func(_ context.Context, promql string) ([]cell.Series, error) {
		v := map[bool]string{true: "100", false: "10"}[strings.Contains(promql, "[24h:")]
		return []cell.Series{{Metric: map[string]string{"node": "m1"}, Value: []any{1.0, v}}}, nil
	}
	if g := diskGrowth(context.Background(), q); g["m1"] != 864000 {
		t.Errorf("growth: %v", g)
	}
	if g := diskGrowth(context.Background(), nil); g != nil {
		t.Errorf("without a store: %v", g)
	}
}

// A held warning keeps one that is open and opens none; IT's mark stays
// with it, also across a pause in the checks.
func TestTrackHolds(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	held := Result{ID: "memory/app-n", Severity: Warn, Hold: true}
	if st := Track(Status{}, []Result{held}, t0); len(st.Findings) != 0 {
		t.Fatalf("a held warning opens: %+v", st)
	}
	raised := held
	raised.Hold = false
	st := Track(Status{}, []Result{raised}, t0)
	st.Findings[0].Warned = "2026-12-05T12:00:00Z"
	st = Track(st, []Result{held}, t0.Add(time.Minute))
	if len(st.Findings) != 1 || !st.Findings[0].Since.Equal(t0) || st.Findings[0].Warned == "" {
		t.Fatalf("held: %+v", st)
	}
	st = Track(st, []Result{held}, t0.Add(time.Hour))
	if len(st.Findings) != 1 || st.Findings[0].Warned == "" || !st.Findings[0].Since.Equal(t0) {
		t.Fatalf("after a pause: %+v", st)
	}
	if st = Track(st, nil, t0.Add(61*time.Minute)); len(st.Findings) != 0 {
		t.Fatalf("cleared: %+v", st)
	}
	if st = Track(st, []Result{held}, t0.Add(62*time.Minute)); len(st.Findings) != 0 {
		t.Fatalf("a cleared warning comes back held: %+v", st)
	}
	// While the store does not answer, the memory warnings stay as they are.
	st = Track(Status{}, []Result{raised}, t0)
	st.Findings[0].Warned = "mailed"
	away := Result{ID: "metrics", Severity: Warn, Keep: []string{"memory/"}}
	st = Track(st, []Result{away}, t0.Add(time.Minute))
	if len(st.Findings) != 2 || st.Findings[0].ID != "memory/app-n" || st.Findings[0].Warned != "mailed" || !st.Findings[0].Since.Equal(t0) {
		t.Fatalf("kept: %+v", st)
	}
	if st = Track(st, []Result{held}, t0.Add(2*time.Minute)); len(st.Findings) != 1 || st.Findings[0].Warned != "mailed" {
		t.Fatalf("after the store is back: %+v", st)
	}
}

func TestBytes(t *testing.T) {
	for n, want := range map[int64]string{512: "512 B", 512 << 20: "512 MiB", 80319665848: "74.8 GiB", 1 << 30: "1 GiB"} {
		if got := Bytes(n); got != want {
			t.Errorf("Bytes(%d) = %q, want %q", n, got, want)
		}
	}
}

// The daily mail check warns of a listing, a record that went missing and
// an MTA-STS policy that sends senders elsewhere; a list that did not
// answer keeps its warning open as it was (E-342).
func TestMailWarnings(t *testing.T) {
	report := func(r mailcheck.Report) *corev1.ConfigMap {
		raw, _ := json.Marshal(r)
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: mailcheck.ReportConfigMap},
			Data: map[string]string{mailcheck.ReportKey: string(raw)}}
	}
	if rs := checkMail(context.Background(), fake.NewClientBuilder().Build()); rs != nil {
		t.Errorf("no report: %v", rs)
	}
	r := mailcheck.Report{Domain: "example.com", Receives: true,
		Records:    []mailcheck.Record{{Type: "TXT", Name: "mail._domainkey.example.com", Value: "v=DKIM1; p=KEY"}, {Type: "TXT", Name: "_dmarc.example.com"}},
		Seen:       []string{"TXT mail._domainkey.example.com"},
		Blocklists: []mailcheck.Listing{{List: "Spamhaus ZEN", Zone: "zen.spamhaus.org", Of: "192.0.2.1", State: mailcheck.Listed, Code: "127.0.0.4"}, {List: "SpamCop", Zone: "bl.spamcop.net", State: mailcheck.Unknown}},
		Policy:     mailcheck.Policy{State: mailcheck.Elsewhere, MX: []string{"aspmx.l.google.com"}}}
	rs := checkMail(context.Background(), fake.NewClientBuilder().WithObjects(report(r)).Build())
	ids := map[string]Result{}
	for _, x := range rs {
		ids[x.ID] = x
	}
	if x := ids["mail/blocklist/zen.spamhaus.org"]; !x.Notify || !strings.Contains(x.Detail, "check.spamhaus.org/results/?query=192.0.2.1") {
		t.Errorf("listing: %+v", x)
	}
	if x := ids["mail/dns/TXT/mail._domainkey.example.com"]; !x.Notify || !strings.Contains(x.Detail, "v=DKIM1; p=KEY") {
		t.Errorf("gone record: %+v", x)
	}
	if _, ok := ids["mail/dns/TXT/_dmarc.example.com"]; ok {
		t.Error("a record never set warns")
	}
	if x := ids["mail/mta-sts"]; !x.Notify || !strings.Contains(x.Detail, "aspmx.l.google.com") {
		t.Errorf("policy: %+v", x)
	}
	// SpamCop did not answer today: yesterday's listing stays open.
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	prev := Status{Checked: now.Add(-time.Minute), Findings: []Finding{{Result: Result{ID: "mail/blocklist/bl.spamcop.net", Severity: Warn}, Since: now.Add(-24 * time.Hour), Warned: "mailed"}}}
	st := Track(prev, rs, now)
	if !slices.ContainsFunc(st.Findings, func(f Finding) bool { return f.ID == "mail/blocklist/bl.spamcop.net" && f.Warned == "mailed" }) {
		t.Errorf("unknown list dropped its warning: %+v", st.Findings)
	}
	// Policy ignored while MX names another server.
	r.Receives = false
	rs = checkMail(context.Background(), fake.NewClientBuilder().WithObjects(report(r)).Build())
	if slices.ContainsFunc(rs, func(x Result) bool { return x.ID == "mail/mta-sts" }) {
		t.Error("policy warns while MX names another server")
	}
}
