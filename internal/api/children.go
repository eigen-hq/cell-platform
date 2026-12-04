package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// maxDepth is how many agents deep tasks nest below a person's task (E-165).
const maxDepth = 3

// maxChildren is how many child tasks one task asks for, so an agent in a
// loop does not fan out (E-165).
var maxChildren = 10

// asking serializes counting a task's children and creating one: an agent's
// parallel tool calls must not both count below the cap.
var asking sync.Mutex

// askAgent hands part of the caller's task to another of the cell's agents
// as a child task (E-165): an ask about the same app, for the same person,
// with no more rights than the agents above it. It waits up to remoteWait
// for the answer; a child still working comes back with its id, to read
// with getAgentTask. With taskId it answers that child's question instead
// (E-170).
func (s *Server) askAgent(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var body struct {
		Text     string `json:"text"`
		TaskID   string `json:"taskId"`
		Question string `json:"question"`
	}
	if err := readJSON(r, &body); err != nil {
		return err
	}
	ctx, parent := r.Context(), taskOf(r.Context())
	if parent.Name == "" {
		return errorf(http.StatusForbidden, "only an agent in a task asks another agent this way; people create a task")
	}
	if body.Question != "" && body.TaskID == "" {
		return errorf(http.StatusBadRequest, "question needs the taskId of the child task that asks it")
	}
	if body.TaskID != "" {
		// Only a question: a follow-up would restart a child a person
		// stopped, past maxChildren.
		t, err := s.reply(ctx, c, body.TaskID, body.Text, nil, func(t *cellv1.Task) error {
			if t.Spec.Parent != parent.Name || t.Spec.Agent != r.PathValue("name") {
				return errorf(http.StatusNotFound, "no task %q of agent %s asked for in this task", t.Name, r.PathValue("name"))
			}
			if t.Status.Phase != cellv1.RunWaitingForInput {
				return errorf(http.StatusConflict, "task %s asks nothing: read it with getAgentTask, or ask for a new task", t.Name)
			}
			if body.Question != questionID(t) {
				return errorf(http.StatusConflict, "task %s asks another question now: read it with getAgentTask", t.Name)
			}
			return nil
		})
		if err != nil {
			return err
		}
		affects(ctx, "task/"+t.Name)
		return s.childAnswer(w, ctx, t)
	}
	if len(parent.Ancestors) >= maxDepth {
		return errorf(http.StatusConflict, "task %s is %d agents below a person's task, the most there can be: do the work yourself", parent.Name, len(parent.Ancestors))
	}
	// The agents on this task and above it wait for the answer: asking one
	// of them could wait for a free slot forever.
	busy := append(slices.Clone(parent.Ancestors), agentOf(ctx).Name)
	var target cellv1.Agent
	if err := s.Kube.Get(ctx, client.ObjectKey{Name: r.PathValue("name")}, &target); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		var l cellv1.AgentList
		if err := s.Kube.List(ctx, &l); err != nil {
			return err
		}
		var takers []string
		for _, a := range l.Items {
			if !a.Spec.Paused && a.Spec.Takes("ask", parent.App) && !slices.Contains(busy, a.Name) {
				takers = append(takers, a.Name)
			}
		}
		return errorf(http.StatusNotFound, "no agent %q; these take this task: %s", r.PathValue("name"), strings.Join(takers, ", "))
	}
	if slices.Contains(busy, target.Name) {
		return errorf(http.StatusConflict, "agent %s works on this task or one above it: do the work yourself or ask another agent", target.Name)
	}
	if target.Spec.Paused {
		return errorf(http.StatusConflict, "agent %s is paused", target.Name)
	}
	if !target.Spec.Takes("ask", parent.App) {
		return errorf(http.StatusForbidden, "agent %s does not take ask tasks about %q", target.Name, parent.App)
	}
	t, err := s.newChild(ctx, c, parent, target.Name, body.Text)
	if err != nil {
		return err
	}
	return s.childAnswer(w, ctx, t)
}

