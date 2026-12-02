package api

import (
	"context"
	"io"
	"net/http"
	"sort"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/cell-platform/api/v1alpha1"
	"github.com/eigen-hq/cell-platform/internal/cell"
)

// What an admin looks at when an app is in trouble: its pods, their logs
// and the events in its namespace. Read-only. Only admins and agents read
// these (pods, logs, events, usage): logs, container messages and events can
// carry anything an app prints (E-62, E-63). Viewers see only the cell's state.

type exitView struct {
	Reason   string    `json:"reason"`
	ExitCode int32     `json:"exitCode"`
	Message  string    `json:"message,omitempty"`
	At       time.Time `json:"at"`
}

type containerView struct {
	Name     string    `json:"name"`
	Image    string    `json:"image"`
	Ready    bool      `json:"ready"`
	Restarts int32     `json:"restarts"`
	State    string    `json:"state"`
	Reason   string    `json:"reason,omitempty"`
	Message  string    `json:"message,omitempty"`
	LastExit *exitView `json:"lastExit"`
	// What the container uses (absent without a measurement) and what its
	// spec reserves and allows (absent when unset). Cores and bytes.
	CPUUsed       *float64 `json:"cpuUsed,omitempty"`
	MemoryUsed    *int64   `json:"memoryUsed,omitempty"`
	CPURequest    *float64 `json:"cpuRequest,omitempty"`
	CPULimit      *float64 `json:"cpuLimit,omitempty"`
	MemoryRequest *int64   `json:"memoryRequest,omitempty"`
	MemoryLimit   *int64   `json:"memoryLimit,omitempty"`
}

type podView struct {
	Name       string          `json:"name"`
	Phase      string          `json:"phase"`
	Reason     string          `json:"reason,omitempty"`
	Message    string          `json:"message,omitempty"`
	CreatedAt  time.Time       `json:"createdAt"`
	Containers []containerView `json:"containers"`
}

func viewPod(p *corev1.Pod) podView {
	v := podView{Name: p.Name, Phase: string(p.Status.Phase), Reason: p.Status.Reason, Message: p.Status.Message,
		CreatedAt: p.CreationTimestamp.Time, Containers: []containerView{}}
	specs := map[string]corev1.ResourceRequirements{}
	for _, c := range append(append([]corev1.Container{}, p.Spec.InitContainers...), p.Spec.Containers...) {
		specs[c.Name] = c.Resources
	}
	for _, cs := range append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
		c := containerView{Name: cs.Name, Image: cs.Image, Ready: cs.Ready, Restarts: cs.RestartCount}
		switch st := cs.State; {
		case st.Running != nil:
			c.State = "running"
		case st.Waiting != nil:
			c.State, c.Reason, c.Message = "waiting", st.Waiting.Reason, st.Waiting.Message
		case st.Terminated != nil:
			c.State, c.Reason, c.Message = "terminated", st.Terminated.Reason, st.Terminated.Message
		}
		if t := cs.LastTerminationState.Terminated; t != nil {
			c.LastExit = &exitView{Reason: t.Reason, ExitCode: t.ExitCode, Message: t.Message, At: t.FinishedAt.Time}
		}
		res := specs[cs.Name]
		c.CPURequest, c.CPULimit = cores(res.Requests), cores(res.Limits)
		c.MemoryRequest, c.MemoryLimit = memory(res.Requests), memory(res.Limits)
		v.Containers = append(v.Containers, c)
	}
	return v
}

func cores(l corev1.ResourceList) *float64 {
	q, ok := l[corev1.ResourceCPU]
	if !ok {
		return nil
	}
	c := float64(q.MilliValue()) / 1000
	return &c
}

func memory(l corev1.ResourceList) *int64 {
	q, ok := l[corev1.ResourceMemory]
	if !ok {
		return nil
	}
	b := q.Value()
	return &b
}

