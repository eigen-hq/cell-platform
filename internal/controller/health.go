package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	// Metrics asks the metrics store for the memory warning (E-260); nil
	// leaves it out.
	Metrics health.Query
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
	st := health.Track(prev, health.Run(ctx, h.Reader, cfg, now, h.Metrics), now)
	if err := h.store(ctx, &cm, exists, st); err != nil {
		return err
	}
	err = errors.Join(h.machines(ctx, st, now), h.moveOff(ctx, cfg), h.moveCopied(ctx, cfg, now))
	if st.State == health.StateDegraded {
		err = errors.Join(err, h.askAgent(ctx, st))
	}
	// The warnings go out last and within a minute in all, so a mail
	// server that hangs holds up neither the status nor the healing. A
	// mail goes out before the status records it (E-82): a record that
	// fails mails again, a mail that failed is tried again.
	wctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	marked, warnErr := h.warn(wctx, &st, cfg, now)
	err = errors.Join(err, warnErr)
	if marked {
		err = errors.Join(err, h.store(ctx, &cm, true, st))
	}
	return err
}

// store writes st into the status ConfigMap cm, which exists or not yet.
func (h *HealthChecker) store(ctx context.Context, cm *corev1.ConfigMap, exists bool, st health.Status) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	cm.Data = map[string]string{health.Key: string(raw)}
	if exists {
		return h.Update(ctx, cm)
	}
	cm.Namespace, cm.Name = cell.SystemNamespace, health.ConfigMap
	if err := h.Create(ctx, cm); !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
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
		ready := cell.NodeReady(n)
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

// warn tells IT of each warning that asks for it (E-260), once per
// incident as the finding's Warned records it, once the warning lasted its
// grace, and nothing found more than an hour before (E-82). A warning of an
// app's containers (a kill, a loop, memory) goes to the ops agent: it opens
// one diagnose task for the app, whose mail (E-82) is the incident's one,
// or joins the diagnose task the app has from the last hour. Any other
// warning (a disk, a certificate, the cell's own services) it mails itself.
func (h *HealthChecker) warn(ctx context.Context, st *health.Status, cfg cell.Config, now time.Time) (bool, error) {
	var tasks *cellv1.TaskList
	var errs []error
	marked := false
	list := func() error {
		if tasks != nil {
			return nil
		}
		tasks = &cellv1.TaskList{}
		return h.List(ctx, tasks)
	}
	for i := range st.Findings {
		f := &st.Findings[i]
		// What became of the mail of the task a warning joined.
		if name, ok := strings.CutPrefix(f.Warned, joined); ok && !strings.Contains(name, ": ") {
			if err := list(); err != nil {
				return marked, errors.Join(append(errs, err)...)
			}
			for _, t := range tasks.Items {
				if mark := t.Annotations[WarnedAnnotation]; t.Name == name && mark != "" {
					f.Warned, marked = f.Warned+": "+mark, true
				}
			}
			continue
		}
		if !f.Notify || f.Warned != "" || now.Sub(f.Since) < f.Grace || now.Sub(f.Since) > f.Grace+warnFor {
			continue
		}
		// What the app's containers show, and a backup that failed again,
		// goes to its diagnose task (E-265); the rest is mailed as it is.
		if kind, _, _ := strings.Cut(f.ID, "/"); f.Layer == health.App && (kind == "oom" || kind == "restarts" || kind == "memory" || kind == "backup") {
			if err := list(); err != nil {
				return marked, errors.Join(append(errs, err)...)
			}
			at := map[string]string{WarningAnnotation: f.ID, WarningAtAnnotation: now.UTC().Format(time.RFC3339)}
			task, cause, err := h.incidentOf(ctx, tasks, *f, now)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if task == nil {
				task = diagnoseTask(f.Component, cause, headline(f.Result)+": "+f.Detail, "")
				maps.Copy(task.Annotations, at)
				if err := createTask(ctx, h.Client, task); err != nil {
					errs = append(errs, err)
					continue
				}
				// A second warning of the app in this check joins it.
				task.CreationTimestamp = metav1.NewTime(now)
				tasks.Items = append(tasks.Items, *task)
			} else if err := annotateAll(ctx, h.Client, task, at); err != nil {
				errs = append(errs, err)
				continue
			}
			f.Warned, marked = joined+task.Name, true
			continue
		}
		warned, err := h.mailWarning(ctx, f.Result, cfg, now)
		if err != nil {
			errs = append(errs, err)
		}
		f.Warned, marked = warned, marked || warned != ""
	}
	return marked, errors.Join(errs...)
}

