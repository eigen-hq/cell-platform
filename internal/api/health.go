package api

import (
	"net/http"
	"slices"
	"time"

	"github.com/eigen-hq/eigen-platform/internal/health"
)

// cellHealth is what the operator last found in the platform and
// Kubernetes layers of the cell (E-212).
// Viewers and an agent working on one app get no detail and no mail mark:
// they name other apps' pods, tasks and the cell's building blocks (E-63).
// The detail never quotes an app's own output. An agent working on one app
// sees no warning of another app (E-260).
func (s *Server) cellHealth(w http.ResponseWriter, r *http.Request, c *Caller) error {
	st, err := health.Load(r.Context(), s.Kube, time.Now())
	if err != nil {
		return err
	}
	if app := taskOf(r.Context()).App; app != "" {
		st.Findings = slices.DeleteFunc(st.Findings, func(f health.Finding) bool { return f.Layer == health.App && f.Component != app })
	}
	if forViewer(c) || taskOf(r.Context()).App != "" {
		for i := range st.Findings {
			st.Findings[i].Detail, st.Findings[i].Warned = "", ""
		}
	}
	writeJSON(w, http.StatusOK, st)
	return nil
}

// publicHealth is the cell's state in one word for an outside uptime check
// (E-212), without any detail: ok, degraded, or down when the operator
// stopped checking.
func (s *Server) publicHealth(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	state, code := "down", http.StatusServiceUnavailable
	st, err := health.Load(r.Context(), s.Kube, time.Now())
	if err != nil {
		s.log().Error("reading the cell's health", "error", err)
	} else if !st.Stale() {
		state, code = st.State, http.StatusOK
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(state + "\n"))
	return nil
}