// podUsage adds what each container uses, keyed by pod/container.
func podUsage(pods []podView, cpu, mem map[string]float64) {
	for i := range pods {
		for j := range pods[i].Containers {
			c := &pods[i].Containers[j]
			key := pods[i].Name + "/" + c.Name
			used, okC := cpu[key]
			m, okM := mem[key]
			if okC && okM {
				bytes := int64(m)
				c.CPUUsed, c.MemoryUsed = &used, &bytes
			}
		}
	}
}

// appList lists in an app's namespace. The API may read there once the
// operator has set the namespace up (E-70); before, the app has nothing to
// list.
func (s *Server) appList(ctx context.Context, list client.ObjectList, ns string) error {
	err := s.Kube.List(ctx, list, client.InNamespace(ns))
	if !apierrors.IsForbidden(err) {
		return err
	}
	if nerr := s.Kube.Get(ctx, client.ObjectKey{Name: ns}, &corev1.Namespace{}); apierrors.IsNotFound(nerr) {
		return nil
	}
	return err
}

// pods are the app's pods, newest first.
func (s *Server) pods(r *http.Request) ([]corev1.Pod, string, error) {
	app, err := s.app(r.Context(), r.PathValue("name"))
	if err != nil {
		return nil, "", err
	}
	ns := "app-" + app.Name
	var list corev1.PodList
	if err := s.appList(r.Context(), &list, ns); err != nil {
		return nil, "", err
	}
	sort.Slice(list.Items, func(i, j int) bool {
		return list.Items[j].CreationTimestamp.Before(&list.Items[i].CreationTimestamp)
	})
	return list.Items, ns, nil
}

func (s *Server) listPods(w http.ResponseWriter, r *http.Request, c *Caller) error {
	pods, ns, err := s.pods(r)
	if err != nil {
		return err
	}
	bare, err := s.printsCredentials(r.Context(), c, r.PathValue("name"), pods)
	if err != nil {
		return err
	}
	out := []podView{}
	for i := range pods {
		v := viewPod(&pods[i])
		// A container's last words can be the end of its log
		// (FallbackToLogsOnError): its code and reason stay.
		for j := range v.Containers {
			if ct := &v.Containers[j]; bare && ct.State == "terminated" {
				ct.Message = ""
			}
			if ct := &v.Containers[j]; bare && ct.LastExit != nil {
				ct.LastExit.Message = ""
			}
		}
		out = append(out, v)
	}
	// The usage is optional: without the metrics store the pods come without.
	cpu, mem, err := s.containersNow(r.Context(), ns)
	if err != nil {
		s.log().Warn("no container usage from the metrics store", "namespace", ns, "error", err)
	}
	podUsage(out, cpu, mem)
	writeJSON(w, http.StatusOK, out)
	return nil
}

// printsCredentials tells whether an agent reads an app that may print a
// credential people entered bare, with no name to withhold it by; the API
// never reads the values (E-183), so an admin reads those apps' logs. A
// pod an older spec started with credentials counts too.
func (s *Server) printsCredentials(ctx context.Context, c *Caller, name string, pods []corev1.Pod) (bool, error) {
	if c.Role != RoleAgent {
		return false, nil
	}
	for _, p := range pods {
		if _, ok := p.Annotations[cellv1.GroupVersion.Group+"/credentials-version"]; ok {
			return true, nil
		}
	}
	var app cellv1.App
	if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &app); err != nil {
		return false, err
	}
	return len(app.Spec.Needs.Credentials) > 0, nil
}

