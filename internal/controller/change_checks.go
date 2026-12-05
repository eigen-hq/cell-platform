package controller

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// The checks of a change (E-108). They start once the app is healthy with
// the change and had checkSettle to settle. The change holds the app while
// it verifies, for at most verifyWindow: a check that fails then fails the
// change (an update rolls back). Checks that run longer go on after the
// change succeeded, without the app; a failure then opens a diagnose task.
const (
	checkSettle  = 2 * time.Minute
	verifyWindow = 15 * time.Minute
	// checkGrace lets the store take in the last samples of a span.
	checkGrace = time.Minute
	// checkGiveUp after a span: what the store has not answered by then
	// leaves the check inconclusive.
	checkGiveUp = 3 * time.Minute
	// restartLookback is how long before a span a container's start in its
	// pod still makes the next one in the span a restart: past the
	// kubelet's longest wait before it starts a crashed container again,
	// five minutes.
	restartLookback = 10 * time.Minute
	watchEvery      = 5 * time.Minute
	// checkGap is the least time between two passes over the store for one
	// change: app events wake a verifying change far more often.
	checkGap = 30 * time.Second
)

// Kinds of a check.
const (
	checkMemory   = "memoryBelow"
	checkCPU      = "cpuBelow"
	checkResponse = "responseTimeBelow"
	checkRestarts = "noRestarts"
	checkLogLine  = "logLineGone"
)

// probeFailedMs is the reading of a minute in which a public probe failed:
// the probe's timeout (deploy/base/metrics.yaml), so a route that broke
// fails a response-time check instead of leaving it unmeasured.
const probeFailedMs = 10000

// Check states.
const (
	checkPassed       = "Passed"
	checkFailed       = "Failed"
	checkInconclusive = "Inconclusive"
	checkEnded        = "Ended"
)

// duePass tells whether the change may ask the store again and, if so,
// notes the pass.
func (r *ChangeReconciler) duePass(cr *cellv1.ChangeRequest) bool {
	now, key := r.now(), passKey(cr)
	if last, ok := r.passes.Load(key); ok && now.Sub(last.(time.Time)) < checkGap {
		return false
	}
	r.passes.Store(key, now)
	return true
}

func passKey(cr *cellv1.ChangeRequest) string { return cr.Name + "/" + string(cr.UID) }

func checkSpan(c cellv1.Check) time.Duration { return time.Duration(c.For) * time.Second }

// describe names a check for people: "memory below 512Mi for 10m0s".
func describe(c cellv1.Check) string {
	span := checkSpan(c).String()
	switch c.Kind {
	case checkMemory:
		return "memory below " + checkValue(c.Kind, c.Max) + " for " + span
	case checkCPU:
		return "processor below " + checkValue(c.Kind, c.Max) + " for " + span
	case checkResponse:
		return "response time below " + checkValue(c.Kind, c.Max) + " for " + span
	case checkLogLine:
		return "no log line with " + strconv.Quote(c.Text) + " for " + span
	}
	return "no restarts for " + span
}

func checkValue(kind string, v int64) string {
	switch kind {
	case checkMemory:
		return resource.NewQuantity(v, resource.BinarySI).String()
	case checkCPU:
		return resource.NewMilliQuantity(v, resource.DecimalSI).String()
	case checkResponse:
		return strconv.FormatInt(v, 10) + "ms"
	}
	return strconv.FormatInt(v, 10)
}

// checkMetric is the series a check kind reads.
var checkMetric = map[string]string{
	checkCPU:      "container_cpu_usage_seconds_total",
	checkMemory:   "container_memory_working_set_bytes",
	checkRestarts: "container_start_time_seconds",
}

// minute is the check kind's series of app over a minute.
func minute(kind, app string) string {
	return fmt.Sprintf(`%s{namespace=%q}[1m]`, checkMetric[kind], Namespace(app))
}

// sampled has a value for a minute when the store has a sample of the
// check kind's series in it: the last one, of app's containers together,
// which is also the memory check's reading. It holds only fixed text and
// the app's name. Without a window of its own, a
// selector looks back further when the samples are sparse, and rate()
// answers 0 for a minute without samples after one with (VictoriaMetrics
// v1.157.0): both would count a minute the store did not see, the selector
// also a sample from before the check started.
func sampled(kind, app string) string {
	return `sum(last_over_time(` + minute(kind, app) + `))`
}