// newChild makes a child task unless the parent has maxChildren already.
// ponytail: one API replica and a list of every task; a lease and a field
// index if either grows.
func (s *Server) newChild(ctx context.Context, c *Caller, parent taskRef, agent, text string) (*cellv1.Task, error) {
	asking.Lock()
	defer asking.Unlock()
	var all cellv1.TaskList
	if err := s.Kube.List(ctx, &all); err != nil {
		return nil, err
	}
	// A person may have stopped the parent since the call began (E-170).
	i := slices.IndexFunc(all.Items, func(x cellv1.Task) bool { return x.Name == parent.Name })
	if i < 0 || all.Items[i].Status.Phase != cellv1.RunRunning {
		return nil, errorf(http.StatusConflict, "task %s no longer runs", parent.Name)
	}
	// A call the agent made in parallel may have marked it (E-236).
	parent.Private = parent.Private || all.Items[i].IsPrivate()
	if n := len(slices.DeleteFunc(all.Items, func(x cellv1.Task) bool { return x.Spec.Parent != parent.Name })); n >= maxChildren {
		return nil, errorf(http.StatusConflict, "task %s asked for %d child tasks, the most there can be: do the rest yourself", parent.Name, n)
	}
	return s.newTask(ctx, c, createTaskRequest{Kind: "ask", App: parent.App, Input: text, Effort: parent.Effort, parent: &parent}, agent)
}

// getAgentTask reads a child task of the caller's task (E-165), waiting up
// to remoteWait while it works.
func (s *Server) getAgentTask(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	t, err := s.task(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	if t.Spec.Parent == "" || t.Spec.Parent != taskOf(r.Context()).Name || t.Spec.Agent != r.PathValue("name") {
		return errorf(http.StatusNotFound, "no task %q of agent %s asked for in this task", t.Name, r.PathValue("name"))
	}
	return s.childAnswer(w, r.Context(), t)
}

// childAnswer waits up to remoteWait for the child's run to end or ask
// back, and writes it as a RemoteRun.
func (s *Server) childAnswer(w http.ResponseWriter, ctx context.Context, t *cellv1.Task) error {
	wait, cancel := context.WithTimeout(ctx, remoteWait)
	defer cancel()
	t, err := s.awaitRun(wait, t, t.Status.Run())
	if err != nil {
		return err
	}
	v, _ := runView(t, t.Status.Run())
	run := remoteRun{ID: t.Name, State: v.Status.State}
	if run.settled() {
		run.Text = t.Status.Result
	}
	if t.Status.Phase == cellv1.RunWaitingForInput {
		run.Question = questionID(t)
	}
	writeJSON(w, http.StatusOK, run)
	return nil
}

// questionID names what a waiting task asks and when it asked, so the same
// words asked again get a new id.
func questionID(t *cellv1.Task) string {
	at := ""
	if t.Status.FinishedAt != nil {
		at = t.Status.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	return cell.NewsID(t.Status.Result + "\n" + at)
}

// ancestorsMay refuses a call that an agent above the task may not make,
// or one in a task above that such an agent no longer takes (E-165).
func (s *Server) ancestorsMay(ctx context.Context, task taskRef, method, path string) error {
	up := task.Parent
	for i := len(task.Ancestors) - 1; i >= 0; i-- {
		name := task.Ancestors[i]
		var a cellv1.Agent
		var p cellv1.Task
		for _, err := range []error{s.Kube.Get(ctx, client.ObjectKey{Name: name}, &a), s.Kube.Get(ctx, client.ObjectKey{Name: up}, &p)} {
			if apierrors.IsNotFound(err) {
				return errorf(http.StatusForbidden, "agent %s or its task %s, which asked for this one, is gone", name, up)
			} else if err != nil {
				return err
			}
		}
		if err := mayCall(&a, method, path); err != nil {
			return errorf(http.StatusForbidden, "agent %s, which asked for this task, may not call %s %s", name, method, path)
		}
		if !a.Spec.Takes(p.Spec.Kind, p.Spec.App) {
			return errorf(http.StatusForbidden, "agent %s, which asked for this task, no longer takes %s tasks about %q", name, p.Spec.Kind, p.Spec.App)
		}
		up = p.Spec.Parent
	}
	return nil
}

// allowed tells whether an allowlist of agents, such as an MCP server's,
// lets the request through: a person's, or one whose agent and every agent
// above its task are on the list (E-165).
func allowed(ctx context.Context, allows func(string) bool) bool {
	a := agentOf(ctx)
	return a == nil || allows(a.Name) && !slices.ContainsFunc(taskOf(ctx).Ancestors, func(n string) bool { return !allows(n) })
}
