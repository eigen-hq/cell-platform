package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/watch"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// agEvent is one event of a task's live stream (E-246), in the
// vocabulary of AG-UI (https://docs.ag-ui.com/concepts/events): the run,
// its steps, and what the agent says and thinks in the turn in flight.
type agEvent struct {
	Type      string     `json:"type"`
	ThreadID  string     `json:"threadId,omitempty"`
	RunID     string     `json:"runId,omitempty"`
	MessageID string     `json:"messageId,omitempty"`
	Role      string     `json:"role,omitempty"`
	Delta     string     `json:"delta,omitempty"`
	StepName  string     `json:"stepName,omitempty"`
	Message   string     `json:"message,omitempty"`
	Outcome   *agOutcome `json:"outcome,omitempty"`
}

// agOutcome says that a run stopped to wait for a person.
type agOutcome struct {
	Type       string        `json:"type"`
	Interrupts []agInterrupt `json:"interrupts"`
}

type agInterrupt struct {
	ID      string `json:"id"`
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
}

// agRun is the event of task's phase; none for a task that waits to run.
func agRun(t *cellv1.Task) (agEvent, bool) {
	e := agEvent{ThreadID: t.Name, RunID: fmt.Sprintf("%s-%d", t.Name, t.Status.Run())}
	switch t.Status.Phase {
	case cellv1.RunRunning:
		e.Type = "RUN_STARTED"
	case cellv1.RunWaitingForInput:
		e.Type = "RUN_FINISHED"
		e.Outcome = &agOutcome{Type: "interrupt", Interrupts: []agInterrupt{{ID: e.RunID, Reason: "input", Message: t.Status.Result}}}
	case cellv1.RunFailed:
		e = agEvent{Type: "RUN_ERROR", Message: t.Status.Result}
	case cellv1.RunSucceeded, cellv1.RunCompleted, cellv1.RunRolledBack, cellv1.RunRejected:
		e.Type = "RUN_FINISHED"
	default:
		return e, false
	}
	return e, true
}

// maxLive bounds what a turn in flight keeps of its text and of its
// reasoning: past it, the rest shows once the turn goes in.
const maxLive = maxItemSize

// turns holds, by task UID, what the agents of running tasks do right now:
// the text and reasoning of the turn in flight and the steps not yet
// answered. It goes to the task's stream only, never into the transcript,
// the Task or /v0/events (E-246).
// ponytail: in-process, like grown: the one API replica hears every agent;
// LISTEN/NOTIFY in the platform database when it runs more.
type turns struct {
	mu    sync.Mutex
	tasks map[string]*turn
}

type turn struct {
	id, text, reasoning string
	steps               map[int]string
	subs                map[chan agEvent]struct{}
	at                  time.Time
}

// of is task uid's entry, made if missing. Callers hold mu.
func (l *turns) of(uid string) *turn {
	if l.tasks == nil {
		l.tasks = map[string]*turn{}
	}
	f := l.tasks[uid]
	if f == nil {
		f = &turn{steps: map[int]string{}, subs: map[chan agEvent]struct{}{}}
		l.tasks[uid] = f
	}
	f.at = time.Now()
	return f
}

// send passes events to the streams of f and drops what nobody needs any
// more. A stream that is behind is closed: it reconnects and is replayed
// the turn, while a dropped delta would garble it. Callers hold mu.
func (l *turns) send(uid string, f *turn, events ...agEvent) {
	for ch := range f.subs {
		for _, e := range events {
			select {
			case ch <- e:
				continue
			default:
			}
			delete(f.subs, ch)
			close(ch)
			break
		}
	}
	if len(f.subs) == 0 && len(f.steps) == 0 && f.id == "" {
		delete(l.tasks, uid)
	}
}

// end closes the messages of the turn in flight.
func (f *turn) end() []agEvent {
	var out []agEvent
	if f.reasoning != "" {
		out = append(out, agEvent{Type: "REASONING_MESSAGE_END", MessageID: f.id + "-reasoning"})
	}
	if f.text != "" {
		out = append(out, agEvent{Type: "TEXT_MESSAGE_END", MessageID: f.id})
	}
	f.id, f.text, f.reasoning = "", "", ""
	return out
}

// say adds what the agent of task uid said and thought in turn id since
// its last post. A new id ends the turn before it: a turn the model
// started again (Model.post) shows from its start.
func (l *turns) say(uid, id, text, reasoning string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Entries of agents that stopped mid-turn go after a while.
	for k, f := range l.tasks {
		if len(f.subs) == 0 && time.Since(f.at) > 15*time.Minute {
			delete(l.tasks, k)
		}
	}
	f := l.of(uid)
	var out []agEvent
	if id != f.id {
		out = f.end()
		f.id = id
	}
	if reasoning = clip(f.reasoning, reasoning); reasoning != "" {
		if f.reasoning == "" {
			out = append(out, agEvent{Type: "REASONING_MESSAGE_START", MessageID: id + "-reasoning", Role: "reasoning"})
		}
		f.reasoning += reasoning
		out = append(out, agEvent{Type: "REASONING_MESSAGE_CONTENT", MessageID: id + "-reasoning", Delta: reasoning})
	}
	if text = clip(f.text, text); text != "" {
		if f.text == "" {
			out = append(out, agEvent{Type: "TEXT_MESSAGE_START", MessageID: id, Role: "assistant"})
		}
		f.text += text
		out = append(out, agEvent{Type: "TEXT_MESSAGE_CONTENT", MessageID: id, Delta: text})
	}
	l.send(uid, f, out...)
}

