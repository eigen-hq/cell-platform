package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// Trends (E-315): what shifted in the cell over a span against the span
// before it, per app and machine, with the actions on each in the span. A
// rule decides what counts as a shift, no model, and says no cause: a
// figure that moved next to an action need not have moved because of it.

// trendSpans are the spans compared; the store keeps 30 days, so a span
// and the one before it fit.
var trendSpans = map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour}

// trendRule is when a figure shifted: it moved by at least least and, for a
// figure measured against its size, by at least a quarter of where it was.
type trendRule struct {
	least    float64
	relative bool
	// higherIsWorse: more processor, memory, time or errors is worse; more
	// reach is better.
	higherIsWorse bool
}

var trendRules = map[string]trendRule{
	"available":    {least: 0.01, higherIsWorse: false},                      // one point
	"responseTime": {least: 0.05, relative: true, higherIsWorse: true},       // 50 ms
	"errors":       {least: 1.0 / 3600, relative: true, higherIsWorse: true}, // one an hour
	"memory":       {least: 64 << 20, relative: true, higherIsWorse: true},   // 64 MiB
	"cpu":          {least: 0.05, relative: true, higherIsWorse: true},       // 50 millicores
}

// trendOrder ranks figures among shifts of the same direction: what people
// notice first.
var trendOrder = []string{"available", "responseTime", "errors", "memory", "cpu"}

type trendShift struct {
	Target string  `json:"target"`
	Figure string  `json:"figure"`
	Before float64 `json:"before"`
	Now    float64 `json:"now"`
	Worse  bool    `json:"worse"`
	// Actions on the target that started in the span, oldest first, for
	// those who read the action record (E-119).
	Actions []store.Action `json:"actions,omitempty"`
}

