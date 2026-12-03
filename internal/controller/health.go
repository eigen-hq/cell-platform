package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/health"
)

// HealthChecker checks the platform and Kubernetes layers of the cell every
// minute and keeps what it found in the cell-health ConfigMap (E-212); the
// API, the console and cellctl read it there. An incident it hands to the
// ops agent. It talks to the machines' watchdogs through their Nodes.
type HealthChecker struct {
	client.Client
	// Reader reads uncached: the checks list what the cache does not hold.
	Reader client.Reader
	// Recipients are the admins' mail addresses.
	Recipients func(context.Context) ([]string, error)
	// Send is cell.Mail.Send; tests replace it.
	Send sendFunc
}

// The annotations on a Node the checker and the machine's watchdog
// (deploy/node.sh) talk through (E-212).
const (
	// HealAnnotation asks the watchdog to heal its machine: pods on it do
	// not stop. Its value is "<deleted> <checked>" (unix seconds): when the
	// first of those pods was deleted, and the last check. The watchdog
	// heals each failure once, and only while the checks renew the mark.
	HealAnnotation = "cell.internal/heal"
	// WatchdogAnnotation is what the watchdog did on its own:
	// "<unix seconds> reboot <problem>", or "... stop <problem>" when it
	// stopped at its limits. Its reports wait on the machine, and it sets
	// the next one once WatchdogMailedAnnotation equals this one.
	WatchdogAnnotation = "cell.internal/watchdog"
	// WatchdogMailedAnnotation is the watchdog's report IT was mailed.
	WatchdogMailedAnnotation = "cell.internal/watchdog-mailed"
)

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
	if err != nil {
		return err
	}
	err = errors.Join(h.machines(ctx, st, now), h.moveOff(ctx, cfg))
	if st.State == health.StateDegraded {
		err = errors.Join(err, h.askAgent(ctx, st))
	}
	return err
}

// machines asks the watchdog of a ready machine whose pods do not stop to
// heal it, and mails IT what a watchdog did on its own. On a machine that
// is not ready its pods stop when it is back; its watchdog sees that
// itself. A mark it has stays while its pods do not stop: the restart of
// k3s it asked for can take the machine's Ready away for a while.
func (h *HealthChecker) machines(ctx context.Context, st health.Status, now time.Time) error {
	var nodes corev1.NodeList
	if err := h.Reader.List(ctx, &nodes); err != nil {
		return err
	}
	heal := map[string]string{}
	for _, f := range st.Findings {
		if f.Confirmed && !f.Heal.IsZero() {
			heal[f.Component] = strconv.FormatInt(f.Heal.Unix(), 10)
		}
	}
	var errs []error
	for i := range nodes.Items {
		n := &nodes.Items[i]
		set := map[string]any{}
		ready := slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
			return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
		})
		want := ""
		if began := heal[n.Name]; began != "" && (ready || strings.HasPrefix(n.Annotations[HealAnnotation], began+" ")) {
			want = fmt.Sprintf("%s %d", began, now.Unix())
		}
		if have := n.Annotations[HealAnnotation]; have != want {
			set[HealAnnotation] = want
			if want == "" {
				set[HealAnnotation] = nil
			}
		}
		if report := n.Annotations[WatchdogAnnotation]; report != "" && report != n.Annotations[WatchdogMailedAnnotation] {
			if sent, err := h.mailWatchdog(ctx, n.Name, report); err != nil {
				errs = append(errs, err)
			} else if sent {
				set[WatchdogMailedAnnotation] = report
			}
		}
		if len(set) == 0 {
			continue
		}
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": set}})
		if err == nil {
			err = h.Patch(ctx, n, client.RawPatch(types.MergePatchType, patch))
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// mailWatchdog tells the admins what the watchdog of machine did on its
// own: "<unix seconds> reboot|stop <problem>". It says whether it sent
// the mail: without a mail server or an admin's address the report waits
// on the machine until there is one.
func (h *HealthChecker) mailWatchdog(ctx context.Context, machine, report string) (bool, error) {
	m, err := cellMail(ctx, h.Reader)
	if err != nil || m == nil {
		return false, err
	}
	to, err := h.Recipients(ctx)
	if err != nil || len(to) == 0 {
		return false, err
	}
	cfg, err := cell.LoadConfig(ctx, h.Reader)
	if err != nil {
		return false, err
	}
	at, kind, problem := "", "", report
	if parts := strings.SplitN(report, " ", 3); len(parts) == 3 {
		if unix, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
			at, kind, problem = time.Unix(unix, 0).UTC().Format(time.RFC3339), parts[1], parts[2]
		}
	}
	var subject, body string
	switch kind {
	case "reboot":
		subject = fmt.Sprintf("Machine %s rebooted itself (%s)", machine, cfg.Domain)
		body = fmt.Sprintf("The machine %s in the cell %s rebooted itself at %s: %s, and restarting Kubernetes on it did not help.\n\n"+
			"Its watchdog reboots it at most once an hour and 3 times a day; past that it stops and mails you.\n\n", machine, cfg.Domain, at, problem)
	case "stop":
		subject = fmt.Sprintf("Machine %s needs a person (%s)", machine, cfg.Domain)
		body = fmt.Sprintf("The machine %s in the cell %s has a problem since %s: %s.\n\n"+
			"Its watchdog rebooted it within the last hour or 3 times today, so it does not reboot it now. Look at the machine, or reboot it yourself.\n\n",
			machine, cfg.Domain, at, problem)
	default:
		subject = fmt.Sprintf("Machine %s needs attention (%s)", machine, cfg.Domain)
		body = fmt.Sprintf("The watchdog of the machine %s in the cell %s reported: %s\n\n", machine, cfg.Domain, report)
	}
	body += fmt.Sprintf("Open the console: https://%s/\n", cfg.Host("console"))
	if err := sender(h.Send)(ctx, *m, to, subject, body); err != nil {
		return false, fmt.Errorf("mailing what the watchdog of %s did: %w", machine, err)
	}
	return true, nil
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