// response is the response time of app's probes of kind (public, or for a
// copy inside: its address may send people on to its original's, E-319)
// in the minute before the time it is asked at, in milliseconds: the mean
// of the minute's probes, or probeFailedMs when one of them failed
// (E-312). covered has a value for a minute with a probe in it.
func response(app, kind string) (reading, covered string) {
	sel := cell.ProbeSelector(app, kind)
	reading = fmt.Sprintf(`(max(min_over_time(probe_success%s[1m]) == 0) * 0 + %d) or (avg(avg_over_time(probe_duration_seconds%s[1m])) * 1000)`, sel, probeFailedMs, sel)
	return reading, `max(last_over_time(probe_success` + sel + `[1m]))`
}

// firstCPU is the processor of app's containers in the minute before the
// time it is asked at, in millicores, from that minute's own samples.
func firstCPU(app string) string {
	c := `(` + minute(checkCPU, app) + `)`
	return `sum(increase_prometheus` + c + ` / (tlast_over_time` + c + ` - tfirst_over_time` + c + `)) * 1000`
}

// instant asks the store for query at the time at.
func (r *ChangeReconciler) instant(ctx context.Context, query string, at time.Time) ([]cell.Series, error) {
	return cell.QueryMetrics(ctx, r.Metrics, "/api/v1/query", url.Values{"query": {query}, "time": {strconv.FormatInt(at.Unix(), 10)}})
}

// minutes counts the minutes of the span before at the store has a value
// of expr for.
func (r *ChangeReconciler) minutes(ctx context.Context, expr string, at time.Time, span time.Duration) (int, error) {
	res, err := r.instant(ctx, fmt.Sprintf("count_over_time((%s)[%ds:60s])", expr, int(span.Seconds())), at)
	if err != nil || len(res) == 0 {
		return 0, err
	}
	_, v, _ := cell.Sample(res[0].Value)
	return int(v), nil
}

// peak is the highest value of expr over the span before at, by minute,
// and how many minutes the store has a value of cover for.
func (r *ChangeReconciler) peak(ctx context.Context, expr, cover string, at time.Time, span time.Duration) (*int64, int, error) {
	n, err := r.minutes(ctx, cover, at, span)
	if err != nil || n == 0 {
		return nil, n, err
	}
	res, err := r.instant(ctx, fmt.Sprintf("max_over_time((%s)[%ds:60s])", expr, int(span.Seconds())), at)
	if err != nil || len(res) == 0 {
		return nil, n, err
	}
	_, m, ok := cell.Sample(res[0].Value)
	if !ok {
		return nil, n, nil
	}
	v := int64(m)
	return &v, n, nil
}

// restarts counts how often the app's containers started again in their
// pod in the span before at and names the container that did most. The
// store keeps one series per pod and container whose value is its last
// start time (the kubelet's container_start_time_seconds), also of pods
// gone since, and every start in the span is a start time after its
// beginning: the query counts a series' distinct start times in the span,
// less the one from before it, and less the pod's first start when the
// series has none from before the span, restartLookback back. So the first
// start of a pod of a new name (of a Job or CronJob, a scale-up or a
// replaced Deployment pod) is no restart, nor is a restart while the app
// settled or a series the store began to keep late; one right after the
// span began is, with no sample of it in the span before needed.
func (r *ChangeReconciler) restarts(ctx context.Context, app string, at time.Time, span time.Duration) (*int64, string, error) {
	sel := fmt.Sprintf(`%s{namespace=%q}`, checkMetric[checkRestarts], Namespace(app))
	w, from := int(span.Seconds()), at.Add(-span).Unix()
	res, err := r.instant(ctx, fmt.Sprintf(`distinct_over_time(%s[%ds]) - (min_over_time(%s[%ds]) <= bool %d) - (min_over_time(%s[%ds]) > bool %d)`,
		sel, w, sel, w, from, sel, w+int(restartLookback.Seconds()), from), at)
	if err != nil || len(res) == 0 {
		return nil, "", err
	}
	var n, most int64
	var who string
	for _, s := range res {
		_, v, ok := cell.Sample(s.Value)
		if !ok {
			continue
		}
		n += int64(v)
		if int64(v) > most {
			most, who = int64(v), fmt.Sprintf("container %s of pod %s", s.Metric["container"], s.Metric["pod"])
		}
	}
	return &n, who, nil
}

