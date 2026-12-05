package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/health"
)

func healthMap(t *testing.T, checked time.Time) *corev1.ConfigMap {
	raw, err := json.Marshal(health.Status{State: health.StateDegraded, Checked: checked, Findings: []health.Finding{{
		Result: health.Result{ID: "runtime/slider-1", Layer: health.Machine, Component: "slider-1", Severity: health.Fail, Detail: "probe errored: hunter2"},
		Since:  checked.Add(-time.Hour), Confirmed: true},
		{Result: health.Result{ID: "oom/app-notes", Layer: health.App, Component: "notes", Severity: health.Warn}, Since: checked, Warned: "with the diagnose task notes-diagnose-1"},
		{Result: health.Result{ID: "oom/app-other", Layer: health.App, Component: "other", Severity: health.Warn}, Since: checked}}})
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: health.ConfigMap}, Data: map[string]string{health.Key: string(raw)}}
}

// Admins see what the operator found, viewers and an agent working on one
// app only where (E-63), and the public address only one word.
func TestCellHealth(t *testing.T) {
	h := newHarness(t, healthMap(t, time.Now()))
	if code, body := h.do("GET", "/v0/health", "admin", nil); code != 200 || field(body, "state") != "degraded" ||
		!strings.Contains(fmt.Sprint(body), "hunter2") {
		t.Errorf("admin: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/health", "viewer", nil); code != 200 || strings.Contains(fmt.Sprint(body), "hunter2") ||
		!strings.Contains(fmt.Sprint(body), "runtime/slider-1") {
		t.Errorf("viewer: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/health", "agent", nil); code != 200 || strings.Contains(fmt.Sprint(body), "hunter2") ||
		!strings.Contains(fmt.Sprint(body), "runtime/slider-1") || !strings.Contains(fmt.Sprint(body), "oom/app-notes") ||
		strings.Contains(fmt.Sprint(body), "app-other") || strings.Contains(fmt.Sprint(body), "notes-diagnose-1") {
		t.Errorf("agent on app notes: %d %v", code, body)
	}
	if code, body := h.do("GET", "/v0/health/public", "", nil); code != 200 || body != "degraded\n" {
		t.Errorf("public: %d %q", code, body)
	}
}

// A status the operator stopped writing is down to the outside.
func TestPublicHealthStale(t *testing.T) {
	for _, h := range []*harness{newHarness(t), newHarness(t, healthMap(t, time.Now().Add(-10*time.Minute)))} {
		if code, body := h.do("GET", "/v0/health/public", "", nil); code != 503 || body != "down\n" {
			t.Errorf("stale: %d %q", code, body)
		}
	}
}
