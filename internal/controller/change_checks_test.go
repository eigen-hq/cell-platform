package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// fakeStore plays the metrics store: every subquery answers with the same
// minutes measured and peak, or with nothing.
type fakeStore struct {
	mu      sync.Mutex
	minutes int     // count_over_time; 0 answers nothing
	peak    float64 // max_over_time
	// series are the store's start-time series, one per pod and container
	// as the kubelet keeps them; without, the restarts query answers 0 for
	// container probe in pod probe-0.
	series []startSeries
	// late is the peak of a query at a time after lateFrom, when set.
	late     float64
	lateFrom int64
	// settle is the processor's peak to a rate() subquery whose first minute
	// starts from a sample at or before settleEnd, as the store's does.
	settle    float64
	settleEnd int64
	failRate  bool // queries with rate() fail
	// unsampled: the store has sparse samples, none in the minutes after
	// the first (say at seconds 15, 45 and 165). Only a window of one
	// minute per minute shows the gap: a selector without a window looks
	// back past it, rate() answers 0 for it.
	unsampled bool
	// early is the peak of a query that reaches before the check's start
	// through sparse samples: a selector without a window of its own, or
	// rate() of a container without a minute with its samples before.
	early float64
	// firstEmpty: the first processor minute has no samples.
	firstEmpty bool
	asked      []string // query @ time
}

func (f *fakeStore) set(minutes int, peak float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.minutes, f.peak = minutes, peak
}

func (f *fakeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query().Get("query")
	at := r.URL.Query().Get("time")
	f.asked = append(f.asked, q+" @"+at)
	if f.failRate && strings.Contains(q, "rate(") {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"status":"error","error":"overloaded"}`)
		return
	}
	if f.series != nil && strings.HasPrefix(q, "distinct_over_time(") {
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":%s}}`, f.restartsAt(q, at))
		return
	}
	v, metric := f.peak, "{}"
	if f.firstEmpty && strings.HasPrefix(q, "sum(increase_prometheus(") {
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
		return
	}
	switch {
	case f.early > 0 && strings.HasPrefix(q, "max_over_time(") && (strings.Contains(q, "})") || strings.Contains(q, "rate(") && !strings.Contains(q, "[1m]) and last_over_time(")):
		v = f.early
	case strings.HasPrefix(q, "count_over_time"):
		v = float64(f.minutes)
	case strings.HasPrefix(q, "distinct_over_time("):
		v, metric = 0, `{"container":"probe","pod":"probe-0"}`
	case f.settle > 0 && strings.HasPrefix(q, "max_over_time(") && strings.Contains(q, "rate(") && f.reachesSettle(q, at):
		v = f.settle
	case f.lateFrom > 0 && atAfter(at, f.lateFrom):
		v = f.late
	}
	result := "[]"
	if f.minutes > 0 && (!f.unsampled || !strings.HasPrefix(q, "count_over_time((sum(last_over_time(")) {
		result = fmt.Sprintf(`[{"metric":%s,"value":[%s,"%g"]}]`, metric, at, v)
	}
	_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":%s}}`, result)
}

// startSeries is the start time of a container in a pod as the kubelet
// reports it: one series, whose value is the last start.
type startSeries struct {
	pod, container string
	samples        [][2]int64 // time, start time
}

// running is the samples of a container that started at start, every 15 s
// from then to to.
func running(start, to int64) [][2]int64 {
	var s [][2]int64
	for t := start; t <= to; t += 15 {
		s = append(s, [2]int64{t, start})
	}
	return s
}

var startTerm = regexp.MustCompile(`^\(?(distinct|min)_over_time\(container_start_time_seconds\{[^}]*\}\[(\d+)s\]\)(?: (<=|>) bool (\d+)\))?$`)

// restartsAt answers a difference of distinct_over_time and min_over_time
// comparisons of the start times, per series, from the samples.
func (f *fakeStore) restartsAt(q, at string) string {
	end, err := strconv.ParseInt(at, 10, 64)
	if err != nil {
		return "[]"
	}
	var rows []string
series:
	for _, ser := range f.series {
		var v int64
		for i, term := range strings.Split(q, " - ") {
			m := startTerm.FindStringSubmatch(term)
			if m == nil {
				return "[]"
			}
			w, _ := strconv.ParseInt(m[2], 10, 64)
			seen, low := map[int64]bool{}, int64(0)
			for _, p := range ser.samples {
				if p[0] > end-w && p[0] <= end {
					if len(seen) == 0 || p[1] < low {
						low = p[1]
					}
					seen[p[1]] = true
				}
			}
			if len(seen) == 0 {
				continue series
			}
			x := int64(len(seen))
			if m[1] == "min" {
				than, _ := strconv.ParseInt(m[4], 10, 64)
				x = 0
				if m[3] == "<=" && low <= than || m[3] == ">" && low > than {
					x = 1
				}
			}
			if i > 0 {
				x = -x
			}
			v += x
		}
		rows = append(rows, fmt.Sprintf(`{"metric":{"container":%q,"pod":%q},"value":[%s,"%d"]}`, ser.container, ser.pod, at, v))
	}
	return "[" + strings.Join(rows, ",") + "]"
}