// cpu is the processor's peak in the span before at and the minutes the
// store measured. rate() starts each minute from the store's last sample
// before it (VictoriaMetrics v1.157.0), for the span's first minute one from
// before the span (of the settle, for a check), so that minute comes from
// its own samples. The later minutes start from a sample in the span, and
// rate() covers the time between two minutes' samples.
func (r *ChangeReconciler) cpu(ctx context.Context, app string, at time.Time, span time.Duration) (*int64, int, error) {
	first := at.Add(time.Minute - span)
	res, err := r.instant(ctx, firstCPU(app), first)
	if err != nil {
		return nil, 0, err
	}
	var v *int64
	n := 0
	if len(res) > 0 {
		if _, m, ok := cell.Sample(res[0].Value); ok {
			v, n = ptr(int64(m)), 1
		}
	}
	if rest := at.Sub(first); rest >= time.Minute {
		// With sparse samples, rate() starts a container's minute from a
		// sample before the minute before (VictoriaMetrics v1.157.0), so the
		// minute counts only after one with the container's samples: from
		// the span's own, never the settle.
		c := minute(checkCPU, app)
		after := ` and last_over_time(` + c + ` offset 1m))`
		p, m, err := r.peak(ctx, `sum(rate(`+c+`)`+after+` * 1000`, `sum(last_over_time(`+c+`)`+after, at, rest)
		if err != nil {
			// The first minute still counts: over the limit, it fails the check.
			return v, n, err
		}
		if n += m; p != nil && (v == nil || *p > *v) {
			v = p
		}
	}
	return v, n, nil
}

// measure is what the store saw of check c in the span before at: the
// restarts or the peak, the minutes it measured, and for restarts the
// container that restarted most.
func (r *ChangeReconciler) measure(ctx context.Context, c cellv1.Check, app string, at time.Time, span time.Duration) (*int64, int, string, error) {
	switch c.Kind {
	case checkCPU:
		v, n, err := r.cpu(ctx, app, at, span)
		return v, n, "", err
	case checkMemory:
		v, n, err := r.peak(ctx, sampled(checkMemory, app), sampled(checkMemory, app), at, span)
		return v, n, "", err
	case checkResponse:
		kind := cell.ProbePublic
		var a cellv1.App
		if err := r.Get(ctx, client.ObjectKey{Name: app}, &a); client.IgnoreNotFound(err) != nil {
			return nil, 0, "", err
		} else if err == nil && a.Spec.CopyOf != nil {
			kind = cell.ProbeInside
		}
		reading, covered := response(app, kind)
		v, n, err := r.peak(ctx, reading, covered, at, span)
		return v, n, "", err
	}
	v, who, err := r.restarts(ctx, app, at, span)
	if err != nil || v == nil {
		return nil, 0, "", err
	}
	n, err := r.minutes(ctx, sampled(checkRestarts, app), at, span)
	return v, n, who, err
}

// logLines counts the log lines of app in the span before at that hold
// the check's text, and all its lines there: the store got the app's logs
// only if it has any (E-317).
func (r *ChangeReconciler) logLines(ctx context.Context, c cellv1.Check, app string, at time.Time, span time.Duration) (matched, all int64, err error) {
	ns := Namespace(app)
	if matched, err = cell.CountLogs(ctx, r.Logs, ns, c.Text, at.Add(-span), at); err != nil {
		return 0, 0, err
	}
	all, err = cell.CountLogs(ctx, r.Logs, ns, "", at.Add(-span), at)
	return matched, all, err
}

// evaluateLogLine decides a logLineGone check: one line with the text
// fails it at once; it passes once its span is over with no such line
// among lines of the app that reached the store. No line of the app at
// all is no evidence: the logs may not have arrived.
func (r *ChangeReconciler) evaluateLogLine(ctx context.Context, cr *cellv1.ChangeRequest, c cellv1.Check, at time.Time, span time.Duration, over, giveUp bool, decide func(state, msg string) cellv1.CheckResult) cellv1.CheckResult {
	matched, all, err := r.logLines(ctx, c, cr.Spec.App, at, span)
	var res cellv1.CheckResult
	switch {
	case err == nil && matched > 0:
		res = decide(checkFailed, fmt.Sprintf("%d log lines with %s", matched, strconv.Quote(c.Text)))
	case err == nil && over && all > 0:
		res = decide(checkPassed, fmt.Sprintf("none of %d log lines held %s", all, strconv.Quote(c.Text)))
	case giveUp && err != nil:
		return decide(checkInconclusive, "the log store does not answer: "+err.Error())
	case giveUp:
		return decide(checkInconclusive, "no log line of the app reached the log store in the span")
	default:
		return cellv1.CheckResult{}
	}
	res.Observed = &matched
	// For comparison: the same span before the change, at most a day.
	if started := cr.Status.StartedAt; started != nil {
		before, _, err := r.logLines(ctx, c, cr.Spec.App, started.Time, min(checkSpan(c), 24*time.Hour))
		if err != nil {
			logf.FromContext(ctx).Info("no comparison for a check", "change", cr.Name, "check", c.Kind, "error", err.Error())
		} else {
			res.Before = &before
		}
	}
	return res
}