// trends answers the shifts of the span ?range (24h or 7d, 7d by default).
func (s *Server) trends(w http.ResponseWriter, r *http.Request, c *Caller) error {
	name := r.URL.Query().Get("range")
	if name == "" {
		name = "7d"
	}
	span, ok := trendSpans[name]
	if !ok {
		return errorf(http.StatusBadRequest, "range is 24h or 7d, not %q", name)
	}
	only := ""
	if err := agentApp(r.Context(), c, &only); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var apps cellv1.AppList
	if err := s.Kube.List(ctx, &apps); err != nil {
		return err
	}
	var nodes corev1.NodeList
	if only == "" {
		if err := s.Kube.List(ctx, &nodes); err != nil {
			return err
		}
	}
	routers, err := s.routers(ctx)
	if err != nil {
		return err
	}
	// The targets compared: the cell's apps, not a person's own (E-189),
	// for those who read an app's usage (agents and admins, as appUsage),
	// and its machines, which viewers read too (nodeHistory).
	targets := map[string]bool{}
	readsApps := rank[c.Role] >= rank[RoleAgent]
	for _, a := range apps.Items {
		if readsApps && a.Spec.Owner == "" && (only == "" || a.Name == only) {
			targets["app/"+a.Name] = true
		}
	}
	for _, n := range nodes.Items {
		targets["node/"+n.Name] = true
	}
	router := map[string]string{}
	for app, rs := range routers {
		for _, rt := range rs {
			router[rt] = app
		}
	}

	now := s.now()
	values, err := s.trendFigures(ctx, span, now, targets, router)
	if err != nil {
		return errorf(http.StatusServiceUnavailable, "the metrics store does not answer: %v", err)
	}
	shifts := []trendShift{}
	for target, figs := range values {
		for fig, v := range figs {
			rule := trendRules[fig]
			if v[0] == nil || v[1] == nil {
				continue
			}
			before, after := *v[0], *v[1]
			d := after - before
			if math.Abs(d) < rule.least || (rule.relative && before > 0 && math.Abs(d) < before/4) {
				continue
			}
			shifts = append(shifts, trendShift{Target: target, Figure: fig, Before: before, Now: after, Worse: (d > 0) == rule.higherIsWorse})
		}
	}
	slices.SortFunc(shifts, func(a, b trendShift) int {
		if a.Worse != b.Worse {
			if a.Worse {
				return -1
			}
			return 1
		}
		if o := slices.Index(trendOrder, a.Figure) - slices.Index(trendOrder, b.Figure); o != 0 {
			return o
		}
		return strings.Compare(a.Target, b.Target)
	})
	if readsActions(c) && s.Actions != nil && len(shifts) > 0 {
		list, err := s.Actions.Actions(ctx, store.ActionFilter{Since: now.Add(-span), Until: now, Limit: 500})
		if err != nil {
			return errorf(http.StatusServiceUnavailable, "action record: %v", err)
		}
		slices.Reverse(list)
		for i := range shifts {
			for _, a := range list {
				if slices.Contains(a.Targets, shifts[i].Target) {
					shifts[i].Actions = append(shifts[i].Actions, a)
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"range": name, "from": now.Add(-span), "to": now, "shifts": shifts})
	return nil
}

// trendFigures measures each key figure of every target over the span
// before now and the span before that: [before, now] per target and
// figure, nil where the store has nothing. One query per figure covers all
// targets, grouped by app or machine, so the cost does not grow with them.
func (s *Server) trendFigures(ctx context.Context, span time.Duration, now time.Time, targets map[string]bool, router map[string]string) (map[string]map[string][2]*float64, error) {
	secs := int(span.Seconds())
	w := fmt.Sprintf("[%ds]", secs)
	apps := usage("sum by (namespace)", "container", `{namespace=~"app-.+"}`)(span)
	machines := usage("max by (node)", "node", "")(span)
	public := fmt.Sprintf(`{probe=%q}`, cell.ProbePublic)
	added := func(sel string) string {
		return "sum by (router) (increase_pure(traefik_router_requests_total" + sel + w + "))"
	}
	type ask struct {
		figure, query string
		// key names the target of a series (a route for requests and errors).
		key func(map[string]string) string
	}
	ns := func(m map[string]string) string { return "app/" + strings.TrimPrefix(m["namespace"], "app-") }
	node := func(m map[string]string) string { return "node/" + m["node"] }
	app := func(m map[string]string) string { return "app/" + m["app"] }
	byRouter := func(m map[string]string) string { return m["router"] }
	asks := []ask{
		{"cpu", apps[0].query, ns}, {"memory", apps[1].query, ns},
		{"cpu", machines[0].query, node}, {"memory", machines[1].query, node},
		{"available", share("sum by (app)", "probe_success"+public+w), app},
		{"responseTime", passed("sum by (app)", public, secs), app},
		{"requests", added(""), byRouter},
		{"errors", added(`{code=~"5.."}`), byRouter},
	}
	type result struct {
		at   int // 0 before, 1 now
		ask  ask
		vals map[string]float64
	}
	results := make([]result, 0, 2*len(asks))
	for at := range 2 {
		for _, a := range asks {
			results = append(results, result{at: at, ask: a, vals: map[string]float64{}})
		}
	}
	errs := make([]error, len(results))
	slots := make(chan struct{}, impactQueries)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			t := now.Add(-span * time.Duration(1-results[i].at))
			got, err := s.query(ctx, "/api/v1/query", url.Values{"query": {results[i].ask.query}, "time": {strconv.FormatInt(t.Unix(), 10)}})
			errs[i] = err
			for _, ser := range got {
				if _, v, ok := cell.Sample(ser.Value); ok {
					results[i].vals[results[i].ask.key(ser.Metric)] = v
				}
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	out := map[string]map[string][2]*float64{}
	set := func(target, fig string, at int, v float64) {
		if out[target] == nil {
			out[target] = map[string][2]*float64{}
		}
		pair := out[target][fig]
		pair[at] = &v
		out[target][fig] = pair
	}
	// Requests and errors come per route: summed per app, errors per
	// second where the app had requests (no 5xx counter is none).
	requests, errors5 := [2]map[string]float64{{}, {}}, [2]map[string]float64{{}, {}}
	for _, res := range results {
		switch res.ask.figure {
		case "requests", "errors":
			sums := requests
			if res.ask.figure == "errors" {
				sums = errors5
			}
			for rt, v := range res.vals {
				if a, ok := router[rt]; ok {
					sums[res.at]["app/"+a] += v
				}
			}
		default:
			for target, v := range res.vals {
				if targets[target] {
					set(target, res.ask.figure, res.at, v)
				}
			}
		}
	}
	for at := range 2 {
		for target, n := range requests[at] {
			if targets[target] && n > 0 {
				set(target, "errors", at, errors5[at][target]/float64(secs))
			}
		}
	}
	return out, nil
}