var subRange = regexp.MustCompile(`\[(\d+)s:60s\]\)$`)

// reachesSettle: the store's rate() starts a minute from the last sample
// before it, so the first minute mark of the subquery reaches back to the
// minute before it.
func (f *fakeStore) reachesSettle(q, at string) bool {
	m := subRange.FindStringSubmatch(q)
	end, err := strconv.ParseInt(at, 10, 64)
	if m == nil || err != nil {
		return false
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	start := end - n
	first := start - start%60 + 60
	return first-60 <= f.settleEnd
}

func atAfter(at string, t int64) bool {
	n, err := strconv.ParseInt(at, 10, 64)
	return err == nil && n > t
}

// checkedUpdate is an update of app "probe" that was applied at start and
// is healthy with the change, ready for its checks.
func checkedUpdate(t *testing.T, start time.Time, checks ...cellv1.Check) (*cellv1.ChangeRequest, *cellv1.App) {
	t.Helper()
	spec := plainSpec("probe")
	spec.Version = "2"
	app := &cellv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "probe", UID: "uid-probe", Generation: 2,
			Annotations: map[string]string{lockKey: "ChangeRequest/probe-update"}},
		Spec: spec,
		Status: cellv1.AppStatus{ObservedGeneration: 2, Conditions: []metav1.Condition{{Type: condReady, Status: metav1.ConditionTrue,
			ObservedGeneration: 2, Reason: "Healthy", LastTransitionTime: metav1.NewTime(start)}}},
	}
	cr := &cellv1.ChangeRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "probe-update", UID: "uid-change", Finalizers: []string{changeFinalizer}},
		Spec: cellv1.ChangeRequestSpec{App: "probe", Action: "update", Reason: "smaller cache", Patch: rawJSON(t, map[string]string{"version": "2"}),
			Approval: cellv1.Approval{Required: true, Decision: "Approved", By: "bob"}, Checks: checks},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunRunning, Backup: "none", AppUID: "uid-probe",
			StartedAt: ptr(metav1.NewTime(start.Add(-time.Minute))), PreviousSpec: rawJSON(t, plainSpec("probe")),
			BaseGeneration: 1, AppliedGeneration: 2, AppliedAt: ptr(metav1.NewTime(start))},
	}
	return cr, app
}

type checkRig struct {
	t     *testing.T
	c     client.Client
	r     *ChangeReconciler
	store *fakeStore
	now   time.Time
	name  string
}

func newCheckRig(t *testing.T, cr *cellv1.ChangeRequest, objs ...client.Object) *checkRig {
	t.Helper()
	store := &fakeStore{}
	srv := httptest.NewServer(store)
	t.Cleanup(srv.Close)
	rig := &checkRig{t: t, c: fakeClient(k8s.Scheme(), append(objs, cr)...), store: store, name: cr.Name}
	rig.r = &ChangeReconciler{Client: rig.c, Metrics: srv.URL, Now: func() time.Time { return rig.now }}
	return rig
}

// at reconciles the change at the given time and returns it.
func (g *checkRig) at(now time.Time) *cellv1.ChangeRequest {
	g.t.Helper()
	g.now = now
	ctx := context.Background()
	if _, err := g.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: g.name}}); err != nil {
		g.t.Fatal(err)
	}
	var cr cellv1.ChangeRequest
	if err := g.c.Get(ctx, client.ObjectKey{Name: g.name}, &cr); err != nil {
		g.t.Fatal(err)
	}
	return &cr
}

func (g *checkRig) tasks() []cellv1.Task {
	g.t.Helper()
	var list cellv1.TaskList
	if err := g.c.List(context.Background(), &list); err != nil {
		g.t.Fatal(err)
	}
	return list.Items
}