// evaluate decides check i as far as the evidence goes. A result with an
// empty state runs on. A cutoff before the end of the check's span (the
// end of the verify window) limits the evidence to what came before it:
// up to there the check can fail but not pass, what comes later is the
// watch's.
func (r *ChangeReconciler) evaluate(ctx context.Context, cr *cellv1.ChangeRequest, i int, cutoff time.Time) cellv1.CheckResult {
	c := cr.Spec.Checks[i]
	from := cr.Status.CheckedFrom.Time
	until := from.Add(checkSpan(c))
	now := r.now()
	partial := !cutoff.IsZero() && cutoff.Before(until)
	at := until
	if partial {
		at = cutoff
	}
	if now.Before(at) {
		at = now
	}
	res := cellv1.CheckResult{}
	decide := func(state, msg string) cellv1.CheckResult {
		res.State, res.Message, res.At = state, msg, ptr(metav1.NewTime(now))
		return res
	}
	over := !partial && !now.Before(until.Add(checkGrace))
	giveUp := !partial && !now.Before(until.Add(checkGiveUp))
	if at.Sub(from) < time.Minute {
		return res
	}
	if c.Kind == checkLogLine {
		return r.evaluateLogLine(ctx, cr, c, at, at.Sub(from), over, giveUp, decide)
	}
	v, n, who, err := r.measure(ctx, c, cr.Spec.App, at, at.Sub(from))
	res.Observed = v
	limit := c.Max
	if c.Kind == checkRestarts {
		limit = 1
	}
	// The store has a value for every minute of the span (it starts on a
	// whole one): the check passes on at least 80% of them.
	expected := int(checkSpan(c) / time.Minute)
	want := int(math.Ceil(0.8 * float64(expected)))
	switch {
	case v != nil && *v >= limit && c.Kind == checkRestarts:
		res = decide(checkFailed, fmt.Sprintf("%d container restarts, the most in %s", *v, who))
	case v != nil && *v >= probeFailedMs && c.Kind == checkResponse:
		res = decide(checkFailed, "a probe of the public address failed")
	case v != nil && *v >= limit:
		res = decide(checkFailed, fmt.Sprintf("reached %s, limit %s", checkValue(c.Kind, *v), checkValue(c.Kind, c.Max)))
	case err == nil && v != nil && over && n >= want && c.Kind == checkRestarts:
		res = decide(checkPassed, "no container restarted")
	case err == nil && v != nil && over && n >= want:
		res = decide(checkPassed, fmt.Sprintf("at most %s, limit %s", checkValue(c.Kind, *v), checkValue(c.Kind, c.Max)))
	case giveUp && err != nil:
		return decide(checkInconclusive, "the metrics store does not answer: "+err.Error())
	case giveUp:
		return decide(checkInconclusive, fmt.Sprintf("the metrics store measured %d of %d minutes", n, expected))
	default:
		return res
	}
	// For comparison: the same span before the change, at most a day.
	if started := cr.Status.StartedAt; started != nil {
		before, _, _, err := r.measure(ctx, c, cr.Spec.App, started.Time, min(checkSpan(c), 24*time.Hour))
		if err != nil {
			logf.FromContext(ctx).Info("no comparison for a check", "change", cr.Name, "check", i, "error", err.Error())
		}
		res.Before = before
	}
	return res
}

