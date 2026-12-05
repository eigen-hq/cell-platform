package health

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/mailcheck"
)

// The default warnings (E-260): what IT hears of with no setup, each a
// warning that never degrades the cell. Each has a level that raises it
// and a lower one that clears it (Hold between the two), and the operator
// mails it once per incident.

// Query asks the cell's metrics store in PromQL for an instant answer; nil
// where the store cannot be reached (cellctl runs outside the cell).
type Query func(ctx context.Context, promql string) ([]cell.Series, error)

// StoreQuery asks the store at base (cell.MetricsURL if empty) and gives up
// after 20 seconds: a store that hangs does not stop the checks.
func StoreQuery(base string) Query {
	return func(ctx context.Context, q string) ([]cell.Series, error) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return cell.QueryMetrics(ctx, base, "/api/v1/query", url.Values{"query": {q}})
	}
}

const (
	// oomRaise: a kill for lack of memory this recent raises the warning,
	// oomHold keeps it: it clears an hour after the last kill.
	oomRaise = 10 * time.Minute
	oomHold  = time.Hour
	// loopRestarts: a container in back-off that restarted this often
	// raises the warning; it clears once its last crash is loopHold ago.
	loopRestarts = 3
	loopHold     = 15 * time.Minute
	// memoryRaise and memoryHold are the share of its limit a container
	// used all through the last 5 minutes.
	memoryRaise = 0.9
	memoryHold  = 0.8
	// diskRaise and diskHold are the share of a machine's disk in use:
	// Longhorn stops placing volumes at 75 % (E-104), image cleanup
	// starts at 65 % and frees to 55 %.
	diskRaise = 0.65
	diskHold  = 0.60
	// diskGrace: an image pull overshoots the cleanup line for a few
	// minutes, the cleanup runs every 5.
	diskGrace = 15 * time.Minute
	// diskSoon: a disk that reaches Longhorn's line within this at the
	// rate it grows warns now, whatever it holds (E-266).
	diskSoon = 48 * time.Hour
)

// layerOf is the layer of what runs in namespace ns, and its component:
// the app for an app's namespace.
func layerOf(ns string) (Layer, string) {
	if app, ok := strings.CutPrefix(ns, "app-"); ok {
		return App, app
	}
	if ns == "kube-system" {
		return Kubernetes, ns
	}
	return Platform, ns
}

// perNamespace turns what a check found in each namespace into one warning
// per namespace (kind/<namespace>): raised when any of its items reaches
// the raise level, held when its items only reach the clear level.
type perNamespace struct {
	kind            string
	raised, holding map[string][]string
}

func newPerNamespace(kind string) *perNamespace {
	return &perNamespace{kind: kind, raised: map[string][]string{}, holding: map[string][]string{}}
}

func (p *perNamespace) add(ns, item string, raise bool) {
	if raise {
		p.raised[ns] = append(p.raised[ns], item)
	} else {
		p.holding[ns] = append(p.holding[ns], item)
	}
}

func (p *perNamespace) results() []Result {
	names := map[string]bool{}
	for ns := range p.raised {
		names[ns] = true
	}
	for ns := range p.holding {
		names[ns] = true
	}
	var out []Result
	for _, ns := range slices.Sorted(maps.Keys(names)) {
		items := slices.Concat(p.raised[ns], p.holding[ns])
		slices.Sort(items)
		layer, component := layerOf(ns)
		out = append(out, Result{ID: p.kind + "/" + ns, Layer: layer, Component: component, Severity: Warn,
			Detail: summary(slices.Compact(items)), Hold: len(p.raised[ns]) == 0, Notify: true})
	}
	return out
}

// checkContainers finds kills for lack of memory and restart loops in the
// pods' container statuses. Only reasons, counts and times: a container's
// own message is the app's output.
func checkContainers(pods []corev1.Pod, now time.Time) []Result {
	oom := newPerNamespace("oom")
	loop := newPerNamespace("restarts")
	for _, p := range pods {
		limits := map[string]string{}
		for _, c := range slices.Concat(p.Spec.InitContainers, p.Spec.Containers) {
			if l, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
				limits[c.Name] = " (limit " + Bytes(l.Value()) + ")"
			}
		}
		for _, cs := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
			last := cs.LastTerminationState.Terminated
			if t := cs.State.Terminated; t != nil {
				last = t
			}
			who := p.Name + "/" + cs.Name
			switch {
			case last != nil && last.Reason == "OOMKilled":
				if ago := now.Sub(last.FinishedAt.Time); ago <= oomHold {
					oom.add(p.Namespace, fmt.Sprintf("%s killed at %s%s", who, last.FinishedAt.UTC().Format("15:04 UTC"), limits[cs.Name]), ago <= oomRaise)
				}
			case cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" && cs.RestartCount >= loopRestarts:
				loop.add(p.Namespace, fmt.Sprintf("%s, %d restarts", who, cs.RestartCount), true)
			case last != nil && cs.RestartCount >= loopRestarts && now.Sub(last.FinishedAt.Time) <= loopHold:
				loop.add(p.Namespace, fmt.Sprintf("%s, %d restarts", who, cs.RestartCount), false)
			}
		}
	}
	return append(oom.results(), loop.results()...)
}