// The checks start once the app settled with the change; the change ends
// when they passed, with what they saw beside the span before the change.
func TestChangeChecksPass(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "memoryBelow", Max: 1 << 30, For: 120}, cellv1.Check{Kind: "noRestarts", For: 60})
	g := newCheckRig(t, cr, app)
	g.store.set(2, 300<<20)

	got := g.at(start)
	if got.Status.Phase != cellv1.RunRunning || got.Status.CheckedFrom == nil || !got.Status.CheckedFrom.Equal(ptr(metav1.NewTime(start.Add(checkSettle)))) ||
		!strings.Contains(got.Status.Message, "checks start at") {
		t.Fatalf("settling: %s %q %v", got.Status.Phase, got.Status.Message, got.Status.CheckedFrom)
	}
	if got := g.at(start.Add(time.Minute)); len(g.store.asked) != 0 || got.Status.Phase != cellv1.RunRunning {
		t.Fatalf("asked the store while settling: %v", g.store.asked)
	}
	// One minute in: below the limit, but the spans are not over.
	got = g.at(start.Add(checkSettle + time.Minute))
	if got.Status.Phase != cellv1.RunRunning || got.Status.Checks[0].State != "" || got.Status.Checks[1].State != "" {
		t.Fatalf("decided early: %s %+v", got.Status.Phase, got.Status.Checks)
	}
	got = g.at(start.Add(checkSettle + 2*time.Minute + checkGrace))
	if got.Status.Phase != cellv1.RunSucceeded || got.Status.Message != "app healthy with the change; checks 2 passed" {
		t.Fatalf("after the spans: %s %q", got.Status.Phase, got.Status.Message)
	}
	mem := got.Status.Checks[0]
	if mem.State != "Passed" || mem.Observed == nil || *mem.Observed != 300<<20 || mem.Before == nil || mem.At == nil {
		t.Errorf("memory check %+v", mem)
	}
	if !strings.Contains(g.store.asked[0], `namespace="app-probe"`) || !strings.Contains(g.store.asked[0], "[60s:60s]") {
		t.Errorf("query %q", g.store.asked[0])
	}
	if got.Status.Checks[1].State != "Passed" {
		t.Errorf("restart check %+v", got.Status.Checks[1])
	}
	if len(g.tasks()) != 0 {
		t.Errorf("tasks opened: %+v", g.tasks())
	}
}

// A check that fails while the change holds the app rolls the update back.
func TestChangeCheckFailureRollsBack(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "memoryBelow", Max: 1 << 30, For: 600})
	g := newCheckRig(t, cr, app)
	g.store.set(1, 2<<30)
	g.at(start)
	got := g.at(start.Add(checkSettle + time.Minute))
	if got.Status.Restore != "none" || got.Status.Checks[0].State != "Failed" ||
		got.Status.Message != "check memory below 1Gi for 10m0s failed: reached 2Gi, limit 1Gi, rolling back" {
		t.Fatalf("failed check: %q %q %+v", got.Status.Restore, got.Status.Message, got.Status.Checks)
	}
	// The rollback goes on as after a failed health check.
	g.at(start.Add(checkSettle + 2*time.Minute))
	var back cellv1.App
	if err := g.c.Get(context.Background(), client.ObjectKey{Name: "probe"}, &back); err != nil {
		t.Fatal(err)
	}
	if back.Spec.Version != "1.0" {
		t.Errorf("spec not rolled back: %s", back.Spec.Version)
	}
}

// A store that measures too little leaves the check inconclusive: the change
// succeeds and the ops agent is asked.
func TestChangeCheckInconclusive(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "cpuBelow", Max: 500, For: 300})
	g := newCheckRig(t, cr, app)
	g.at(start)
	g.store.set(1, 100) // and the first minute
	if got := g.at(start.Add(checkSettle + 5*time.Minute + checkGrace)); got.Status.Phase != cellv1.RunRunning {
		t.Fatalf("decided on 2 of 5 minutes: %s %+v", got.Status.Phase, got.Status.Checks)
	}
	got := g.at(start.Add(checkSettle + 5*time.Minute + checkGiveUp))
	if got.Status.Phase != cellv1.RunSucceeded || !strings.HasSuffix(got.Status.Message, "checks 1 inconclusive") ||
		got.Status.Checks[0].Message != "the metrics store measured 2 of 5 minutes" {
		t.Fatalf("inconclusive: %s %q %+v", got.Status.Phase, got.Status.Message, got.Status.Checks)
	}
	tasks := g.tasks()
	if len(tasks) != 1 || tasks[0].Spec.Kind != "diagnose" || tasks[0].Spec.App != "probe" ||
		!strings.Contains(tasks[0].Spec.Input, "check processor below 500m for 5m0s inconclusive") {
		t.Fatalf("tasks %+v", tasks)
	}
}

