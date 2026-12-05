package cell

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Series is one answer of the cell's metrics store (E-87).
type Series struct {
	Metric map[string]string `json:"metric"`
	Value  []any             `json:"value"`  // instant query: [unix seconds, "number"]
	Values [][]any           `json:"values"` // range query
}

// QueryMetrics asks the metrics store at base (MetricsURL if empty) in
// PromQL; path is /api/v1/query or /api/v1/query_range.
func QueryMetrics(ctx context.Context, base, path string, params url.Values) ([]Series, error) {
	if base == "" {
		base = MetricsURL
	}
	return queryStore(ctx, "metrics", base, path, params)
}

// queryStore asks a store that answers like the Prometheus query API.
func queryStore(ctx context.Context, store, base, path string, params url.Values) ([]Series, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path+"?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []Series `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("the %s store answered %d: %w", store, res.StatusCode, err)
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("the %s store answered %d: %s", store, res.StatusCode, out.Error)
	}
	return out.Data.Result, nil
}

// Sample reads one [unix seconds, "number"] pair of the store.
func Sample(p []any) (time.Time, float64, bool) {
	if len(p) != 2 {
		return time.Time{}, 0, false
	}
	at, okT := p[0].(float64)
	text, okV := p[1].(string)
	v, err := strconv.ParseFloat(text, 64)
	if !okT || !okV || err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return time.Time{}, 0, false
	}
	return time.UnixMilli(int64(at * 1000)).UTC(), v, true
}

// The probes of every app (E-310): blackbox_exporter asks the public
// address (ProbePublic, what people reach) and the app's service inside the
// cell (ProbeInside, the app itself). The operator writes the targets into
// ProbeTargetsConfigMap (key targets.json); the collector labels each
// result with app and probe. The same ConfigMap holds, in routers.json,
// each app's routes as the ingress's metrics name them.
const (
	ProbeTargetsConfigMap = "cell-metrics-targets"
	ProbePublic           = "public"
	ProbeInside           = "inside"
	IngressRoutersKey     = "routers.json"
)

// ProbeSelector selects the results of one probe of an app.
func ProbeSelector(app, probe string) string {
	return fmt.Sprintf(`{app=%q,probe=%q}`, app, probe)
}

// IngressMatchers select the ingress's figures of the routes named.
func IngressMatchers(routers []string) string {
	quoted := make([]string, len(routers))
	for i, s := range routers {
		quoted[i] = regexp.QuoteMeta(s)
	}
	return fmt.Sprintf(`router=~%q`, strings.Join(quoted, "|"))
}