// memoryLow is the lowest working set of every container over the last 5
// minutes: a container near its limit all that time, not for a spike.
const memoryLow = `min_over_time(` + workingSet + `[5m])`

// memoryWhole are the containers measured all through those 5 minutes: a
// sample in each of their ten 30-second slices (one every 15 s, so a single
// missed scrape is no gap; a slice without one has no value at all). Only
// these raise the warning; a container with a gap in its window (a
// collector that restarted) keeps an open one and opens none.
const memoryWhole = `count_over_time(count_over_time(` + workingSet + `[30s])[5m:30s]) >= 10`

const workingSet = `container_memory_working_set_bytes{container!=""}`

// checkMemory finds containers that use most of their memory limit, leaving
// out one that started within the 5 minutes: its window would hold an
// earlier instance. While the store does not answer it keeps the memory
// warnings as they are: a restart of the store is no end of an incident.
func checkMemory(ctx context.Context, pods []corev1.Pod, query Query, now time.Time) []Result {
	limits := map[string]int64{}
	for _, p := range pods {
		running := map[string]bool{}
		for _, cs := range p.Status.ContainerStatuses {
			running[cs.Name] = cs.State.Running != nil && now.Sub(cs.State.Running.StartedAt.Time) >= 5*time.Minute
		}
		for _, c := range p.Spec.Containers {
			if l, ok := c.Resources.Limits[corev1.ResourceMemory]; ok && l.Value() > 0 && running[c.Name] {
				limits[p.Namespace+"/"+p.Name+"/"+c.Name] = l.Value()
			}
		}
	}
	if len(limits) == 0 {
		return nil
	}
	key := func(s cell.Series) string {
		return s.Metric["namespace"] + "/" + s.Metric["pod"] + "/" + s.Metric["container"]
	}
	low, err := query(ctx, memoryLow)
	var whole []cell.Series
	if err == nil {
		whole, err = query(ctx, memoryWhole)
	}
	if err != nil {
		return []Result{{ID: "metrics", Layer: Platform, Component: "metrics", Severity: Warn,
			Detail: "the metrics store does not answer, memory near its limit is not checked: " + err.Error(), Keep: []string{"memory/"}}}
	}
	complete := map[string]bool{}
	for _, s := range whole {
		complete[key(s)] = true
	}
	near := newPerNamespace("memory")
	measured := map[string]bool{}
	for _, s := range low {
		measured[key(s)] = true
		m, limit := s.Metric, limits[key(s)]
		_, used, ok := cell.Sample(s.Value)
		// A window with a gap neither raises nor clears: it keeps an
		// open warning, whatever its reading.
		if !ok || limit == 0 || complete[key(s)] && used < memoryHold*float64(limit) {
			continue
		}
		near.add(m["namespace"], fmt.Sprintf("%s/%s at %s of %s", m["pod"], m["container"], Bytes(int64(used)), Bytes(limit)),
			complete[key(s)] && used >= memoryRaise*float64(limit))
	}
	// A container the store has no sample of (its collector is away)
	// keeps an open warning of its namespace.
	for k := range limits {
		if !measured[k] {
			ns, rest, _ := strings.Cut(k, "/")
			near.add(ns, rest+" not measured right now", false)
		}
	}
	return near.results()
}

