package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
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
		// Each probe counts once, so a series that splits (a prober at a
		// new address) does not weigh its few samples like the rest.
		share := func(series string) string {
			return "sum(sum_over_time(" + series + ")) / sum(count_over_time(" + series + "))"
		}
		passed := func(sel string) string {
			return share(fmt.Sprintf("(probe_duration_seconds%s and probe_success%s == 1)[%ds:30s]", sel, sel, secs))
		}
		figs := []figure{
			{name: "available", query: share("probe_success" + public + w)},
			{name: "availableInside", query: share("probe_success" + inside + w)},
			{name: "responseTime", query: passed(public)},
			{name: "responseTimeInside", query: passed(inside)},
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
func (s *Server) nodeHistory(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var n corev1.Node
	if err := s.Kube.Get(r.Context(), client.ObjectKey{Name: r.PathValue("name")}, &n); err != nil {
		if apierrors.IsNotFound(err) {
			return errorf(http.StatusNotFound, "no machine %q", r.PathValue("name"))
		}
		return err
	}
	// max: a machine that changed its address has two series for a while.
	return s.history(w, r, usage("max", "node", fmt.Sprintf(`{node=%q}`, n.Name)))
}

// appUsage is what all containers of one app used over a span, and how
// well people and the cell reached it.
func (s *Server) appUsage(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	app, err := s.app(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	// The app's routes as the ingress names them, which the operator writes
	// with the probe targets.
	var targets corev1.ConfigMap
	if err := s.Kube.Get(r.Context(), client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.ProbeTargetsConfigMap}, &targets); client.IgnoreNotFound(err) != nil {
		return err
	}
	var routers map[string][]string
	if v := targets.Data[cell.IngressRoutersKey]; v != "" {
		if err := json.Unmarshal([]byte(v), &routers); err != nil {
			return fmt.Errorf("%s: %w", cell.ProbeTargetsConfigMap, err)
		}
	}
	cpuMemory, probes := usage("sum", "container", fmt.Sprintf(`{namespace=%q}`, "app-"+app.Name)), reach(app.Name, routers[app.Name])
	return s.history(w, r, func(step time.Duration) []figure { return append(cpuMemory(step), probes(step)...) })
}

// history answers {step, points} of the figures over a span in 120 steps;
// a point holds the figures measured at its time.
func (s *Server) history(w http.ResponseWriter, r *http.Request, figures func(time.Duration) []figure) error {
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
	writeJSON(w, http.StatusOK, map[string]any{"step": int(step.Seconds()), "points": points})
	return nil
}