// A check longer than the verify window goes on after the change succeeded;
// a restart then opens a diagnose task, once.
func TestChangeCheckWatch(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "noRestarts", For: 3600})
	g := newCheckRig(t, cr, app)
	g.at(start)
	from := start.Add(checkSettle)
	if got := g.at(from.Add(5 * time.Minute)); got.Status.Phase != cellv1.RunRunning {
		t.Fatalf("verify window: %s %q", got.Status.Phase, got.Status.Message)
	}
	got := g.at(from.Add(verifyWindow + checkGrace))
	if got.Status.Phase != cellv1.RunSucceeded || got.Status.Message != "app healthy with the change; watching no restarts for 1h0m0s" {
		t.Fatalf("handed to the watch: %s %q", got.Status.Phase, got.Status.Message)
	}
	var held cellv1.App
	if err := g.c.Get(context.Background(), client.ObjectKey{Name: "probe"}, &held); err != nil || held.Annotations[lockKey] != "" {
		t.Fatalf("the app is still held while watched: %v %v", held.Annotations, err)
	}
	// The pod that restarted is gone by now: the store still has its start
	// times.
	g.store.set(25, 0)
	f := from.Unix()
	g.store.series = []startSeries{{"probe-0", "probe", append(running(f-600, f+105), running(f+120, f+600)...)}}
	got = g.at(from.Add(25 * time.Minute))
	res := got.Status.Checks[0]
	if got.Status.Phase != cellv1.RunSucceeded || res.State != "Failed" || res.Observed == nil || *res.Observed != 1 ||
		res.Message != "1 container restarts, the most in container probe of pod probe-0" ||
		!strings.Contains(strings.Join(g.store.asked, "\n"), `distinct_over_time(container_start_time_seconds{namespace="app-probe"}[1500s]) - (min_over_time(container_start_time_seconds{namespace="app-probe"}[1500s]) <= bool `+strconv.FormatInt(f, 10)+`) - (min_over_time(container_start_time_seconds{namespace="app-probe"}[2100s]) > bool `+strconv.FormatInt(f, 10)+`)`) {
		t.Fatalf("watched restart: %s %+v", got.Status.Phase, res)
	}
	g.at(from.Add(30 * time.Minute))
	if tasks := g.tasks(); len(tasks) != 1 || !strings.Contains(tasks[0].Spec.Input, "change probe-update: check no restarts for 1h0m0s failed") {
		t.Fatalf("tasks %+v", tasks)
	}
}

// A later change of the app ends the watch: what comes after is not this
// change's.
func TestChangeCheckWatchEndsWithNextChange(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "noRestarts", For: 3600})
	g := newCheckRig(t, cr, app)
	g.at(start)
	from := start.Add(checkSettle)
	g.at(from.Add(verifyWindow + checkGrace))
	next := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "probe-update-2"},
		Spec:   cellv1.ChangeRequestSpec{App: "probe", Action: "restart"},
		Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunSucceeded, StartedAt: ptr(metav1.NewTime(from.Add(20 * time.Minute)))}}
	if err := g.c.Create(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	got := g.at(from.Add(25 * time.Minute))
	if res := got.Status.Checks[0]; res.State != "Ended" || res.Message != "change probe-update-2 came after" {
		t.Fatalf("watch after the next change: %+v", res)
	}
	if res, err := g.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: g.name}}); err != nil || res.RequeueAfter != 0 {
		t.Fatalf("still watching: %+v %v", res, err)
	}
}

// A reconcile late after the verify window judges a longer check only up
// to the window's end: what came later is the watch's, and fails the check
// without a rollback.
func TestChangeCheckLateReconcile(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "memoryBelow", Max: 1 << 30, For: 3600})
	g := newCheckRig(t, cr, app)
	g.at(start)
	from := start.Add(checkSettle)
	g.store.set(40, 300<<20)
	g.store.late, g.store.lateFrom = 2<<30, from.Add(verifyWindow).Unix()
	got := g.at(from.Add(40 * time.Minute))
	if got.Status.Phase != cellv1.RunSucceeded || got.Status.Checks[0].State != "" ||
		got.Status.Message != "app healthy with the change; watching memory below 1Gi for 1h0m0s" {
		t.Fatalf("late verify: %s %q %+v", got.Status.Phase, got.Status.Message, got.Status.Checks)
	}
	got = g.at(from.Add(41 * time.Minute))
	if res := got.Status.Checks[0]; got.Status.Phase != cellv1.RunSucceeded || res.State != "Failed" || got.Status.Restore != "" {
		t.Fatalf("watch after the window: %s %q %+v", got.Status.Phase, got.Status.Restore, res)
	}
	if tasks := g.tasks(); len(tasks) != 1 || !strings.Contains(tasks[0].Spec.Input, "check memory below 1Gi for 1h0m0s failed") {
		t.Fatalf("tasks %+v", tasks)
	}
}

