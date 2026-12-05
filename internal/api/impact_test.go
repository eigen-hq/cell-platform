package api

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/eigen-hq/eigen-platform/internal/store"
)

// Every action on an app or machine is a marker on its charts for those who
// read the action record, and its impact compares the key figures before it
// started and after it ended, with the other actions around it (E-311).
func TestActionMarkersAndImpact(t *testing.T) {
	h := newHarness(t, node("z-server", true, true, "203.0.113.1"), installed("notes", "oidc"))
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	h.server.Now = func() time.Time { return now }
	mem := &store.Memory{}
	h.server.Actions = mem
	ctx := context.Background()
	at := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	record := func(a store.Action) string {
		t.Helper()
		if _, err := mem.RecordAction(ctx, a); err != nil {
			t.Fatal(err)
		}
		list, _ := mem.Actions(ctx, store.ActionFilter{Limit: 1000})
		for _, got := range list {
			if got.Key == a.Key {
				return strconv.FormatInt(got.ID, 10)
			}
		}
		t.Fatalf("not recorded: %v", a)
		return ""
	}
	update := record(store.Action{Key: "u", ActorKind: store.ByOperator, Actor: "cell-operator", Action: "update", Targets: []string{"app/notes", "change/c1"},
		Outcome: store.Succeeded, StartedAt: *at(-2 * time.Hour), EndedAt: at(-110 * time.Minute)})
	record(store.Action{Key: "r", ActorKind: store.ByPerson, Actor: "admin-user", Action: "restartApp", Targets: []string{"app/notes"},
		Outcome: store.Succeeded, StartedAt: *at(-90 * time.Minute), EndedAt: at(-90 * time.Minute)})
	record(store.Action{Key: "a", ActorKind: store.ByPerson, Actor: "admin-user", Action: "createUser", Targets: []string{"user/alice"},
		Outcome: store.Succeeded, StartedAt: *at(-time.Hour), EndedAt: at(-time.Hour)})
	join := record(store.Action{Key: "j", ActorKind: store.ByMachine, Actor: "z-server", Action: "join", Targets: []string{"node/z-server"},
		Outcome: store.Succeeded, StartedAt: *at(-3 * time.Hour), EndedAt: at(-3 * time.Hour)})
	running := record(store.Action{Key: "run", ActorKind: store.ByOperator, Actor: "cell-operator", Action: "restart", Targets: []string{"app/notes"},
		StartedAt: *at(-time.Minute)})

	sample := func(v string) string {
		return `[{"metric":{},"value":[1796000000,"` + v + `"],"values":[[1796000000,"` + v + `"]]}]`
	}
	store, u := newFakeStore(t, map[string]string{
		"_cpu_usage_seconds_total": sample("0.5"), "_memory_working_set_bytes": sample("1048576"), "probe_": sample("1"),
	})
	h.server.Metrics = u

	// Markers: admins and auditors read the action record, agents and
	// viewers do not.
	marks := func(path, token string) []any {
		t.Helper()
		code, body := h.do("GET", path, token, nil)
		if code != 200 {
			t.Fatalf("%s as %s: %d %v", path, token, code, body)
		}
		list, _ := field(body, "actions").([]any)
		return list
	}
	if got := marks("/v0/apps/notes/usage?range=24h", "admin"); len(got) != 3 || field(got[0], "action") != "update" || field(got[2], "action") != "restart" {
		t.Errorf("app markers: %v", got)
	}
	if got := marks("/v0/apps/notes/usage", "agent"); got != nil {
		t.Errorf("an agent reads markers: %v", got)
	}
	if got := marks("/v0/nodes/z-server/usage", "viewer"); got != nil {
		t.Errorf("a viewer reads markers: %v", got)
	}
	if got := marks("/v0/nodes/z-server/usage", "auditor"); len(got) != 1 || field(got[0], "id") != join {
		t.Errorf("node markers: %v", got)
	}
	// A span that ended before an action leaves it out.
	if got := marks("/v0/apps/notes/usage?range=1h&end=2026-12-05T10:30:00Z", "admin"); len(got) != 1 || field(got[0], "id") != update {
		t.Errorf("markers of a past span: %v", got)
	}

	store.asks = nil
	code, body := h.do("GET", "/v0/actions/"+update+"/impact", "admin", nil)
	if code != 200 {
		t.Fatalf("impact: %d %v", code, body)
	}
	targets, _ := field(body, "targets").([]any)
	if len(targets) != 1 || field(targets[0], "target") != "app/notes" {
		t.Fatalf("targets: %v", targets)
	}
	windows, _ := field(targets[0], "windows").([]any)
	if len(windows) != 3 {
		t.Fatalf("windows: %v", windows)
	}
	hour, week := windows[0], windows[2]
	if field(hour, "before", "cpu") != 0.5 || field(hour, "after", "memory") != 1048576.0 || field(hour, "after", "available") != 1.0 || field(hour, "measured") != 3600.0 {
		t.Errorf("hour: %v", hour)
	}
	// The week after is not over: it is measured as far as it went.
	if field(week, "measured") != 6600.0 || field(week, "after", "cpu") != 0.5 {
		t.Errorf("week: %v", week)
	}
	// The restart 20 minutes later is in every window; the running restart
	// only from the day on, the person and the machine in none.
	others := func(w any) []string {
		var out []string
		list, _ := field(w, "others").([]any)
		for _, o := range list {
			out = append(out, field(o, "action").(string))
		}
		return out
	}
	if got := others(hour); len(got) != 1 || got[0] != "restartApp" {
		t.Errorf("others in the hour: %v", got)
	}
	if got := others(week); len(got) != 2 || got[1] != "restart" {
		t.Errorf("others in the week: %v", got)
	}
	// Before at the start, after at the end plus the window measured.
	befores, afters := 0, 0
	for _, q := range store.asks {
		switch q.Get("time") {
		case strconv.FormatInt(now.Add(-2*time.Hour).Unix(), 10):
			befores++
		case strconv.FormatInt(now.Add(-50*time.Minute).Unix(), 10), strconv.FormatInt(now.Unix(), 10):
			afters++
		default:
			t.Errorf("asked at %s: %s", q.Get("time"), q.Get("query"))
		}
	}
	if befores != 12 || afters != 12 {
		t.Errorf("%d queries before, %d after", befores, afters)
	}
	// A running action has no after yet.
	_, body = h.do("GET", "/v0/actions/"+running+"/impact", "admin", nil)
	if w := field(body, "targets").([]any)[0]; field(field(w, "windows").([]any)[0], "measured") != 0.0 {
		t.Errorf("running: %v", w)
	}
	for path, want := range map[string]int{"/v0/actions/x/impact": 400, "/v0/actions/999/impact": 404} {
		if code, _ := h.do("GET", path, "admin", nil); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
	if code, _ := h.do("GET", "/v0/actions/"+update+"/impact", "auditor", nil); code != 403 {
		t.Errorf("auditor reads an impact: %d", code)
	}
}
