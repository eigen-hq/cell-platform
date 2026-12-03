package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// event is one line of the event stream.
type event struct {
	Type    string `json:"type"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	App     string `json:"app,omitempty"`
	Phase   string `json:"phase,omitempty"`
	Message string `json:"message,omitempty"`
}

func toEvent(e watch.Event) (event, bool) {
	ev := event{Type: string(e.Type)}
	switch o := e.Object.(type) {
	case *cellv1.App:
		ev.Kind, ev.Name, ev.App, ev.Phase = "App", o.Name, o.Name, string(o.Status.Phase)
		for _, c := range o.Status.Conditions {
			if c.Type == "Ready" {
				ev.Message = c.Message
			}
		}
	case *cellv1.ChangeRequest:
		ev.Kind, ev.Name, ev.App, ev.Phase, ev.Message = "ChangeRequest", o.Name, o.Spec.App, string(o.Status.Phase), o.Status.Message
	case *cellv1.Backup:
		ev.Kind, ev.Name, ev.App, ev.Phase, ev.Message = "Backup", o.Name, o.Spec.App, string(o.Status.Phase), o.Status.Message
	case *cellv1.Restore:
		ev.Kind, ev.Name, ev.App, ev.Phase, ev.Message = "Restore", o.Name, o.Spec.App, string(o.Status.Phase), o.Status.Message
	case *cellv1.Task:
		// Only that the task moved: what it holds is read with the rights
		// to read it (GET /v0/tasks/{name}).
		ev.Kind, ev.Name, ev.App, ev.Phase = "Task", o.Name, o.Spec.App, string(o.Status.Phase)
		if ev.Phase == "" {
			ev.Phase = string(cellv1.RunPending)
		}
	default:
		return ev, false
	}
	return ev, true
}

// grown tells open event streams that a task's transcript grew, which
// changes no Kubernetes object.
// ponytail: in-process, so only the streams of this API replica hear it
// (the API runs one, deploy/base/api.yaml); LISTEN/NOTIFY in the platform
// database when it runs more.
type grown struct {
	mu   sync.Mutex
	subs map[chan string]struct{}
}

func (g *grown) subscribe() (<-chan string, func()) {
	ch := make(chan string, 16)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.subs == nil {
		g.subs = map[chan string]struct{}{}
	}
	g.subs[ch] = struct{}{}
	return ch, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.subs, ch)
	}
}

// send never blocks: a stream that is behind misses the signal, and the
// task's next step or its end moves it again.
func (g *grown) send(task string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for ch := range g.subs {
		select {
		case ch <- task:
		default:
		}
	}
}

// events streams changes of apps, changes, backups, restores and tasks as
// server-sent events until the client goes away. A task's event says only
// that it moved (its phase, a step, its transcript). Viewers get no task
// and no message (forViewer). An agent gets only the tasks it may see
// (agentSees), read with its Agent as it is at each event: it learns of
// new work at once instead of polling.
func (s *Server) events(w http.ResponseWriter, r *http.Request, c *Caller) error {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return fmt.Errorf("streaming not supported")
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out := make(chan event)
	deliver := func(ev event) bool {
		select {
		case out <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	agent := agentOf(ctx) != nil
	// sees tells whether the caller may see the event; an agent that is
	// gone or replaced ends the stream.
	sees := func(o any) bool {
		t, isTask := o.(*cellv1.Task)
		if !agent || !isTask {
			return true
		}
		actx, err := s.withAgent(ctx, c)
		if err != nil {
			cancel()
			return false
		}
		return agentSees(actx, c, t)
	}
	var lists []client.ObjectList
	if !agent {
		lists = []client.ObjectList{&cellv1.AppList{}, &cellv1.ChangeRequestList{}, &cellv1.BackupList{}, &cellv1.RestoreList{}}
	}
	if !forViewer(c) {
		lists = append(lists, &cellv1.TaskList{})
	}
	for _, list := range lists {
		wi, err := s.Kube.Watch(ctx, list)
		if err != nil {
			return err
		}
		go func() {
			defer wi.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case e, ok := <-wi.ResultChan():
					if !ok {
						cancel() // a watch ended: end the stream, the client reconnects
						return
					}
					if ev, ok := toEvent(e); ok && sees(e.Object) {
						if forViewer(c) {
							ev.Message = "" // see forViewer
						}
						if !deliver(ev) {
							return
						}
					}
				}
			}
		}()
	}
	// People who read tasks hear of a transcript that grew, so a task page
	// shows what the agent said and what its tools answered as it happens.
	if c.Role == RoleAdmin {
		grew, done := s.grown.subscribe()
		defer done()
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case name := <-grew:
					var t cellv1.Task
					if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &t); err != nil {
						if client.IgnoreNotFound(err) == nil {
							continue // gone: its watch says so
						}
						// The signal would be lost: end the stream, the client
						// reconnects and reads the task again.
						s.log().Warn("event stream: task unread", "task", name, "error", err)
						cancel()
						return
					}
					if ev, ok := toEvent(watch.Event{Type: watch.Modified, Object: &t}); ok && !deliver(ev) {
						return
					}
				}
			}
		}()
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush() // clients wait for the headers before the first event
	bw := bufio.NewWriter(w)
	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-keepalive.C:
			_, _ = bw.WriteString(": keepalive\n\n")
		case ev := <-out:
			data, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(bw, "event: %s\ndata: %s\n\n", strings.ToLower(ev.Kind), data)
		}
		if err := bw.Flush(); err != nil {
			return nil // client gone
		}
		flusher.Flush()
	}
}