// Checks that passed do not end the change while the app is unhealthy:
// it waits for the app, within its health timeout.
func TestChangeChecksWaitForHealthyApp(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "noRestarts", For: 60})
	app.Spec.Health.TimeoutSeconds = 300
	g := newCheckRig(t, cr, app)
	g.store.set(1, 0)
	g.at(start)
	from := start.Add(checkSettle)
	setReady := func(status metav1.ConditionStatus, at time.Time) {
		t.Helper()
		var a cellv1.App
		if err := g.c.Get(context.Background(), client.ObjectKey{Name: "probe"}, &a); err != nil {
			t.Fatal(err)
		}
		a.Status.Conditions[0].Status, a.Status.Conditions[0].LastTransitionTime = status, metav1.NewTime(at)
		if err := g.c.Status().Update(context.Background(), &a); err != nil {
			t.Fatal(err)
		}
	}
	setReady(metav1.ConditionFalse, from.Add(30*time.Second))
	got := g.at(from.Add(time.Minute + checkGrace))
	if got.Status.Phase != cellv1.RunRunning || got.Status.Checks[0].State != "Passed" ||
		got.Status.Message != "checks done, waiting for the app to be healthy again" {
		t.Fatalf("unhealthy app: %s %q %+v", got.Status.Phase, got.Status.Message, got.Status.Checks)
	}
	setReady(metav1.ConditionTrue, from.Add(2*time.Minute+30*time.Second))
	if got := g.at(from.Add(3 * time.Minute)); got.Status.Phase != cellv1.RunSucceeded {
		t.Fatalf("healthy again: %s %q", got.Status.Phase, got.Status.Message)
	}
}

// A short check passes only on 80% of its minutes, rounded up: one of two
// is not enough.
func TestChangeCheckSparseShortSpan(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "memoryBelow", Max: 1 << 30, For: 120})
	g := newCheckRig(t, cr, app)
	g.store.set(1, 300<<20)
	g.at(start)
	from := start.Add(checkSettle)
	if got := g.at(from.Add(2*time.Minute + checkGrace)); got.Status.Phase != cellv1.RunRunning || got.Status.Checks[0].State != "" {
		t.Fatalf("passed on 1 of 2 minutes: %s %+v", got.Status.Phase, got.Status.Checks)
	}
	if got := g.at(from.Add(2*time.Minute + checkGiveUp)); got.Status.Checks[0].Message != "the metrics store measured 1 of 2 minutes" {
		t.Fatalf("sparse: %+v", got.Status.Checks)
	}
}

// The app's health holds up to the window's end, like the checks: a late
// reconcile rolls back an app that turned unhealthy in the window, not one
// that turned unhealthy in the grace minute after it.
func TestChangeCheckLateUnhealthy(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	from := start.Add(checkSettle)
	for _, tc := range []struct {
		since    time.Duration
		rollback bool
	}{{verifyWindow + 30*time.Second, false}, {verifyWindow - 30*time.Second, true}} {
		cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "memoryBelow", Max: 1 << 30, For: 3600})
		g := newCheckRig(t, cr, app)
		g.at(start)
		var a cellv1.App
		if err := g.c.Get(context.Background(), client.ObjectKey{Name: "probe"}, &a); err != nil {
			t.Fatal(err)
		}
		a.Status.Conditions[0].Status, a.Status.Conditions[0].LastTransitionTime = metav1.ConditionFalse, metav1.NewTime(from.Add(tc.since))
		if err := g.c.Status().Update(context.Background(), &a); err != nil {
			t.Fatal(err)
		}
		g.store.set(40, 300<<20)
		got := g.at(from.Add(40 * time.Minute))
		if rolled := got.Status.Restore != ""; rolled != tc.rollback {
			t.Fatalf("unhealthy since %s: %s %q %q", tc.since, got.Status.Phase, got.Status.Restore, got.Status.Message)
		}
		if !tc.rollback && (got.Status.Phase != cellv1.RunSucceeded ||
			got.Status.Message != "app healthy with the change; watching memory below 1Gi for 1h0m0s; unhealthy since 2026-11-29T10:17:30Z, after the checks") {
			t.Fatalf("late unhealthy: %s %q", got.Status.Phase, got.Status.Message)
		}
	}
}

