package main

import (
	"testing"
	"time"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/health"
)

// The login check asks the Keycloak realm, which the identity's ingress
// serves; the old authentik path is gone.
func TestLoginURL(t *testing.T) {
	want := "https://auth.cell.test/realms/cell/.well-known/openid-configuration"
	if got := loginURL(cell.Config{Domain: "cell.test"}); got != want {
		t.Errorf("loginURL = %q, want %q", got, want)
	}
}

// A failure within its grace (a machine with brief disk pressure) fails
// no status; one the operator confirmed does, unless the operator stopped.
func TestByOperator(t *testing.T) {
	report := func() []health.Result {
		return []health.Result{{ID: "machine/m1", Severity: health.Fail, Grace: time.Minute}, {ID: "runtime/m1", Severity: health.Fail}}
	}
	rs := byOperator(report(), health.Status{})
	if rs[0].Severity != health.Warn || rs[1].Severity != health.Fail {
		t.Errorf("unconfirmed: %+v", rs)
	}
	st := health.Status{Findings: []health.Finding{{Result: health.Result{ID: "machine/m1"}, Confirmed: true}}}
	if rs := byOperator(report(), st); rs[0].Severity != health.Fail {
		t.Errorf("confirmed: %+v", rs)
	}
	st.Findings = append(st.Findings, health.Finding{Result: health.Result{ID: health.StaleID}, Confirmed: true})
	if rs := byOperator(report(), st); rs[0].Severity != health.Warn {
		t.Errorf("confirmed by a stopped operator: %+v", rs)
	}
}
