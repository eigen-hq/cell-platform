package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// An agent hands part of its task to another agent (E-165): the child is
// about the same app, for the same person, and has no more rights than the
// agents above it; tasks nest at most maxDepth deep.
func TestAskAgent(t *testing.T) {
	// Agent narrow takes the task but may call only askAgent, getApp and
	// getAgentTask; Agent wide may call everything.
	narrow := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "narrow", UID: "narrow-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"ask", "diagnose"}, Apps: []string{"*"}, Tools: []string{"askAgent", "getAgentTask", "getApp"}}}
	wide := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "wide", UID: "wide-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"ask"}, Apps: []string{"*"}, Tools: []string{"*"}}}
	parent := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "parent"},
		Spec:   cellv1.TaskSpec{Kind: "ask", App: "notes", Effort: "low", Requester: cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}},
		Status: cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: "cell-agent-narrow.narrow-1", For: RoleAdmin, Private: true}}
	h := newHarness(t, installed("notes", "oidc"), narrow, wide, parent)
	wait0, poll0 := remoteWait, a2aPoll
	t.Cleanup(func() { remoteWait, a2aPoll = wait0, poll0 })
	remoteWait, a2aPoll = 50*time.Millisecond, 5*time.Millisecond

	h.agentTask = "parent"
	if code, body := h.do("POST", "/v0/agents/nobody/messages", "agent-narrow", map[string]any{"text": "help"}); code != http.StatusNotFound {
		t.Fatalf("unknown agent: %d %v", code, body)
	}
	h.call = "7"
	code, body := h.do("POST", "/v0/agents/wide/messages", "agent-narrow", map[string]any{"text": "Why is notes slow?"})
	if code != http.StatusOK || field(body, "state") != "TASK_STATE_SUBMITTED" {
		t.Fatalf("ask: %d %v", code, body)
	}
	name, _ := field(body, "id").(string)
	// The same call again, after the agent restarted, names the child it
	// made instead of asking twice (E-184).
	if code, body := h.do("POST", "/v0/agents/wide/messages", "agent-narrow", map[string]any{"text": "Why is notes slow?"}); code != http.StatusConflict ||
		!strings.Contains(fmt.Sprint(field(body, "error")), "it asked agent wide for task "+name+": read it with getAgentTask") {
		t.Fatalf("ask again: %d %v", code, body)
	}
	h.call = ""
	var child cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: name}, &child); err != nil {
		t.Fatal(err)
	}
	if s := child.Spec; s.Kind != "ask" || s.App != "notes" || s.Agent != "wide" || s.Parent != "parent" || s.Effort != "low" ||
		s.Requester != (cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}) || !slices.Equal(s.Ancestors, []string{"narrow"}) {
		t.Fatalf("child spec: %+v", s)
	}
	// Its input may hold what the parent read: it runs under the parent's
	// role (E-234).
	if got := ranUnder(&child); got != RoleAdmin {
		t.Errorf("the child runs under %q", got)
	}
	// And it read what only the requester reads (E-235).
	if !child.IsPrivate() {
		t.Error("the child of a private task is not private")
	}

	// Wide works in the child: it may not call what narrow may not.
	child.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: "cell-agent-wide.wide-1"}
	if err := h.kube.Status().Update(context.Background(), &child); err != nil {
		t.Fatal(err)
	}
	h.agentTask = name
	if code, _ := h.do("GET", "/v0/apps/notes", "agent-wide", nil); code != http.StatusOK {
		t.Errorf("getApp in the child: %d", code)
	}
	if code, body := h.do("GET", "/v0/apps/notes/pods", "agent-wide", nil); code != http.StatusForbidden {
		t.Errorf("listPods, which narrow may not call, in the child: %d %v", code, body)
	}
	// Nor reach an outside agent that only wide may ask.
	outside := &cellv1.RemoteAgent{ObjectMeta: metav1.ObjectMeta{Name: "outside"}, Spec: cellv1.RemoteAgentSpec{URL: "https://outside.example/a2a", Agents: []string{"wide"}}}
	if err := h.kube.Create(context.Background(), outside); err != nil {
		t.Fatal(err)
	}
	narrow.Spec.Tools = append(narrow.Spec.Tools, "listRemoteAgents")
	if err := h.kube.Update(context.Background(), narrow); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("GET", "/v0/remote-agents", "agent-wide", nil); code != http.StatusOK || len(body.([]any)) != 0 {
		t.Errorf("remote agents narrow may not ask, in the child: %d %v", code, body)
	}
	// An ancestor that no longer takes its own task's kind stops the child,
	// though it still takes another kind about the app.
	narrow.Spec.Kinds = []string{"diagnose"}
	if err := h.kube.Update(context.Background(), narrow); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("GET", "/v0/apps/notes", "agent-wide", nil); code != http.StatusForbidden {
		t.Errorf("getApp after narrow lost ask tasks: %d %v", code, body)
	}
	narrow.Spec.Kinds = []string{"ask", "diagnose"}
	if err := h.kube.Update(context.Background(), narrow); err != nil {
		t.Fatal(err)
	}

	// The parent reads the child's answer; another task does not see it.
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: name}, &child); err != nil {
		t.Fatal(err)
	}
	child.Status.Phase, child.Status.Result = cellv1.RunSucceeded, "The disk is full."
	if err := h.kube.Status().Update(context.Background(), &child); err != nil {
		t.Fatal(err)
	}
	h.agentTask = "parent"
	if code, body := h.do("GET", "/v0/agents/wide/tasks/"+name, "agent-narrow", nil); code != http.StatusOK ||
		field(body, "state") != "TASK_STATE_COMPLETED" || field(body, "text") != "The disk is full." {
		t.Errorf("read the child: %d %v", code, body)
	}
	h.agentTask = agentWork
	if code, _ := h.do("GET", "/v0/agents/wide/tasks/"+name, "agent", nil); code != http.StatusNotFound {
		t.Errorf("another task reads the child: %d", code)
	}

	// An agent does not ask itself or one above it: that one waits.
	h.agentTask = name
	if code, body := h.do("POST", "/v0/agents/narrow/messages", "agent-wide", map[string]any{"text": "back"}); code != http.StatusConflict {
		t.Errorf("ask an agent above: %d %v", code, body)
	}

	// One task asks for at most maxChildren children.
	max0 := maxChildren
	maxChildren = 1
	h.agentTask = "parent"
	if code, body := h.do("POST", "/v0/agents/wide/messages", "agent-narrow", map[string]any{"text": "more"}); code != http.StatusConflict {
		t.Errorf("one child too many: %d %v", code, body)
	}
	// Parallel asks do not overrun it: two more fit, the others wait.
	maxChildren = 3
	var wg sync.WaitGroup
	var ok atomic.Int32
	for range 4 {
		wg.Go(func() {
			if code, _ := h.do("POST", "/v0/agents/wide/messages", "agent-narrow", map[string]any{"text": "more"}); code == http.StatusOK {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 2 {
		t.Errorf("parallel asks made %d children, want 2", ok.Load())
	}
	maxChildren = max0

	// Tasks nest at most maxDepth agents deep.
	// Two more tasks below the child make a chain three agents deep.
	var deep *cellv1.Task
	for i, up := range []string{name, "deep-1"} {
		deep = &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: []string{"deep-1", "deep-2"}[i]},
			Spec: cellv1.TaskSpec{Kind: "ask", App: "notes", Agent: "wide", Requester: cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"},
				Parent: up, Ancestors: []string{"narrow", "wide", "wide"}[:2+i]}}
		if err := h.kube.Create(context.Background(), deep); err != nil {
			t.Fatal(err)
		}
	}
	deep.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: "cell-agent-wide.wide-1"}
	if err := h.kube.Status().Update(context.Background(), deep); err != nil {
		t.Fatal(err)
	}
	h.agentTask = deep.Name
	if code, body := h.do("POST", "/v0/agents/wide/messages", "agent-wide", map[string]any{"text": "deeper"}); code != http.StatusConflict {
		t.Errorf("too deep: %d %v", code, body)
	}
}