// checkCertificates finds certificates cert-manager did not renew in time.
// It renews one when a third of its lifetime is left; the warning rises
// with a sixth left (15 of 90 days) and clears above a fifth.
func checkCertificates(ctx context.Context, rd client.Reader, now time.Time) []Result {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "CertificateList"})
	if err := rd.List(ctx, list); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return []Result{{ID: "certificates", Layer: Platform, Component: "cert-manager", Severity: Warn, Detail: err.Error(), Keep: []string{"cert/"}}}
	}
	var out []Result
	for _, c := range list.Items {
		after, _, _ := unstructured.NestedString(c.Object, "status", "notAfter")
		before, _, _ := unstructured.NestedString(c.Object, "status", "notBefore")
		end, err1 := time.Parse(time.RFC3339, after)
		start, err2 := time.Parse(time.RFC3339, before)
		if err1 != nil || err2 != nil || !end.After(start) {
			continue
		}
		life, left := end.Sub(start), end.Sub(now)
		if left >= life/5 {
			continue
		}
		layer, component := layerOf(c.GetNamespace())
		detail := fmt.Sprintf("expires %s, in %s; cert-manager has not renewed it", end.UTC().Format("2 Jan 2006 15:04 UTC"), days(left))
		if left <= 0 {
			detail = fmt.Sprintf("expired %s", end.UTC().Format("2 Jan 2006 15:04 UTC"))
		}
		out = append(out, Result{ID: "cert/" + c.GetNamespace() + "/" + c.GetName(), Layer: layer, Component: component,
			Severity: Warn, Detail: c.GetName() + " " + detail, Hold: left >= life/6, Notify: true})
	}
	return out
}

func days(d time.Duration) string {
	switch n := int(d.Hours() / 24); {
	case d < 24*time.Hour:
		return "less than a day"
	case n == 1:
		return "1 day"
	default:
		return fmt.Sprintf("%d days", n)
	}
}

// checkDisks reports a machine whose disk fills up toward the line where
// Longhorn stops placing volumes (E-260), from Longhorn's own view of its
// disks, and says what takes the space. Images are the kubelet's packed
// sizes, so the rest holds their unpacked layers too.
func checkDisks(ctx context.Context, rd client.Reader, nodes []corev1.Node, growth map[string]float64) []Result {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "longhorn.io", Version: "v1beta2", Kind: "NodeList"})
	if err := rd.List(ctx, list, client.InNamespace("longhorn-system")); err != nil {
		return []Result{{ID: "disks", Layer: Platform, Component: "longhorn", Severity: Warn, Detail: "reading Longhorn's disks: " + err.Error(), Keep: []string{"disk/"}}}
	}
	var out []Result
	for _, n := range list.Items {
		disks, _, _ := unstructured.NestedMap(n.Object, "status", "diskStatus")
		var size, free int64
		for _, d := range disks {
			m, _ := d.(map[string]any)
			size += number(m["storageMaximum"])
			free += number(m["storageAvailable"])
		}
		used := size - free
		if size <= 0 {
			continue
		}
		detail := fmt.Sprintf("%d%% of %s used, Longhorn places no volume past 75%%", used*100/size, Bytes(size))
		soon := false
		if g := growth[n.GetName()]; g > 0 {
			detail += "; grows " + Bytes(int64(g)) + " a day"
			if left := 0.75*float64(size) - float64(used); left > 0 {
				in := time.Duration(left / g * float64(24*time.Hour))
				soon = in < diskSoon
				if in < 30*24*time.Hour {
					detail += ", past 75% in about " + span(in)
				}
			}
		}
		if float64(used) < diskHold*float64(size) && !soon {
			// It replaces the kubelet's report of the disk too.
			out = append(out, Result{ID: "disk/" + n.GetName(), Layer: Machine, Component: n.GetName(), Severity: OK, Detail: detail})
			continue
		}
		if parts := diskParts(ctx, rd, n.GetName(), nodes, used); parts != "" {
			detail += "; " + parts
		}
		out = append(out, Result{ID: "disk/" + n.GetName(), Layer: Machine, Component: n.GetName(), Severity: Warn,
			Detail: detail, Hold: float64(used) < diskRaise*float64(size) && !soon, Notify: true, Grace: diskGrace})
	}
	return out
}

// diskGrowth is how many bytes a day each machine's disk grows. Without
// the metrics store there is none: the metrics warning tells of a store
// that does not answer.
func diskGrowth(ctx context.Context, metrics Query) map[string]float64 {
	if metrics == nil {
		return nil
	}
	g, err := cell.DiskGrowth(ctx, metrics)
	if err != nil {
		return nil
	}
	return g
}

