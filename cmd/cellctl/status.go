package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"text/tabwriter"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/health"
	"github.com/eigen-hq/eigen-platform/internal/keycloak"
)

// status checks the cell and returns the exit code: the checks the
// operator runs (E-212), the login through the public address, and when
// the operator last checked.
func status(ctx context.Context, c client.Client, w io.Writer) int {
	cfg, err := cell.LoadConfig(ctx, c)
	if err != nil {
		_, _ = fmt.Fprintln(w, "cell not bootstrapped:", err)
		return 1
	}
	now := time.Now()
	results := append(health.Run(ctx, c, cfg, now, nil), checkLogin(ctx, c, cfg))
	st, err := health.Load(ctx, c, now)
	if err != nil {
		results = append(results, health.Result{ID: health.StaleID, Severity: health.Fail, Detail: err.Error()})
	}
	for _, f := range st.Findings {
		if f.ID == health.StaleID {
			results = append(results, f.Result)
		}
	}
	results = byOperator(results, st)

	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	// Writes to the tabwriter are buffered; their errors surface in Flush.
	_, _ = fmt.Fprintf(tw, "CELL\t%s\t(tls %s, storage %s)\n", cfg.Domain, cfg.TLS, cfg.Storage)
	code := 0
	for _, r := range results {
		state := string(r.Severity)
		if r.Severity == health.Fail {
			state, code = "FAIL", 1
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", r.ID, state, r.Detail)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, "write status:", err)
		return 1
	}
	return code
}

// byOperator shows a failure that has a grace as a warning until the
// operator confirmed it: one look cannot tell a failure that lasts from a
// rollout or a reboot that ends in a minute, the operator's minute by
// minute look can. A stopped operator fails the status on its own.
func byOperator(results []health.Result, st health.Status) []health.Result {
	confirmed, open := map[string]bool{}, map[string]bool{}
	for _, f := range st.Findings {
		confirmed[f.ID] = f.Confirmed && !st.Stale()
		open[f.ID] = true
	}
	// A warning between its clear and its raise level is one only while
	// the operator has it open (E-260).
	results = slices.DeleteFunc(results, func(r health.Result) bool { return r.Hold && !open[r.ID] })
	for i, r := range results {
		if r.Severity == health.Fail && r.Grace > 0 && !confirmed[r.ID] {
			results[i].Severity = health.Warn
			results[i].Detail += " (the operator waits whether it lasts)"
		}
	}
	return results
}

// loginURL is the identity's discovery document: the realm answers it
// without a login.
func loginURL(cfg cell.Config) string {
	return keycloak.Issuer("https://"+cfg.Host("auth")) + "/.well-known/openid-configuration"
}

func checkLogin(ctx context.Context, c client.Reader, cfg cell.Config) health.Result {
	r := health.Result{ID: "login", Layer: health.Platform, Component: "identity", Severity: health.Fail}
	ca, err := cell.LoadCA(ctx, c, cfg)
	if err != nil {
		r.Detail = err.Error()
		return r
	}
	hc, err := cell.HTTPClient(cfg.Domain, ca)
	if err != nil {
		r.Detail = err.Error()
		return r
	}
	url := loginURL(cfg)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		r.Detail = err.Error()
		return r
	}
	resp, err := hc.Do(req)
	if err != nil {
		r.Detail = err.Error()
		return r
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		r.Detail = fmt.Sprintf("%s: HTTP %d", url, resp.StatusCode)
		return r
	}
	r.Severity, r.Detail = health.OK, "https://"+cfg.Host("auth")
	return r
}