// clip is what of more fits after have within maxLive.
func clip(have, more string) string {
	if len(have)+len(more) > maxLive {
		return ""
	}
	return more
}

// grew ends the turn in flight of task uid: its transcript grew, and what
// went in shows there.
func (l *turns) grew(uid string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if f := l.tasks[uid]; f != nil {
		l.send(uid, f, f.end()...)
	}
}

// step tells that step n of task uid, call, runs.
func (l *turns) step(uid string, n int, call string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.of(uid)
	f.steps[n] = call
	l.send(uid, f, agEvent{Type: "STEP_STARTED", StepName: call})
}

// stepDone tells that step n of task uid has its answer.
func (l *turns) stepDone(uid string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.tasks[uid]
	if f == nil {
		return
	}
	call, ok := f.steps[n]
	if !ok {
		return
	}
	delete(f.steps, n)
	l.send(uid, f, agEvent{Type: "STEP_FINISHED", StepName: call})
}

// subscribe follows task uid: what runs and is said now, then what comes.
// The channel closes when the stream falls behind.
func (l *turns) subscribe(uid string) (<-chan agEvent, []agEvent, func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.of(uid)
	var now []agEvent
	for _, n := range slices.Sorted(maps.Keys(f.steps)) {
		now = append(now, agEvent{Type: "STEP_STARTED", StepName: f.steps[n]})
	}
	if f.reasoning != "" {
		now = append(now, agEvent{Type: "REASONING_MESSAGE_START", MessageID: f.id + "-reasoning", Role: "reasoning"},
			agEvent{Type: "REASONING_MESSAGE_CONTENT", MessageID: f.id + "-reasoning", Delta: f.reasoning})
	}
	if f.text != "" {
		now = append(now, agEvent{Type: "TEXT_MESSAGE_START", MessageID: f.id, Role: "assistant"},
			agEvent{Type: "TEXT_MESSAGE_CONTENT", MessageID: f.id, Delta: f.text})
	}
	ch := make(chan agEvent, 256)
	f.subs[ch] = struct{}{}
	return ch, now, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if f := l.tasks[uid]; f != nil {
			if _, ok := f.subs[ch]; ok {
				delete(f.subs, ch)
				l.send(uid, f)
			}
		}
	}
}

type progressRequest struct {
	// Message names the turn; Text and Reasoning are what it said and
	// thought since the last post.
	Message   string `json:"message"`
	Text      string `json:"text"`
	Reasoning string `json:"reasoning"`
}

// postProgress takes what the agent of a running task said and thought in
// its turn since its last post, for the task's stream (E-246). It is no
// step and goes nowhere else: the turn goes into the transcript once it
// ends.
func (s *Server) postProgress(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var req progressRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.Message == "" || len(req.Message) > 64 {
		return errorf(http.StatusBadRequest, "message names the turn in 1 to 64 characters")
	}
	t, err := s.task(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	if t.Status.Phase != cellv1.RunRunning || t.Status.Assignee != c.Username {
		return errorf(http.StatusConflict, "task %s is not running for you (phase %s, assignee %q)", t.Name, t.Status.Phase, t.Status.Assignee)
	}
	if err := superseded(r, t); err != nil {
		return err
	}
	uid, err := transcriptOf(t)
	if err != nil {
		return err
	}
	s.turns.say(uid, req.Message, req.Text, req.Reasoning)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// taskStream streams what the agent of a task does as it happens (E-246),
// as AG-UI events: the run as its phase changes, each step while it runs,
// and the text and reasoning of the model's turn as it comes. A reader
// that connects mid-turn gets the turn so far first. A turn ends when the
// transcript grows: read it there. For whoever may read the transcript.
func (s *Server) taskStream(w http.ResponseWriter, r *http.Request, c *Caller) error {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return fmt.Errorf("streaming not supported")
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// Watched before it is read, so no change in between is lost.
	wi, err := s.Kube.Watch(ctx, &cellv1.TaskList{})
	if err != nil {
		return err
	}
	defer wi.Stop()
	t, err := s.task(ctx, r.PathValue("name"))
	if err != nil {
		return err
	}
	if agentOf(ctx) != nil && t.Status.Assignee != c.Username {
		return errorf(http.StatusForbidden, "an agent reads only the transcripts of its own tasks")
	}
	uid, err := transcriptOf(t)
	if err != nil {
		return err
	}
	said, now, done := s.turns.subscribe(uid)
	defer done()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	bw := bufio.NewWriter(w)
	write := func(e agEvent) {
		data, _ := json.Marshal(e)
		_, _ = fmt.Fprintf(bw, "data: %s\n\n", data)
	}
	var phase cellv1.RunPhase
	ran := func(t *cellv1.Task) {
		if t.Status.Phase != phase {
			phase = t.Status.Phase
			if e, ok := agRun(t); ok {
				write(e)
			}
		}
	}
	ran(t)
	if phase == cellv1.RunRunning {
		for _, e := range now {
			write(e)
		}
	}
	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()
	for {
		if err := bw.Flush(); err != nil {
			return nil // client gone
		}
		flusher.Flush()
		select {
		case <-ctx.Done():
			return nil
		case <-keepalive.C:
			_, _ = bw.WriteString(": keepalive\n\n")
		case e, ok := <-said:
			if !ok {
				return nil // behind: the client reconnects
			}
			write(e)
		case e, ok := <-wi.ResultChan():
			if !ok {
				return nil // the watch ended: the client reconnects
			}
			if o, isTask := e.Object.(*cellv1.Task); isTask && o.UID == t.UID {
				if e.Type == watch.Deleted {
					return nil
				}
				ran(o)
			}
		}
	}
}
