package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// The cell's metrics store (E-87): the collector on every machine sends the
// processor and memory of the machine and of its containers, every 15 s.
// The API asks the store in PromQL. A query holds only fixed text and the
// names of objects the API has read itself, never request input.

// query asks the store; path is /api/v1/query or /api/v1/query_range.
func (s *Server) query(ctx context.Context, path string, params url.Values) ([]cell.Series, error) {
	return cell.QueryMetrics(ctx, s.Metrics, path, params)
}

// current asks the queries at once and returns each one's values, keyed by
// key of the series' labels.
func (s *Server) current(ctx context.Context, key func(map[string]string) string, queries ...string) ([]map[string]float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := make([]map[string]float64, len(queries))
	errs := make([]error, len(queries))
	var wg sync.WaitGroup
	for i, q := range queries {
		wg.Go(func() {
			res, err := s.query(ctx, "/api/v1/query", url.Values{"query": {q}})
			out[i], errs[i] = map[string]float64{}, err
			for _, r := range res {
				if _, v, ok := cell.Sample(r.Value); ok {
					out[i][key(r.Metric)] = v
				}
			}
		})
	}
	wg.Wait()
	return out, errors.Join(errs...)
}

// What the machines use now: processor over the last minute, memory as last
// measured.
func (s *Server) nodesNow(ctx context.Context) (cpu, memory map[string]float64, err error) {
	v, err := s.current(ctx, func(m map[string]string) string { return m["node"] },
		`max by (node) (rate(node_cpu_usage_seconds_total[1m]))`,
		`max by (node) (last_over_time(node_memory_working_set_bytes[1m]))`)
	return v[0], v[1], err
}

// What the containers in namespace ns use now, keyed by pod/container.
func (s *Server) containersNow(ctx context.Context, ns string) (cpu, memory map[string]float64, err error) {
	sel := fmt.Sprintf(`{namespace=%q}`, ns)
	v, err := s.current(ctx, func(m map[string]string) string { return m["pod"] + "/" + m["container"] },
		`max by (pod, container) (rate(container_cpu_usage_seconds_total`+sel+`[1m]))`,
		`max by (pod, container) (last_over_time(container_memory_working_set_bytes`+sel+`[1m]))`)
	return v[0], v[1], err
}

// The spans a history covers, each in 120 points.
var spans = map[string]time.Duration{"1h": time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour}

// A figure is one value of a history's points: its name in a point and the
// query that measures it over each step.
type figure struct {
	name, query string
	whole       bool // bytes: a whole number
}

// usage is the processor and memory of the series sel of the metrics
// <prefix>_cpu_usage_seconds_total and <prefix>_memory_working_set_bytes,
// combined by agg. Each point averages its step over what ran at the same
// time: the series are combined each minute first, so a pod and its
// replacement within one step count once, not twice (both count for at
// most a minute).
func usage(agg, prefix, sel string) func(time.Duration) []figure {
	return func(step time.Duration) []figure {
		window := fmt.Sprintf("[%ds:%ds]", int(max(step, time.Minute).Seconds()), int(min(step, time.Minute).Seconds()))
		return []figure{
			{name: "cpu", query: "avg_over_time(" + agg + "(rate(" + prefix + "_cpu_usage_seconds_total" + sel + "[1m]))" + window + ")"},
			{name: "memory", query: "avg_over_time(" + agg + "(" + prefix + "_memory_working_set_bytes" + sel + ")" + window + ")", whole: true},
		}
	}
}

// reach is what the probes and the ingress saw of an app (E-310): the share
// of probes that passed, the response time of those that passed, and the
// requests, server errors and mean duration the ingress counted on the
// app's routes. The ingress makes a counter at its first request of a
// status, so a counter's first sample counts from 0 (increase_pure; rate
// would take it as the start and lose a lone first error), and a step with
// requests but no error counter has 0 errors.
func reach(app string, routers []string) func(time.Duration) []figure {
	return func(step time.Duration) []figure {
		secs := int(max(step, time.Minute).Seconds())
		w := fmt.Sprintf("[%ds]", secs)
		public, inside := cell.ProbeSelector(app, cell.ProbePublic), cell.ProbeSelector(app, cell.ProbeInside)
		figs := []figure{
			{name: "available", query: share("sum", "probe_success"+public+w)},
			{name: "availableInside", query: share("sum", "probe_success"+inside+w)},
			{name: "responseTime", query: passed("sum", public, secs)},
			{name: "responseTimeInside", query: passed("sum", inside, secs)},
		}
		if len(routers) == 0 {
			return figs
		}
		ing := cell.IngressMatchers(routers)
		added := func(metric, sel string) string { return "sum(increase_pure(" + metric + "{" + sel + "}" + w + "))" }
		requests := added("traefik_router_requests_total", ing)
		return append(figs,
			figure{name: "requests", query: fmt.Sprintf("%s / %d", requests, secs)},
			figure{name: "errors", query: fmt.Sprintf("(%s or %s * 0) / %d", added("traefik_router_requests_total", ing+`,code=~"5.."`), requests, secs)},
			figure{name: "requestTime", query: added("traefik_router_request_duration_seconds_sum", ing) + " / " + added("traefik_router_request_duration_seconds_count", ing)},
		)
	}
}