// span says a duration in hours or days.
func span(d time.Duration) string {
	if d < 48*time.Hour {
		return fmt.Sprintf("%d hours", max(1, int(d.Hours())))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}

// diskParts says what takes a machine's space: the volumes' replicas on
// it, its images, and the rest.
func diskParts(ctx context.Context, rd client.Reader, machine string, nodes []corev1.Node, used int64) string {
	var images int64
	for _, n := range nodes {
		if n.Name == machine {
			for _, img := range n.Status.Images {
				images += img.SizeBytes
			}
		}
	}
	volumes := int64(-1)
	replicas := &unstructured.UnstructuredList{}
	replicas.SetGroupVersionKind(schema.GroupVersionKind{Group: "longhorn.io", Version: "v1beta2", Kind: "ReplicaList"})
	vols := &unstructured.UnstructuredList{}
	vols.SetGroupVersionKind(schema.GroupVersionKind{Group: "longhorn.io", Version: "v1beta2", Kind: "VolumeList"})
	if rd.List(ctx, replicas, client.InNamespace("longhorn-system")) == nil && rd.List(ctx, vols, client.InNamespace("longhorn-system")) == nil {
		actual := map[string]int64{}
		for _, v := range vols.Items {
			s, _, _ := unstructured.NestedFieldNoCopy(v.Object, "status", "actualSize")
			actual[v.GetName()] = number(s)
		}
		volumes = 0
		for _, r := range replicas.Items {
			node, _, _ := unstructured.NestedString(r.Object, "spec", "nodeID")
			volume, _, _ := unstructured.NestedString(r.Object, "spec", "volumeName")
			if node == machine {
				volumes += actual[volume]
			}
		}
	}
	var parts []string
	rest := used
	if volumes >= 0 {
		parts = append(parts, "volumes "+Bytes(volumes))
		rest -= volumes
	}
	if images > 0 {
		parts = append(parts, "images "+Bytes(images)+" packed")
		rest -= images
	}
	if len(parts) == 0 {
		return ""
	}
	if rest > 0 {
		parts = append(parts, "the rest "+Bytes(rest)+" (unpacked images, logs, the system, files outside the cell)")
	}
	return strings.Join(parts, ", ")
}

func number(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

// Bytes says n in binary units, "470 MiB", "74.8 GiB".
func Bytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	v, i := float64(n)/unit, 0
	for v >= unit && i < 4 {
		v /= unit
		i++
	}
	suffix := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}[i]
	if v >= 100 || v == float64(int64(v)) {
		return fmt.Sprintf("%.0f %s", v, suffix)
	}
	return fmt.Sprintf("%.1f %s", v, suffix)
}

// checkMail reads the daily mail check (E-342) into warnings, each mailed
// once while it lasts: the server's address or domain on a blocklist, a
// DNS record that answered before and no longer does, and an MTA-STS
// policy that sends senders elsewhere while MX names the server. A list
// that did not answer keeps its warning as it is.
func checkMail(ctx context.Context, rd client.Reader) []Result {
	var cm corev1.ConfigMap
	err := rd.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: mailcheck.ReportConfigMap}, &cm)
	if apierrors.IsNotFound(err) {
		return nil
	}
	var r mailcheck.Report
	if err == nil {
		err = json.Unmarshal([]byte(cm.Data[mailcheck.ReportKey]), &r)
	}
	if err != nil {
		return []Result{{ID: "mail/check", Layer: Platform, Component: "mail", Severity: Warn, Detail: "reading the mail check: " + err.Error(), Keep: []string{"mail/"}}}
	}
	warn := func(id, detail string) Result {
		return Result{ID: "mail/" + id, Layer: Platform, Component: "mail", Severity: Warn, Notify: true, Detail: detail}
	}
	var out []Result
	var unknown []string
	for _, l := range r.Blocklists {
		switch l.State {
		case mailcheck.Listed:
			out = append(out, warn("blocklist/"+l.Zone, fmt.Sprintf("%s lists %s (%s), so many receivers refuse or bin the cell's mail. Find what sent spam from it, then ask %s to remove it: %s",
				l.List, l.Of, l.Code, l.List, mailcheck.Delist(l))))
		case mailcheck.Unknown:
			unknown = append(unknown, "mail/blocklist/"+l.Zone)
		}
	}
	if len(unknown) > 0 {
		out = append(out, Result{ID: "mail/blocklists", Layer: Platform, Component: "mail", Severity: OK, Keep: unknown})
	}
	for _, rec := range r.Gone() {
		out = append(out, warn("dns/"+rec.Type+"/"+rec.Name, fmt.Sprintf("DNS no longer answers with the %s record %s, which it did before: %s Set it again: %s",
			rec.Type, rec.Name, mailcheck.Why(rec, r.Domain), rec.Value)))
	}
	if r.Policy.State == mailcheck.Elsewhere && r.Receives {
		out = append(out, warn("mta-sts", fmt.Sprintf("the MTA-STS policy of %s names %s, not this server, while MX sends mail here: senders that follow it refuse mail to %s. Change its mx lines or remove the policy.",
			r.Domain, strings.Join(r.Policy.MX, ", "), r.Domain)))
	}
	return out
}