// Restarts count by start time: only containers that started after the
// check began, not one that restarted while the app settled or a series
// the store began to keep late. The minutes such a store missed leave the
// check inconclusive.
func TestChangeCheckRestartsByStartTime(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "noRestarts", For: 600})
	g := newCheckRig(t, cr, app)
	g.at(start)
	from := start.Add(checkSettle)
	g.store.set(6, 0)
	if got := g.at(from.Add(10*time.Minute + checkGrace)); got.Status.Phase != cellv1.RunRunning || got.Status.Checks[0].State != "" {
		t.Fatalf("decided on 6 of 10 minutes: %s %q %+v", got.Status.Phase, got.Status.Message, got.Status.Checks)
	}
	sel, f := `container_start_time_seconds{namespace="app-probe"}`, strconv.FormatInt(from.Unix(), 10)
	if want := "distinct_over_time(" + sel + "[600s]) - (min_over_time(" + sel + "[600s]) <= bool " + f + ") - (min_over_time(" + sel + "[1200s]) > bool " + f + ")"; !strings.Contains(strings.Join(g.store.asked, "\n"), want) {
		t.Fatalf("restarts not counted from the check's start: %v", g.store.asked)
	}
	got := g.at(from.Add(10*time.Minute + checkGiveUp))
	if res := got.Status.Checks[0]; got.Status.Phase != cellv1.RunSucceeded || res.State != "Inconclusive" ||
		res.Message != "the metrics store measured 6 of 10 minutes" {
		t.Fatalf("late collection: %s %+v", got.Status.Phase, res)
	}
}

// A container that starts again in its pod is a restart, also in a pod
// of a new name and after the kubelet's wait to start it again; the first
// start of a pod of a new name is not: a backup Job's pod during a check
// fails nothing. The kubelet keeps one series per pod and container.
func TestChangeCheckRestartsInPods(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	f := start.Add(checkSettle).Unix() // the check's start
	end := f + 120
	before := running(f-600, end)
	for _, tc := range []struct {
		name   string
		series []startSeries
		want   string
	}{
		{"none", []startSeries{{"probe-0", "probe", before}}, "no container restarted"},
		{"job pod", []startSeries{{"probe-0", "probe", before}, {"backup-x", "restic", running(f+30, f+90)}}, "no container restarted"},
		{"kept late", []startSeries{{"probe-0", "probe", running(f-600, end)[42:]}}, "no container restarted"},
		{"in its pod", []startSeries{{"probe-0", "probe", append(running(f-600, f+25), running(f+30, end)...)}},
			"1 container restarts, the most in container probe of pod probe-0"},
		{"after the wait", []startSeries{{"probe-0", "probe", append(running(f-600, f-30), running(f+20, end)...)}},
			"1 container restarts, the most in container probe of pod probe-0"},
		{"in a new pod", []startSeries{{"probe-0", "probe", before}, {"probe-1", "probe", append(running(f+10, f+45), running(f+50, end)...)}},
			"1 container restarts, the most in container probe of pod probe-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "noRestarts", For: 120})
			g := newCheckRig(t, cr, app)
			g.at(start)
			g.store.set(2, 0)
			g.store.series = tc.series
			got := g.at(time.Unix(end, 0).Add(checkGrace))
			if res := got.Status.Checks[0]; res.Message != tc.want {
				t.Fatalf("restarts: %s %+v", got.Status.Phase, got.Status.Checks)
			}
		})
	}
}