// nodeHistory is what one machine used over a span.
func (s *Server) nodeHistory(w http.ResponseWriter, r *http.Request, c *Caller) error {
	figs, err := s.chartOf(r.Context(), "node/"+r.PathValue("name"))
	if err != nil {
		return err
	}
	if figs == nil {
		return errorf(http.StatusNotFound, "no machine %q", r.PathValue("name"))
	}
	return s.history(w, r, c, "node/"+r.PathValue("name"), figs, nil)
}

// appUsage is what all containers of one app used over a span, and how
// well people and the cell reached it.
func (s *Server) appUsage(w http.ResponseWriter, r *http.Request, c *Caller) error {
	app, err := s.app(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	figs, err := s.chartOf(r.Context(), "app/"+app.Name)
	if err != nil {
		return err
	}
	pods, _, err := s.pods(r)
	if err != nil {
		return err
	}
	return s.history(w, r, c, "app/"+app.Name, figs, reservations(pods))
}

// reservations sums the requests and limits of the containers of the running
// pods, the ones the usage series cover (E-353): memory in bytes, processor
// in cores. A request is the sum of those set; a limit is left out when any
// container has none, as the app then has no overall limit.
func reservations(pods []corev1.Pod) map[string]any {
	type sum struct {
		req, lim  float64
		unlimited bool
	}
	var mem, cpu sum
	n := 0
	for i := range pods {
		if pods[i].Status.Phase != corev1.PodRunning || pods[i].DeletionTimestamp != nil {
			continue
		}
		for _, ct := range pods[i].Spec.Containers {
			n++
			for _, x := range []struct {
				t    *sum
				name corev1.ResourceName
			}{{&mem, corev1.ResourceMemory}, {&cpu, corev1.ResourceCPU}} {
				x.t.req += qty(ct.Resources.Requests, x.name)
				if _, ok := ct.Resources.Limits[x.name]; ok {
					x.t.lim += qty(ct.Resources.Limits, x.name)
				} else {
					x.t.unlimited = true
				}
			}
		}
	}
	out := map[string]any{}
	if n == 0 {
		return out
	}
	if mem.req > 0 {
		out["memoryRequest"] = int64(mem.req)
	}
	if !mem.unlimited && mem.lim > 0 {
		out["memoryLimit"] = int64(mem.lim)
	}
	if cpu.req > 0 {
		out["cpuRequest"] = cpu.req
	}
	if !cpu.unlimited && cpu.lim > 0 {
		out["cpuLimit"] = cpu.lim
	}
	return out
}

// qty is a resource as a plain number: bytes or cores.
func qty(l corev1.ResourceList, name corev1.ResourceName) float64 {
	q := l[name]
	return q.AsApproximateFloat64()
}

// share is the mean of the probes in series, combined by agg. Each probe
// counts once, so a series that splits (a prober at a new address) does
// not weigh its few samples like the rest.
func share(agg, series string) string {
	return agg + "(sum_over_time(" + series + ")) / " + agg + "(count_over_time(" + series + "))"
}

// passed is the mean duration of the probes sel that passed over secs.
func passed(agg, sel string, secs int) string {
	return share(agg, fmt.Sprintf("(probe_duration_seconds%s and probe_success%s == 1)[%ds:30s]", sel, sel, secs))
}

// routers are the routes of each app as the ingress names them, which the
// operator writes with the probe targets (E-310).
func (s *Server) routers(ctx context.Context) (map[string][]string, error) {
	var targets corev1.ConfigMap
	if err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.ProbeTargetsConfigMap}, &targets); client.IgnoreNotFound(err) != nil {
		return nil, err
	}
	var routers map[string][]string
	if v := targets.Data[cell.IngressRoutersKey]; v != "" {
		if err := json.Unmarshal([]byte(v), &routers); err != nil {
			return nil, fmt.Errorf("%s: %w", cell.ProbeTargetsConfigMap, err)
		}
	}
	return routers, nil
}

