package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// The impact of an action (E-311): the key figures of each chart it touched
// over 1 hour, 1 day and 1 week before it started and after it ended, with
// the other actions on the same object in each window. A rule computes it,
// no model.

// impactWindows are the spans compared.
var impactWindows = []struct {
	name string
	d    time.Duration
}{{"1h", time.Hour}, {"1d", 24 * time.Hour}, {"1w", 7 * 24 * time.Hour}}

// keyFigures are the figures an impact compares, of those a chart has.
var keyFigures = []string{"cpu", "memory", "available", "responseTime", "errors"}

// impactQueries bounds the queries one impact asks the store at once: the
// week's are minute subqueries over seven days.
const impactQueries = 6

type impactWindow struct {
	Span   string             `json:"span"`
	Before map[string]float64 `json:"before"`
	// After is empty while the action runs and in its first minute.
	After map[string]float64 `json:"after"`
	// Measured is how much of the window after the action has passed,
	// in seconds; less than the window's while it lasts.
	Measured int            `json:"measured"`
	Others   []store.Action `json:"others"`
}

type impactTarget struct {
	Target  string         `json:"target"`
	Windows []impactWindow `json:"windows"`
}

// actionImpact answers the impact of one action on every chart it touched.
func (s *Server) actionImpact(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	if s.Actions == nil {
		return errorf(http.StatusServiceUnavailable, "the cell has no platform database")
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		return errorf(http.StatusBadRequest, "%q is no action id", r.PathValue("id"))
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	found, err := s.Actions.Actions(ctx, store.ActionFilter{ID: id, Limit: 1})
	if err != nil {
		return errorf(http.StatusServiceUnavailable, "action record: %v", err)
	}
	if len(found) == 0 {
		return errorf(http.StatusNotFound, "no action %d", id)
	}
	a := found[0]
	out := []impactTarget{}
	for _, t := range a.Targets {
		figs, err := s.chartOf(ctx, t)
		if err != nil {
			return err
		}
		if figs == nil {
			continue
		}
		it, err := s.impactOn(ctx, a, t, figs)
		if err != nil {
			return err
		}
		out = append(out, it)
	}
	writeJSON(w, http.StatusOK, map[string]any{"action": a, "targets": out})
	return nil
}

// impactOn compares the key figures of one target around action a.
func (s *Server) impactOn(ctx context.Context, a store.Action, target string, figures func(time.Duration) []figure) (impactTarget, error) {
	now := s.now()
	week := impactWindows[len(impactWindows)-1].d
	last := a.StartedAt
	if a.EndedAt != nil {
		last = *a.EndedAt
	}
	others, err := s.Actions.Actions(ctx, store.ActionFilter{Target: target, Since: a.StartedAt.Add(-week), Until: last.Add(week), Limit: 200})
	if err != nil {
		return impactTarget{}, errorf(http.StatusServiceUnavailable, "action record: %v", err)
	}
	slices.Reverse(others)
	// Before ends where the action started, after starts where it ended:
	// a rollout is the action, not its effect.
	type ask struct {
		window int
		after  bool
		query  figure
		at     time.Time
	}
	var asks []ask
	res := make([]impactWindow, len(impactWindows))
	for i, win := range impactWindows {
		res[i] = impactWindow{Span: win.name, Before: map[string]float64{}, After: map[string]float64{}, Others: []store.Action{}}
		for _, f := range keep(figures(win.d)) {
			asks = append(asks, ask{window: i, query: f, at: a.StartedAt})
		}
		if a.EndedAt != nil {
			measured := min(win.d, now.Sub(*a.EndedAt)).Truncate(time.Second)
			res[i].Measured = int(measured.Seconds())
			if measured >= time.Minute {
				for _, f := range keep(figures(measured)) {
					asks = append(asks, ask{window: i, after: true, query: f, at: a.EndedAt.Add(measured)})
				}
			}
		}
		from, to := a.StartedAt.Add(-win.d), last.Add(win.d)
		for _, o := range others {
			if o.ID != a.ID && !o.StartedAt.Before(from) && o.StartedAt.Before(to) {
				res[i].Others = append(res[i].Others, o)
			}
		}
	}
	values := make([]*float64, len(asks))
	errs := make([]error, len(asks))
	slots := make(chan struct{}, impactQueries)
	var wg sync.WaitGroup
	for i, q := range asks {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			got, err := s.query(ctx, "/api/v1/query", url.Values{"query": {q.query.query}, "time": {strconv.FormatInt(q.at.Unix(), 10)}})
			errs[i] = err
			for _, ser := range got {
				if _, v, ok := cell.Sample(ser.Value); ok {
					values[i] = &v
				}
			}
		})
	}
	wg.Wait()
	// A figure is missing only when the store has no samples of it.
	if err := errors.Join(errs...); err != nil {
		return impactTarget{}, errorf(http.StatusServiceUnavailable, "the metrics store does not answer: %v", err)
	}
	for i, q := range asks {
		if values[i] == nil {
			continue
		}
		m := res[q.window].Before
		if q.after {
			m = res[q.window].After
		}
		m[q.query.name] = *values[i]
	}
	return impactTarget{Target: target, Windows: res}, nil
}

// keep are the key figures of figs.
func keep(figs []figure) []figure {
	return slices.DeleteFunc(figs, func(f figure) bool { return !slices.Contains(keyFigures, f.name) })
}
