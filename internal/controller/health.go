package controller

import (
	"context"
	"encoding/json"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/health"
)

// HealthChecker checks the platform and Kubernetes layers of the cell every
// minute and keeps what it found in the cell-health ConfigMap (E-212); the
// API, the console and cellctl read it there.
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
	raw, err := json.Marshal(health.Track(prev, health.Run(ctx, h.Reader, cfg, now), now))
	if err != nil {
		return err
	}
	cm.Data = map[string]string{health.Key: string(raw)}
	if exists {
		return h.Update(ctx, &cm)
	}
	cm.Namespace, cm.Name = cell.SystemNamespace, health.ConfigMap
	if err := h.Create(ctx, &cm); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}
