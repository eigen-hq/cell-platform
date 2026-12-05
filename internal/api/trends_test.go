package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/eigen-hq/eigen-platform/internal/store"
)

// Trends compare each key figure of the span with the span before it, by
// rule: a shift is listed worse first, with the actions on its target in
// the span for those who read the action record (E-315).
func TestTrends(t *testing.T) {
	personal := installed("standup", "oidc")
	personal.Spec.Owner = "lea"
	h := newHarness(t, node("z-server", true, true, "203.0.113.1"), installed("notes", "oidc"), personal)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	h.server.Now = func() time.Time { return now }
	ctx := context.Background()
	if err := h.kube.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "cell-system", Name: "cell-metrics-targets"},
		Data: map[string]string{"routers.json": `{"notes":["r-notes"]}`}}); err != nil {
		t.Fatal(err)
	}
	week := 7 * 24 * time.Hour
	// Each answer: the series' labels and its value before and now.
	type answer struct {
		labels       string
		before, then string
	}
	answers := []struct {
		has string
		a   []answer
	}{
		{"probe_duration_seconds", []answer{{`"app":"notes"`, "0.2", "0.21"}}},
		{"probe_success", []answer{{`"app":"notes"`, "1", "0.97"}}},
		{`code=~"5.."`, []answer{{`"router":"r-notes"`, "", "6048"}}},
		{"traefik_router_requests_total", []answer{{`"router":"r-notes"`, "1000", "1000"}, {`"router":"r-other"`, "5", "500"}}},
		{"container_memory_working_set_bytes", []answer{{`"namespace":"app-notes"`, "104857600", "314572800"}, {`"namespace":"app-standup"`, "1", "999999999"}}},
		{"container_cpu_usage_seconds_total", []answer{{`"namespace":"app-notes"`, "0.1", "0.1"}}},
		{"node_cpu_usage_seconds_total", []answer{{`"node":"z-server"`, "0.5", "0.2"}}},
		{"node_memory_working_set_bytes", []answer{{`"node":"z-server"`, "1073741824", "1073741824"}}},
	}
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked.Add(1)
		at, _ := strconv.ParseInt(q.Get("time"), 10, 64)
		var out []string
		for _, set := range answers {
			if !strings.Contains(q.Get("query"), set.has) {
				continue
			}
			for _, a := range set.a {
				v := a.then
				if at == now.Add(-week).Unix() {
					v = a.before
				}
				if v != "" {
					out = append(out, fmt.Sprintf(`{"metric":{%s},"value":[%d,"%s"]}`, a.labels, at, v))
				}
			}
			break
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"result":[%s]}}`, strings.Join(out, ","))
	}))
	t.Cleanup(srv.Close)
	h.server.Metrics = srv.URL
	mem := &store.Memory{}
	h.server.Actions = mem
	for _, a := range []store.Action{
		{Key: "u", ActorKind: store.ByOperator, Actor: "cell-operator", Action: "update", Targets: []string{"app/notes"}, Outcome: store.Succeeded, StartedAt: now.Add(-2 * 24 * time.Hour)},
		{Key: "old", ActorKind: store.ByOperator, Actor: "cell-operator", Action: "restart", Targets: []string{"app/notes"}, Outcome: store.Succeeded, StartedAt: now.Add(-9 * 24 * time.Hour)},
	} {
		if _, err := mem.RecordAction(ctx, a); err != nil {
			t.Fatal(err)
		}
	}

	code, body := h.do("GET", "/v0/trends", "admin", nil)
	if code != 200 || field(body, "range") != "7d" {
		t.Fatalf("trends: %d %v", code, body)
	}
	if n := asked.Load(); n != 16 {
		t.Errorf("%d queries, want 16: one per figure and span", n)
	}
	shifts, _ := field(body, "shifts").([]any)
	var got []string
	for _, s := range shifts {
		got = append(got, fmt.Sprintf("%s %s %v", field(s, "target"), field(s, "figure"), field(s, "worse")))
	}
	want := []string{"app/notes available true", "app/notes errors true", "app/notes memory true", "node/z-server cpu false"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("shifts: %v", got)
	}
	if v := field(shifts[1], "now"); v != 0.01 || field(shifts[1], "before") != 0.0 {
		t.Errorf("errors per second: %v", shifts[1])
	}
	if a, _ := field(shifts[0], "actions").([]any); len(a) != 1 || field(a[0], "action") != "update" {
		t.Errorf("actions in the span: %v", a)
	}
	// Viewers read the machines' figures, not the apps' (appUsage), and
	// not the action record.
	code, body = h.do("GET", "/v0/trends", "viewer", nil)
	if list, _ := field(body, "shifts").([]any); code != 200 || len(list) != 1 || field(list[0], "target") != "node/z-server" || field(list[0], "actions") != nil {
		t.Errorf("viewer: %d %v", code, body)
	}
	if code, _ := h.do("GET", "/v0/trends?range=1y", "admin", nil); code != 400 {
		t.Errorf("unknown range: %d", code)
	}
}