// The checks start on a whole minute after the settle, and a processor
// check's first minute comes from its own samples: a spike only in the
// settle, which rate() would reach from the first minute mark, fails no
// healthy update.
func TestChangeCheckWholeMinutes(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 30, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "cpuBelow", Max: 500, For: 180})
	g := newCheckRig(t, cr, app)
	from := time.Date(2026, 11, 29, 10, 3, 0, 0, time.UTC)
	if got := g.at(start); got.Status.CheckedFrom == nil || !got.Status.CheckedFrom.Time.Equal(from) {
		t.Fatalf("checks start at %v, not the whole minute after the settle", got.Status.CheckedFrom)
	}
	g.store.set(2, 100)
	g.store.settle, g.store.settleEnd = 900, from.Unix()
	got := g.at(from.Add(3*time.Minute + checkGrace))
	if res := got.Status.Checks[0]; res.State != "Passed" || res.Message != "at most 100m, limit 500m" {
		t.Fatalf("settle spike: %s %+v", got.Status.Phase, got.Status.Checks)
	}
	c := `(container_cpu_usage_seconds_total{namespace="app-probe"}[1m])`
	asked := strings.Join(g.store.asked, "\n")
	for _, want := range []string{
		"sum(increase_prometheus" + c + " / (tlast_over_time" + c + " - tfirst_over_time" + c + ")) * 1000 @" + strconv.FormatInt(from.Add(time.Minute).Unix(), 10),
		"max_over_time((sum(rate" + c + " and last_over_time(container_cpu_usage_seconds_total{namespace=\"app-probe\"}[1m] offset 1m)) * 1000)[120s:60s]) @" + strconv.FormatInt(from.Add(3*time.Minute).Unix(), 10),
	} {
		if !strings.Contains(asked, want) {
			t.Fatalf("not asked %q: %v", want, g.store.asked)
		}
	}
}

// A store that fails on the rest of a processor check keeps the first
// minute's peak: over the limit, it fails the check and rolls back, also on
// a reconcile late enough to give up on the store.
func TestChangeCheckFirstMinuteSurvivesStoreError(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "cpuBelow", Max: 500, For: 300})
	g := newCheckRig(t, cr, app)
	g.at(start)
	from := start.Add(checkSettle)
	g.store.set(5, 900)
	g.store.failRate = true
	got := g.at(from.Add(5*time.Minute + checkGiveUp))
	if res := got.Status.Checks[0]; got.Status.Restore != "none" || res.State != "Failed" || res.Message != "reached 900m, limit 500m" {
		t.Fatalf("first minute lost: %s %q %+v", got.Status.Phase, got.Status.Restore, got.Status.Checks)
	}
}

// With sparse samples, a peak comes from the check's own span, never from
// before its start: memory from its samples in each minute, the processor
// from a container's minutes after one with its samples, also when another
// container has samples in every minute.
func TestChangeCheckSparseSamplesBeforeStart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		check      cellv1.Check
		minutes    int
		peak       float64
		firstEmpty bool
		want       string
	}{
		{"memory", cellv1.Check{Kind: "memoryBelow", Max: 1 << 30, For: 120}, 2, 300 << 20, false, "Passed"},
		{"cpu", cellv1.Check{Kind: "cpuBelow", Max: 500, For: 180}, 2, 100, true, "Inconclusive"},
		{"cpu of one container of two", cellv1.Check{Kind: "cpuBelow", Max: 500, For: 180}, 2, 100, false, "Passed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
			cr, app := checkedUpdate(t, start, tc.check)
			g := newCheckRig(t, cr, app)
			g.at(start)
			from := start.Add(checkSettle)
			g.store.set(tc.minutes, tc.peak)
			g.store.early, g.store.firstEmpty = float64(2*tc.check.Max), tc.firstEmpty
			span := time.Duration(tc.check.For) * time.Second
			got := g.at(from.Add(span + checkGiveUp))
			if res := got.Status.Checks[0]; res.State != tc.want {
				t.Fatalf("peak before the start: %s %+v", got.Status.Phase, got.Status.Checks)
			}
		})
	}
}

// A minute without samples is no measured minute, with sparse samples
// too: every check counts the minutes the store has a sample in. The
// processor's first minute comes from its own samples.
func TestChangeCheckCountsSamples(t *testing.T) {
	for _, tc := range []struct {
		check   cellv1.Check
		minutes int // what the store answers when it does
		want    string
	}{
		{cellv1.Check{Kind: "cpuBelow", Max: 500, For: 120}, 1, "the metrics store measured 1 of 2 minutes"},
		{cellv1.Check{Kind: "memoryBelow", Max: 1 << 30, For: 120}, 2, "the metrics store measured 0 of 2 minutes"},
		{cellv1.Check{Kind: "noRestarts", For: 120}, 2, "the metrics store measured 0 of 2 minutes"},
	} {
		t.Run(tc.check.Kind, func(t *testing.T) {
			start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
			cr, app := checkedUpdate(t, start, tc.check)
			g := newCheckRig(t, cr, app)
			g.at(start)
			from := start.Add(checkSettle)
			g.store.set(tc.minutes, 100)
			g.store.unsampled = true
			got := g.at(from.Add(2*time.Minute + checkGiveUp))
			if res := got.Status.Checks[0]; res.State != "Inconclusive" || res.Message != tc.want {
				t.Fatalf("sparse samples: %s %+v", got.Status.Phase, got.Status.Checks)
			}
		})
	}
}

