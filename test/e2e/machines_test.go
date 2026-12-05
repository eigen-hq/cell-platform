//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Machines through the API, on a cell of two machines or more (E-350 to
// E-357): an admin gives each machine a site and the cell labels and tags
// it; the cell refuses to remove its server and plans the removal of a
// joined machine; it says whether it has room. With E2E_MOVE_APP set, that
// app moves to the site of a machine that does not hold its data, with its
// data, and is let go again. Every machine gets its site back at the end.
func TestMachines(t *testing.T) {
	tc := newTestCell(t)
	admin := tc.adminAPI(t)
	nodes, _ := admin.do(t, http.MethodGet, "/v0/nodes", nil, http.StatusOK).([]any)
	if len(nodes) < 2 {
		t.Skip("needs a cell of two machines or more")
	}
	var server, joined string
	sites := map[string]string{}
	for i, n := range nodes {
		name := field(n, "name").(string)
		site, _ := field(n, "site").(string)
		trusted, _ := field(n, "trusted").(bool)
		t.Cleanup(func() {
			admin.do(t, http.MethodPatch, "/v0/nodes/"+name, map[string]any{"site": site, "trusted": trusted}, http.StatusOK)
		})
		want := fmt.Sprintf("e2e-site-%d", i)
		switch {
		case field(n, "role") == "server":
			server = name
		case joined == "":
			joined = name
		}
		sites[name] = want
		got := admin.do(t, http.MethodPatch, "/v0/nodes/"+name, map[string]any{"site": want}, http.StatusOK)
		if field(got, "site") != want {
			t.Fatalf("%s: site %v after the change, want %s", name, field(got, "site"), want)
		}
		waitFor(t, 3*time.Minute, func() error {
			labels := kubectl(t, "get", "node", name, "-o",
				`jsonpath={.metadata.labels.node-restriction\.kubernetes\.io/cell-site} {.metadata.labels.topology\.kubernetes\.io/zone}`)
			if labels != want+" "+want {
				return fmt.Errorf("%s: site and zone labels %q, want %s", name, labels, want)
			}
			if tc.cfg.Storage == "longhorn" {
				if tags := kubectl(t, "-n", "longhorn-system", "get", "nodes.longhorn.io", name, "-o", "jsonpath={.spec.tags}"); !strings.Contains(tags, `"`+want+`"`) {
					return fmt.Errorf("%s: Longhorn tags %s, want %s", name, tags, want)
				}
			}
			return nil
		})
	}

	room := admin.do(t, http.MethodGet, "/v0/capacity", nil, http.StatusOK)
	if s, _ := field(room, "summary").(string); s == "" {
		t.Errorf("capacity without a summary: %v", room)
	}
	if size, _ := field(room, "memory", "size").(float64); size <= 0 {
		t.Errorf("capacity without memory: %v", room)
	}
	t.Logf("room: %s", field(room, "summary"))

	if plan := admin.do(t, http.MethodGet, "/v0/nodes/"+server+"/removal", nil, http.StatusOK); field(plan, "refusal") == nil {
		t.Errorf("the plan to remove the server %s does not refuse: %v", server, plan)
	}
	plan := admin.do(t, http.MethodGet, "/v0/nodes/"+joined+"/removal", nil, http.StatusOK)
	t.Logf("removing %s: refusal %v; apps %v; %v bytes in %v minutes; risks %v", joined,
		field(plan, "refusal"), field(plan, "apps"), field(plan, "data"), field(plan, "minutes"), field(plan, "risks"))

	app := os.Getenv("E2E_MOVE_APP")
	if app == "" {
		return
	}
	place := func(site any, reason string) {
		change := admin.propose(t, admin, http.MethodPatch, "/v0/apps/"+app,
			map[string]any{"patch": map[string]any{"placement": map[string]any{"site": site, "sensitive": nil}}, "reason": reason})
		admin.waitChange(t, change, 20*time.Minute, "Succeeded")
	}
	held, _ := field(admin.do(t, http.MethodGet, "/v0/apps/"+app, nil, http.StatusOK), "data", "machines").([]any)
	to := joined
	for name := range sites {
		if !slices.Contains(held, any(name)) {
			to = name
		}
	}
	t.Cleanup(func() { place(nil, "e2e: any site again") })
	place(sites[to], "e2e: stays in "+sites[to])
	waitFor(t, 20*time.Minute, func() error {
		for _, line := range strings.Split(kubectl(t, "-n", "app-"+app, "get", "pods", "-o",
			`jsonpath={range .items[*]}{.metadata.name} {.spec.nodeName} {.status.phase}{"\n"}{end}`), "\n") {
			if f := strings.Fields(line); len(f) == 3 && f[2] == "Running" && f[1] != to {
				return fmt.Errorf("%s still runs on %s", f[0], f[1])
			}
		}
		a := admin.do(t, http.MethodGet, "/v0/apps/"+app, nil, http.StatusOK)
		if n, _ := field(a, "data", "volumes").(float64); n > 0 {
			on, _ := field(a, "data", "machines").([]any)
			if !slices.Equal(on, []any{to}) {
				return fmt.Errorf("%s keeps its data on %v, want only %s", app, on, to)
			}
		}
		return nil
	})
	t.Logf("%s moved from %v and runs and keeps its data on %s only", app, held, to)
}