// pass evaluates the open checks of the change up to cutoff (zero: no
// cutoff). It reports whether it asked the store and whether a result
// changed.
func (r *ChangeReconciler) pass(ctx context.Context, cr *cellv1.ChangeRequest, cutoff time.Time) (ran, changed bool) {
	if !r.duePass(cr) {
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for i := range cr.Spec.Checks {
		if cr.Status.Checks[i].State != "" {
			continue
		}
		if res := r.evaluate(ctx, cr, i, cutoff); res.State != "" {
			cr.Status.Checks[i], changed = res, true
		}
	}
	return true, changed
}

// diagnoseCheck hands a check that failed or stayed inconclusive to the
// ops agent. The cause names the change and the check, never a measured
// value: a pass that retries opens no second task.
func (r *ChangeReconciler) diagnoseCheck(ctx context.Context, cr *cellv1.ChangeRequest, i int) error {
	res := cr.Status.Checks[i]
	cause := fmt.Sprintf("change %s: check %s %s", cr.Name, describe(cr.Spec.Checks[i]), strings.ToLower(res.State))
	return openDiagnose(ctx, r, cr.Spec.App, cause, res.Message+"\n\nThe change: "+cr.Spec.Reason, warnedFor(cr))
}

// verify runs the checks while the change holds the app. healthy is the
// change's message when the app passed its health check; fail ends the
// change when a check fails or the app turns unhealthy again.
func (r *ChangeReconciler) verify(ctx context.Context, cr *cellv1.ChangeRequest, app *cellv1.App, generation int64,
	healthy string, fail func(msg string) (ctrl.Result, error), set setFunc, end endFunc) (ctrl.Result, error) {
	if len(cr.Spec.Checks) == 0 {
		return end(cellv1.RunSucceeded, healthy)
	}
	now := r.now()
	if cr.Status.CheckedFrom == nil {
		// The checks start on the whole minute after the settle: each of the
		// store's minute marks then stands for a minute of the check alone.
		from := now.Add(checkSettle + time.Minute - time.Nanosecond).Truncate(time.Minute)
		cr.Status.CheckedFrom = ptr(metav1.NewTime(from))
		cr.Status.Checks = make([]cellv1.CheckResult, len(cr.Spec.Checks))
		return set(cellv1.RunRunning, healthy+"; checks start at "+from.UTC().Format(time.RFC3339), from.Sub(now))
	}
	window := time.Duration(0)
	for _, c := range cr.Spec.Checks {
		window = max(window, min(checkSpan(c), verifyWindow))
	}
	// The app stays healthy while it is checked: a short dip waits, and the
	// change ends only on a healthy app. Like the checks' evidence, this
	// holds up to the window's end (the grace is the store's): an app that
	// turns unhealthy later is the app's own case (its health checks ask
	// the ops agent), also when a late reconcile sees it here.
	ready := appReadyAt(app, generation)
	var later *metav1.Time
	if c := apimeta.FindStatusCondition(app.Status.Conditions, condReady); !ready && c != nil && c.Status == metav1.ConditionFalse {
		switch {
		case !c.LastTransitionTime.Time.Before(cr.Status.CheckedFrom.Add(window)):
			later = &c.LastTransitionTime
		case now.Sub(c.LastTransitionTime.Time) > healthDeadline(app, generation):
			return fail("unhealthy again while checked (" + c.Message + ")")
		}
	}
	if now.Before(cr.Status.CheckedFrom.Time) {
		return set(cellv1.RunRunning, cr.Status.Message, cr.Status.CheckedFrom.Sub(now))
	}
	ran, changed := r.pass(ctx, cr, cr.Status.CheckedFrom.Add(verifyWindow))
	var open []string
	for i, c := range cr.Spec.Checks {
		res := cr.Status.Checks[i]
		switch {
		case res.State == checkFailed:
			return fail(fmt.Sprintf("check %s failed: %s", describe(c), res.Message))
		case res.State == "" && checkSpan(c) <= verifyWindow:
			open = append(open, describe(c))
		}
	}
	msg := "checking " + strings.Join(open, ", ")
	if len(open) == 0 {
		msg = "checking until " + cr.Status.CheckedFrom.Add(window).UTC().Format(time.RFC3339)
	}
	// Done once the window and its grace are over and a longer check had a
	// last pass up to the cutoff.
	if len(open) == 0 && !now.Before(cr.Status.CheckedFrom.Add(window+checkGrace)) && (ran || watching(cr) == "") {
		if !ready && later == nil {
			msg = "checks done, waiting for the app to be healthy again"
		} else {
			// The task that proposed the change hears of it instead (E-109).
			for i, res := range cr.Status.Checks {
				if res.State == checkInconclusive && cr.Spec.Task == "" {
					if err := r.diagnoseCheck(ctx, cr, i); err != nil {
						return ctrl.Result{}, err
					}
				}
			}
			msg := healthy
			if s := checksSummary(cr); s != "" {
				msg += "; " + s
			}
			if watched := watching(cr); watched != "" {
				msg += "; watching " + watched
			}
			if later != nil {
				msg += "; unhealthy since " + later.UTC().Format(time.RFC3339) + ", after the checks"
			}
			return end(cellv1.RunSucceeded, msg)
		}
	}
	if changed {
		cr.Status.Message = msg
		return ctrl.Result{RequeueAfter: checkGap}, r.Status().Update(ctx, cr)
	}
	return set(cellv1.RunRunning, msg, checkGap)
}

// checksSummary says how the decided checks went: "checks 2 passed, 1
// inconclusive", or nothing.
func checksSummary(cr *cellv1.ChangeRequest) string {
	count := map[string]int{}
	for _, res := range cr.Status.Checks {
		if res.State != "" {
			count[res.State]++
		}
	}
	var parts []string
	for _, s := range []string{checkPassed, checkInconclusive} {
		if count[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", count[s], strings.ToLower(s)))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "checks " + strings.Join(parts, ", ")
}

// watching names the checks still open.
func watching(cr *cellv1.ChangeRequest) string {
	var open []string
	for i, c := range cr.Spec.Checks {
		if i < len(cr.Status.Checks) && cr.Status.Checks[i].State == "" {
			open = append(open, describe(c))
		}
	}
	return strings.Join(open, ", ")
}

// watch goes on with the checks of a change that succeeded, without the
// app. A check that fails or stays inconclusive opens a diagnose task, or
// is news for the task that follows the change (E-109).
func (r *ChangeReconciler) watch(ctx context.Context, cr *cellv1.ChangeRequest) (ctrl.Result, error) {
	now := r.now()
	end := func(msg string) (ctrl.Result, error) {
		for i := range cr.Status.Checks {
			if cr.Status.Checks[i].State == "" {
				cr.Status.Checks[i] = cellv1.CheckResult{State: checkEnded, Message: msg, At: ptr(metav1.NewTime(now))}
			}
		}
		return ctrl.Result{}, r.Status().Update(ctx, cr)
	}
	// What is measured after a later change of the app, or after the app
	// is gone, is not this change's.
	var app cellv1.App
	if err := r.Get(ctx, client.ObjectKey{Name: cr.Spec.App}, &app); err != nil {
		if apierrors.IsNotFound(err) {
			return end("the app was removed")
		}
		return ctrl.Result{}, err
	}
	if string(app.UID) != cr.Status.AppUID || !app.DeletionTimestamp.IsZero() {
		return end("the app was removed")
	}
	var changes cellv1.ChangeRequestList
	if err := r.List(ctx, &changes); err != nil {
		return ctrl.Result{}, err
	}
	for _, other := range changes.Items {
		if other.Name != cr.Name && other.Spec.App == cr.Spec.App && other.Status.StartedAt != nil &&
			cr.Status.StartedAt != nil && other.Status.StartedAt.After(cr.Status.StartedAt.Time) {
			return end("change " + other.Name + " came after")
		}
	}
	before := append([]cellv1.CheckResult(nil), cr.Status.Checks...)
	if _, changed := r.pass(ctx, cr, time.Time{}); changed {
		// The task comes first: a status written without it would not
		// open it again.
		for i, res := range cr.Status.Checks {
			if !followed(cr) && before[i].State == "" && (res.State == checkFailed || res.State == checkInconclusive) {
				if err := r.diagnoseCheck(ctx, cr, i); err != nil {
					return ctrl.Result{}, err
				}
			}
		}
		if err := r.Status().Update(ctx, cr); err != nil {
			return ctrl.Result{}, err
		}
	}
	next := watchEvery
	for i, c := range cr.Spec.Checks {
		if cr.Status.Checks[i].State == "" {
			next = min(next, max(checkGap, cr.Status.CheckedFrom.Add(checkSpan(c)+checkGrace).Sub(now)))
		}
	}
	if watching(cr) == "" {
		r.passes.Delete(passKey(cr))
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: next}, nil
}
