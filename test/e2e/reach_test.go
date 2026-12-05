//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// An app's reach comes from the probes (E-310); a decider edits the checks
// of a change when they approve it (E-313), and the response-time check
// reads the public probes (E-312); the change is an action on the app's
// charts whose impact the API computes (E-311).
func TestReachChecksAndImpact(t *testing.T) {
	tc := newTestCell(t)
	admin := tc.adminAPI(t)
	admin.removed(t, "probed")
	t.Cleanup(func() { admin.removed(t, "probed") })
	install := admin.propose(t, admin, http.MethodPost, "/v0/apps", refApp(t, "whoami", map[string]any{"name": "probed", "subdomain": "probed"}))
	admin.waitChange(t, install, 10*time.Minute, "Succeeded")

	// The operator writes the targets every 30 s, the collector reads them
	// within a minute and asks every 30 s.
	waitFor(t, 5*time.Minute, func() error {
		u := admin.do(t, http.MethodGet, "/v0/apps/probed/usage?range=1h", nil, http.StatusOK)
		points, _ := field(u, "points").([]any)
		for _, p := range points {
			if field(p, "available") == 1.0 && field(p, "availableInside") == 1.0 {
				if rt, _ := field(p, "responseTime").(float64); rt > 0 {
					return nil
				}
			}
		}
		return fmt.Errorf("no point with both probes passed yet: %d points", len(points))
	})

	restart := field(admin.do(t, http.MethodPost, "/v0/apps/probed/restart", map[string]any{
		"reason": "e2e", "checks": []any{map[string]any{"kind": "noRestarts", "for": 60}},
	}, http.StatusAccepted), "name").(string)
	cr := admin.waitChange(t, restart, 5*time.Minute, "WaitingForApproval")
	rev, _ := field(cr, "revision").(string)
	admin.do(t, http.MethodPost, "/v0/changes/"+restart+"/approve", map[string]any{
		"revision": rev, "checks": []any{map[string]any{"kind": "responseTimeBelow", "max": 5000, "for": 120}},
	}, http.StatusOK)
	cr = admin.waitChange(t, restart, 15*time.Minute, "Succeeded")
	k := field(cr, "checks").([]any)
	if len(k) != 1 || field(k[0], "kind") != "responseTimeBelow" || field(k[0], "state") != "Passed" {
		t.Fatalf("edited check: %v", cr)
	}
	t.Logf("response time check: peak %v ms, before %v ms", field(k[0], "observed"), field(k[0], "before"))

	var id string
	waitFor(t, 2*time.Minute, func() error {
		u := admin.do(t, http.MethodGet, "/v0/apps/probed/usage?range=1h", nil, http.StatusOK)
		marks, _ := field(u, "actions").([]any)
		for _, m := range marks {
			if field(m, "action") == "restart" {
				id = fmt.Sprint(field(m, "id"))
				return nil
			}
		}
		return fmt.Errorf("no restart among %d markers", len(marks))
	})
	// The after starts once a minute has passed since the action ended.
	var hour any
	waitFor(t, 3*time.Minute, func() error {
		impact := admin.do(t, http.MethodGet, "/v0/actions/"+id+"/impact", nil, http.StatusOK)
		targets, _ := field(impact, "targets").([]any)
		if len(targets) != 1 || field(targets[0], "target") != "app/probed" {
			return fmt.Errorf("impact: %v", impact)
		}
		hour = field(targets[0], "windows").([]any)[0]
		return check(field(hour, "before", "cpu") != nil && field(hour, "after", "available") != nil, "hour around the restart: %v", hour)
	})
	t.Logf("impact, hour: %v", hour)
}
