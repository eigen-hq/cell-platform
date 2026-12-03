package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/health"
)

// HealthChecker checks the platform and Kubernetes layers of the cell every
// minute and keeps what it found in the cell-health ConfigMap (E-212); the
// API, the console and cellctl read it there. An incident it hands to the
// ops agent (E-213).
type HealthChecker struct {
	client.Client
	// Reader reads uncached: the checks list what the cache does not hold.
	Reader client.Reader
}

// Start runs the checks until ctx ends; the manager runs it on the leader.
func (h *HealthChecker) Start(ctx context.Context) error {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		if err := h.Check(ctx, time.Now()); err != nil {
			// A check that keeps failing shows as a stale status (health.Load).
			ctrl.Log.Error(err, "checking the cell")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Check runs the checks once and stores the status as of now.
func (h *HealthChecker) Check(ctx context.Context, now time.Time) error {
	cfg, err := cell.LoadConfig(ctx, h.Reader)
	if err != nil {
		return err
	}
	var cm corev1.ConfigMap
	err = h.Reader.Get(ctx, system(health.ConfigMap), &cm)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	exists := err == nil
	var prev health.Status
	if raw := cm.Data[health.Key]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &prev); err != nil {
			// It starts afresh: its findings lose their start.
			ctrl.Log.Error(err, "reading the last health status")
		}
	}
	st := health.Track(prev, health.Run(ctx, h.Reader, cfg, now), now)
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	cm.Data = map[string]string{health.Key: string(raw)}
	if exists {
		err = h.Update(ctx, &cm)
	} else {
		cm.Namespace, cm.Name = cell.SystemNamespace, health.ConfigMap
		if err = h.Create(ctx, &cm); apierrors.IsAlreadyExists(err) {
			err = nil
		}
	}
	if err != nil || st.State != health.StateDegraded {
		return err
	}
	return h.askAgent(ctx, st)
}

// askAgent hands an incident to the ops agent: one diagnose task about the
// cell, which mails IT (E-82), per incident, and none within the hour after
// the last one opened, so a failure that comes and goes is one incident.
func (h *HealthChecker) askAgent(ctx context.Context, st health.Status) error {
	var tasks cellv1.TaskList
	if err := h.List(ctx, &tasks); err != nil {
		return err
	}
	for _, t := range tasks.Items {
		if t.Spec.Kind == "diagnose" && t.Spec.App == "" && t.Spec.Requester.Kind == "Operator" &&
			!t.CreationTimestamp.Time.Before(st.Since.Add(-time.Hour)) {
			return nil
		}
	}
	var causes, detail []string
	for _, f := range st.Findings {
		if f.Confirmed {
			causes = append(causes, f.Component+": "+f.Detail)
		}
		detail = append(detail, fmt.Sprintf("%s %s (%s, %s since %s): %s", f.Severity, f.ID, f.Layer, f.Component, f.Since.UTC().Format(time.RFC3339), f.Detail))
	}
	cause := fmt.Sprintf("the cell is degraded since %s: %s", st.Since.UTC().Format(time.RFC3339), strings.Join(causes, "; "))
	return createDiagnose(ctx, h.Client, fmt.Sprintf("diagnose-cell-%d", st.Since.Unix()), "", cause,
		"The findings of the cell's health checks then (cellHealth has them as they are now):\n"+strings.Join(detail, "\n"), "")
}