// appLogs returns the end of a container's log as text.
func (s *Server) appLogs(w http.ResponseWriter, r *http.Request, c *Caller) error {
	pods, ns, err := s.pods(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	tail := int64(200)
	if v := q.Get("tail"); v != "" {
		if tail, err = strconv.ParseInt(v, 10, 64); err != nil || tail < 1 || tail > 5000 {
			return errorf(http.StatusBadRequest, "tail must be a number from 1 to 5000")
		}
	}
	previous := false
	if v := q.Get("previous"); v != "" {
		if previous, err = strconv.ParseBool(v); err != nil {
			return errorf(http.StatusBadRequest, "previous must be true or false")
		}
	}
	var pod *corev1.Pod
	for i := range pods {
		if q.Get("pod") == "" || pods[i].Name == q.Get("pod") {
			pod = &pods[i]
			break
		}
	}
	if pod == nil {
		if q.Get("pod") != "" {
			return errorf(http.StatusNotFound, "app %s has no pod %q", r.PathValue("name"), q.Get("pod"))
		}
		return errorf(http.StatusNotFound, "app %s has no pods", r.PathValue("name"))
	}
	if bare, err := s.printsCredentials(r.Context(), c, r.PathValue("name"), pods); err != nil {
		return err
	} else if bare {
		return errorf(http.StatusForbidden, "app %s reads credentials people entered and its log may print them: ask an admin to read it", r.PathValue("name"))
	}
	container := q.Get("container")
	if container == "" && len(pod.Spec.Containers) > 0 {
		container = pod.Spec.Containers[0].Name
	}
	limit := int64(512 << 10)
	stream, err := s.Pods.Pods(ns).GetLogs(pod.Name, &corev1.PodLogOptions{
		Container: container, TailLines: &tail, Previous: previous, LimitBytes: &limit,
	}).Stream(r.Context())
	if err != nil {
		return errorf(http.StatusBadRequest, "logs of %s/%s: %v", pod.Name, container, err)
	}
	defer func() { _ = stream.Close() }()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Cell-Pod", pod.Name)
	if c.Role == RoleAgent {
		// What an agent reads reaches the model provider (E-103): a value
		// under a name of a secret, a URL's password, a key stays back.
		// Concern (open): a generated secret (a database password) a log
		// prints bare still passes.
		text, err := io.ReadAll(stream)
		if err != nil {
			return err
		}
		out, _ := cell.WithholdSecrets(string(text))
		_, err = io.WriteString(w, out)
		return err
	}
	_, err = io.Copy(w, stream)
	return err
}

type eventView struct {
	Type    string    `json:"type"`
	Reason  string    `json:"reason"`
	Object  string    `json:"object"`
	Message string    `json:"message"`
	Count   int32     `json:"count"`
	Last    time.Time `json:"last"`
}

// appEvents are the newest events in the app's namespace.
func (s *Server) appEvents(w http.ResponseWriter, r *http.Request, c *Caller) error {
	pods, ns, err := s.pods(r)
	if err != nil {
		return err
	}
	// A failed exec probe's output is in its event's message.
	bare, err := s.printsCredentials(r.Context(), c, r.PathValue("name"), pods)
	if err != nil {
		return err
	}
	var list corev1.EventList
	if err := s.appList(r.Context(), &list, ns); err != nil {
		return err
	}
	// A pod gone may have read a credential its app no longer declares:
	// its events' messages stay back from agents.
	live := map[string]bool{}
	for _, p := range pods {
		live[string(p.UID)] = true
	}
	out := []eventView{}
	for _, e := range list.Items {
		last := e.LastTimestamp.Time
		switch {
		case e.Series != nil && !e.Series.LastObservedTime.IsZero():
			last = e.Series.LastObservedTime.Time
		case last.IsZero() && !e.EventTime.IsZero():
			last = e.EventTime.Time
		case last.IsZero():
			last = e.CreationTimestamp.Time
		}
		count := e.Count
		if e.Series != nil {
			count = e.Series.Count
		}
		msg := e.Message
		if bare || c.Role == RoleAgent && e.InvolvedObject.Kind == "Pod" && !live[string(e.InvolvedObject.UID)] {
			msg = ""
		}
		out = append(out, eventView{Type: e.Type, Reason: e.Reason, Object: e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name,
			Message: msg, Count: count, Last: last})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last.After(out[j].Last) })
	if len(out) > 100 {
		out = out[:100]
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