// The annotations of a diagnose task a warning of the app's containers
// opened or joined (E-260): the last such warning and when it joined. The
// app's own health that fails after is the same outage.
const (
	WarningAnnotation   = "cell.internal/warning"
	WarningAtAnnotation = "cell.internal/warning-at"
)

// joined starts the mark of a warning that went to a diagnose task; once
// the task's mail is decided, its mark follows after ": ".
const joined = "with the diagnose task "

// incidentOf is the diagnose task of app's current incident, and the cause
// a new one gets. While the app's health fails, it is the task the app's
// own health opens for the outage (the same name, so the two never make
// two) or any other of the operator from that outage (or 2 minutes
// before it showed: the checks look in either order), never one of an
// earlier outage. Otherwise it is diagnoseOf, and the cause the warning's.
func (h *HealthChecker) incidentOf(ctx context.Context, tasks *cellv1.TaskList, f health.Finding, now time.Time) (*cellv1.Task, string, error) {
	var a cellv1.App
	if err := h.Get(ctx, client.ObjectKey{Name: f.Component}, &a); client.IgnoreNotFound(err) != nil {
		return nil, "", err
	}
	if c := apimeta.FindStatusCondition(a.Status.Conditions, condReady); c != nil && c.Status == metav1.ConditionFalse {
		for i, t := range tasks.Items {
			if t.Spec.Kind == "diagnose" && t.Spec.App == f.Component && t.Spec.Requester.Kind == "Operator" &&
				!t.CreationTimestamp.Time.Before(c.LastTransitionTime.Add(-2*time.Minute)) {
				return &tasks.Items[i], "", nil
			}
		}
		return nil, healthCause(c.LastTransitionTime.Time), nil
	}
	return diagnoseOf(tasks, f.Component, now), fmt.Sprintf("%s, found %s", headline(f.Result), f.Since.UTC().Format(time.RFC3339)), nil
}

// diagnoseOf is a diagnose task the operator opened for app within the
// last hour that the agent still works on: one it ended was about an
// incident before.
func diagnoseOf(tasks *cellv1.TaskList, app string, now time.Time) *cellv1.Task {
	for i, t := range tasks.Items {
		if t.Spec.Kind == "diagnose" && t.Spec.App == app && t.Spec.Requester.Kind == "Operator" && now.Sub(t.CreationTimestamp.Time) <= warnFor &&
			t.Status.Phase != cellv1.RunSucceeded && t.Status.Phase != cellv1.RunFailed {
			return &tasks.Items[i]
		}
	}
	return nil
}

// headline says what a warning is about in a few words.
func headline(r health.Result) string {
	kind, rest, _ := strings.Cut(r.ID, "/")
	who := r.Component
	if r.Layer != health.App {
		who = "Namespace " + who
	}
	switch kind {
	case "oom":
		return who + " ran out of memory"
	case "restarts":
		return who + " restarts again and again"
	case "memory":
		return who + " is near its memory limit"
	case "cert":
		_, name, _ := strings.Cut(rest, "/")
		return "Certificate " + name + " is not renewed"
	case "disk":
		return "The disk of machine " + rest + " fills up"
	case "backup":
		return who + " has no working backup"
	case "backup-target":
		return "The backup target failed its check"
	}
	return r.ID
}

// mailWarning mails the admins a warning. It returns what the finding
// records: when it went out, or that nobody has an address; "" when the
// cell has no mail server, so it is tried again.
func (h *HealthChecker) mailWarning(ctx context.Context, r health.Result, cfg cell.Config, now time.Time) (string, error) {
	m, err := cellMail(ctx, h.Reader)
	if err != nil || m == nil {
		return "", err
	}
	to, err := h.Recipients(ctx)
	if err != nil {
		return "", err
	}
	if len(to) == 0 {
		return "nobody: no admin has a mail address", nil
	}
	what := headline(r)
	subject := fmt.Sprintf("%s (%s)", what, cfg.Domain)
	body := fmt.Sprintf("%s in the cell %s.\n\n%s\n\nOpen the console: https://%s/\n", what, cfg.Domain, r.Detail, cfg.Host("console"))
	if err := sender(h.Send)(ctx, *m, to, subject, body); err != nil {
		return "", fmt.Errorf("warning of %s: %w", r.ID, err)
	}
	return now.UTC().Format(time.RFC3339), nil
}