// chartOf is the figures of the charts of target (app/<name> or
// node/<name>), or nil when it has none: another kind, or an object that is
// not there (E-311). Only the name of an object the API read enters a query.
func (s *Server) chartOf(ctx context.Context, target string) (func(time.Duration) []figure, error) {
	kind, name, _ := strings.Cut(target, "/")
	switch kind {
	case "node":
		var n corev1.Node
		if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &n); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		// max: a machine that changed its address has two series for a while.
		cpuMemory := usage("max", "node", fmt.Sprintf(`{node=%q}`, n.Name))
		on := func(metric string) string { return strings.Replace(metric, "}", fmt.Sprintf(",node=%q}", n.Name), 1) }
		return func(step time.Duration) []figure {
			// The fullest filesystem, read every minute (E-266).
			w := fmt.Sprintf("[%ds]", int(max(step, 2*time.Minute).Seconds()))
			return append(cpuMemory(step),
				figure{name: "disk", query: "max(last_over_time(" + on(cell.FilesystemUsed) + w + "))", whole: true},
				figure{name: "diskSize", query: "max(last_over_time(" + on(cell.FilesystemSize) + w + "))", whole: true})
		}, nil
	case "app":
		var app cellv1.App
		if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &app); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		routers, err := s.routers(ctx)
		if err != nil {
			return nil, err
		}
		cpuMemory, probes := usage("sum", "container", fmt.Sprintf(`{namespace=%q}`, "app-"+app.Name)), reach(app.Name, routers[app.Name])
		return func(step time.Duration) []figure { return append(cpuMemory(step), probes(step)...) }, nil
	}
	return nil, nil
}

// readsActions says whether c may read the action record (E-119): admins
// and auditors. Charts show others no markers.
func readsActions(c *Caller) bool { return c != nil && (c.Role == RoleAdmin || c.Role == RoleAuditor) }

// history answers {step, points} of the figures over a span in 120 steps;
// a point holds the figures measured at its time. For those who read the
// action record it adds the actions on target that started in the span,
// each a marker on the charts (E-311).
func (s *Server) history(w http.ResponseWriter, r *http.Request, c *Caller, target string, figures func(time.Duration) []figure, extra map[string]any) error {
	name := r.URL.Query().Get("range")
	if name == "" {
		name = "24h"
	}
	span, ok := spans[name]
	if !ok {
		return errorf(http.StatusBadRequest, "range must be 1h, 24h or 7d")
	}
	step := span / 120
	// An agent's reading ends when its step was recorded, so an answer
	// that shows the step reads the same span again (E-126).
	end := s.now()
	if at := taskOf(r.Context()).At; !at.IsZero() {
		end = at
	}
	if at := r.URL.Query().Get("end"); at != "" {
		t, err := time.Parse(time.RFC3339, at)
		if err != nil || t.After(s.now()) {
			return errorf(http.StatusBadRequest, "end must be a time (RFC 3339) that is not in the future")
		}
		end = t
	}
	params := func(q string) url.Values {
		return url.Values{"query": {q}, "start": {strconv.FormatInt(end.Add(-span).Unix(), 10)},
			"end": {strconv.FormatInt(end.Unix(), 10)}, "step": {strconv.Itoa(int(step.Seconds()))}}
	}
	figs := figures(step)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	results := make([][]cell.Series, len(figs))
	errs := make([]error, len(figs))
	var wg sync.WaitGroup
	for i, f := range figs {
		wg.Go(func() { results[i], errs[i] = s.query(ctx, "/api/v1/query_range", params(f.query)) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return errorf(http.StatusServiceUnavailable, "the metrics store does not answer: %v", err)
	}
	byTime := map[time.Time]map[string]any{}
	for i, res := range results {
		for _, ser := range res {
			for _, p := range ser.Values {
				at, v, ok := cell.Sample(p)
				if !ok {
					continue
				}
				pt := byTime[at]
				if pt == nil {
					pt = map[string]any{"at": at}
					byTime[at] = pt
				}
				if figs[i].whole {
					pt[figs[i].name] = int64(v)
				} else {
					pt[figs[i].name] = v
				}
			}
		}
	}
	points := make([]map[string]any, 0, len(byTime))
	for _, p := range byTime {
		points = append(points, p)
	}
	slices.SortFunc(points, func(a, b map[string]any) int { return a["at"].(time.Time).Compare(b["at"].(time.Time)) })
	out := map[string]any{"step": int(step.Seconds()), "points": points}
	maps.Copy(out, extra)
	if readsActions(c) && s.Actions != nil {
		marks, err := s.Actions.Actions(ctx, store.ActionFilter{Target: target, Since: end.Add(-span), Until: end, Limit: maxMarks})
		if err != nil {
			return errorf(http.StatusServiceUnavailable, "action record: %v", err)
		}
		slices.Reverse(marks)
		out["actions"] = marks
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// maxMarks is the most actions a chart marks, the newest.
const maxMarks = 200