// Stopping a task stops the tasks it asked for, down to the last; the
// parent answers a child that asks back (E-170).
func TestChildStopAndAnswer(t *testing.T) {
	narrow := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "narrow", UID: "narrow-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"ask"}, Apps: []string{"*"}, Tools: []string{"askAgent", "getAgentTask", "getApp"}}}
	wide := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "wide", UID: "wide-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"ask"}, Apps: []string{"*"}, Tools: []string{"*"}}}
	task := func(name, parent string, phase cellv1.RunPhase, assignee string) *cellv1.Task {
		return &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("u-" + name)},
			Spec:   cellv1.TaskSpec{Kind: "ask", App: "notes", Agent: "wide", Parent: parent, Requester: cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}},
			Status: cellv1.TaskStatus{Phase: phase, Assignee: assignee}}
	}
	parent := task("parent", "", cellv1.RunRunning, "cell-agent-narrow.narrow-1")
	parent.Spec.Agent = ""
	asks := task("asks", "parent", cellv1.RunWaitingForInput, "cell-agent-wide.wide-1")
	asks.Status.Result = "Which disk?"
	asks.Status.Proposal = &cellv1.TaskProposal{Operation: "setMail", Values: "{}", Step: 1}
	below := task("below", "asks", cellv1.RunRunning, "cell-agent-wide.wide-1")
	done := task("done", "parent", cellv1.RunSucceeded, "cell-agent-wide.wide-1")
	other := task("other", "elsewhere", cellv1.RunWaitingForInput, "cell-agent-wide.wide-1")
	h := newHarness(t, installed("notes", "oidc"), narrow, wide, parent, asks, below, done, other)
	mem := &store.Memory{}
	h.server.Transcripts = mem
	msg := json.RawMessage(`{"type":"message","role":"assistant","parts":[{"mediaType":"text/plain","text":"Which disk?"}]}`)
	for _, x := range []string{"asks", "done", "other"} {
		if err := mem.Append(t.Context(), "u-"+x, 0, []json.RawMessage{msg}); err != nil {
			t.Fatal(err)
		}
	}
	wait0, poll0 := remoteWait, a2aPoll
	t.Cleanup(func() { remoteWait, a2aPoll = wait0, poll0 })
	remoteWait, a2aPoll = 50*time.Millisecond, 5*time.Millisecond
	get := func(name string) *cellv1.Task {
		t.Helper()
		var x cellv1.Task
		if err := h.kube.Get(t.Context(), client.ObjectKey{Name: name}, &x); err != nil {
			t.Fatal(err)
		}
		return &x
	}

	h.agentTask = "parent"
	code, body := h.do("GET", "/v0/agents/wide/tasks/asks", "agent-narrow", nil)
	q, _ := field(body, "question").(string)
	if code != http.StatusOK || field(body, "state") != "TASK_STATE_INPUT_REQUIRED" || field(body, "text") != "Which disk?" || q == "" {
		t.Fatalf("the child's question: %d %v", code, body)
	}
	for _, tc := range []struct {
		agent, task, question string
		code                  int
	}{
		{"wide", "other", q, http.StatusNotFound},   // another task's child
		{"narrow", "asks", q, http.StatusNotFound},  // of another agent
		{"wide", "nothing", q, http.StatusNotFound}, // no such task
		{"wide", "done", q, http.StatusConflict},    // asks nothing
		{"wide", "", q, http.StatusBadRequest},      // an answer to no task
		{"wide", "asks", "0", http.StatusConflict},  // asks another question now
		{"wide", "asks", q, http.StatusOK},          // the answer
		{"wide", "asks", q, http.StatusConflict},    // asks nothing any more
	} {
		if code, body := h.do("POST", "/v0/agents/"+tc.agent+"/messages", "agent-narrow",
			map[string]any{"text": "The second disk.", "taskId": tc.task, "question": tc.question}); code != tc.code {
			t.Errorf("answer %s of %s: %d %v", tc.task, tc.agent, code, body)
		}
	}
	if x := get("asks"); x.Status.Phase != cellv1.RunPending || x.Status.Reply == nil ||
		x.Status.Reply.Text != "The second disk." || x.Status.Reply.By != "cell-agent-narrow.narrow-1" || x.Status.Proposal == nil {
		t.Errorf("answered child: %+v", x.Status)
	}
	// It asks the same words again: the old id answers nothing.
	again := get("asks")
	again.Status.Phase, again.Status.FinishedAt = cellv1.RunWaitingForInput, &metav1.Time{Time: time.Now().Add(time.Minute)}
	if err := h.kube.Status().Update(t.Context(), again); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("POST", "/v0/agents/wide/messages", "agent-narrow",
		map[string]any{"text": "The second disk.", "taskId": "asks", "question": q}); code != http.StatusConflict {
		t.Errorf("an answer to the question asked before: %d %v", code, body)
	}

	// A person stops the parent: its children and theirs stop with it.
	if code, body := h.do("POST", "/v0/tasks/parent/stop", "admin", nil); code != http.StatusOK {
		t.Fatalf("stop: %d %v", code, body)
	}
	for name, want := range map[string]cellv1.RunPhase{"parent": cellv1.RunFailed, "asks": cellv1.RunFailed, "below": cellv1.RunFailed,
		"done": cellv1.RunSucceeded, "other": cellv1.RunWaitingForInput} {
		if x := get(name); x.Status.Phase != want || (want == cellv1.RunFailed) != (x.Status.Stopped != nil) {
			t.Errorf("%s after the stop: %s, stopped %v", name, x.Status.Phase, x.Status.Stopped)
		}
	}
	h.agentTask = "below"
	if code, _ := h.do("GET", "/v0/apps/notes", "agent-wide", nil); code != http.StatusConflict {
		t.Errorf("an agent in a stopped grandchild: %d", code)
	}
}