// A response-time check reads the public probes (E-312): it passes below
// its limit, and a failed probe fails it whatever the limit.
func TestChangeCheckResponseTime(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "responseTimeBelow", Max: 800, For: 120})
	g := newCheckRig(t, cr, app)
	g.store.set(2, 250)
	g.at(start)
	got := g.at(start.Add(checkSettle + 2*time.Minute + checkGrace))
	res := got.Status.Checks[0]
	if got.Status.Phase != cellv1.RunSucceeded || res.State != "Passed" || res.Observed == nil || *res.Observed != 250 || res.Message != "at most 250ms, limit 800ms" {
		t.Fatalf("passing: %s %+v", got.Status.Phase, res)
	}
	if q := g.store.asked[0]; !strings.Contains(q, `{app="probe",probe="public"}`) || !strings.Contains(q, "probe_success") {
		t.Errorf("query %q", q)
	}

	cr, app = checkedUpdate(t, start, cellv1.Check{Kind: "responseTimeBelow", Max: 800, For: 600})
	g = newCheckRig(t, cr, app)
	g.store.set(1, probeFailedMs)
	g.at(start)
	got = g.at(start.Add(checkSettle + time.Minute))
	if got.Status.Checks[0].State != "Failed" || got.Status.Message != "check response time below 800ms for 10m0s failed: a probe of the public address failed, rolling back" {
		t.Fatalf("failed probe: %q %+v", got.Status.Message, got.Status.Checks)
	}
}

// fakeLogs answers counts of log lines: matched for a query with a phrase,
// all for one without (E-317).
type fakeLogs struct {
	mu           sync.Mutex
	matched, all int64
	asked        []string
}

func (f *fakeLogs) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query().Get("query")
	f.asked = append(f.asked, q)
	n := f.all
	if strings.Count(q, `"`) > 2 {
		n = f.matched
	}
	_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"lines"},"value":[1796473800,"%d"]}]}}`, n)
}

// A logLineGone check fails as soon as the line shows, passes once its span
// had lines of the app and none with the text, and stays inconclusive when
// no line of the app arrived (E-317).
func TestChangeCheckLogLine(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	rig := func(matched, all int64) (*checkRig, *fakeLogs) {
		cr, app := checkedUpdate(t, start, cellv1.Check{Kind: "logLineGone", Text: `cache "full"`, For: 300})
		g := newCheckRig(t, cr, app)
		logs := &fakeLogs{matched: matched, all: all}
		srv := httptest.NewServer(logs)
		t.Cleanup(srv.Close)
		g.r.Logs = srv.URL
		g.at(start)
		return g, logs
	}

	g, logs := rig(0, 40)
	got := g.at(start.Add(checkSettle + 5*time.Minute + checkGrace))
	res := got.Status.Checks[0]
	if got.Status.Phase != cellv1.RunSucceeded || res.State != "Passed" || res.Observed == nil || *res.Observed != 0 || res.Message != `none of 40 log lines held "cache \"full\""` {
		t.Fatalf("passing: %s %+v", got.Status.Phase, res)
	}
	if q := logs.asked[0]; q != `_stream:{kubernetes.pod_namespace="app-probe"} | delete kubernetes.*, _stream, _stream_id, _time, output_stream | filter *:"cache \"full\"" | stats count() lines` {
		t.Errorf("query %s", q)
	}

	g, _ = rig(3, 40)
	got = g.at(start.Add(checkSettle + time.Minute))
	if got.Status.Checks[0].State != "Failed" || got.Status.Message != `check no log line with "cache \"full\"" for 5m0s failed: 3 log lines with "cache \"full\"", rolling back` {
		t.Fatalf("failing: %q %+v", got.Status.Message, got.Status.Checks)
	}

	g, _ = rig(0, 0)
	if got := g.at(start.Add(checkSettle + 5*time.Minute + checkGrace)); got.Status.Phase != cellv1.RunRunning {
		t.Fatalf("passed without a line of the app: %s %+v", got.Status.Phase, got.Status.Checks)
	}
	got = g.at(start.Add(checkSettle + 5*time.Minute + checkGiveUp))
	if res := got.Status.Checks[0]; res.State != "Inconclusive" || res.Message != "no log line of the app reached the log store in the span" {
		t.Fatalf("silent app: %+v", res)
	}
}
