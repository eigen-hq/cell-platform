package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// A2A v1.0 over JSON-RPC (E-145). Each agent of the cell that takes
// requests about the whole cell answers at /v0/agents/<name>/a2a. A
// conversation (contextId) is a task of the cell; an A2A task is one run of
// it, <task>-<n>: a follow-up to an answered task starts the next run.

// A2A says what the cell's agent cards point to; nil serves no cards.
type A2A struct {
	// URL is the API's public origin, https://api.<domain>.
	URL string
	// OpenIDConfig is the discovery document of the login whose tokens the
	// API takes.
	OpenIDConfig string
}

// JSON-RPC and A2A error codes.
const (
	rpcParse          = -32700
	rpcInvalidRequest = -32600
	rpcNoMethod       = -32601
	rpcInvalidParams  = -32602
	rpcInternal       = -32603
	a2aTaskNotFound   = -32001
	a2aNotCancelable  = -32002
	a2aNoPush         = -32003
	a2aUnsupported    = -32004
	a2aContentType    = -32005
	a2aVersion        = -32009
)

// a2aPoll is how often a SendMessage that waits looks at its run.
var a2aPoll = time.Second

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return e.Message }

func rpcErr(code int, format string, args ...any) *rpcError {
	return &rpcError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// rpcOf is err as a JSON-RPC error. An internal error keeps only its code:
// its text may name anything inside.
func (s *Server) rpcOf(r *http.Request, err error) *rpcError {
	var re *rpcError
	if errors.As(err, &re) {
		return re
	}
	var e *Error
	if errors.As(err, &e) && e.Status < 500 {
		switch e.Status {
		case http.StatusNotFound:
			return &rpcError{Code: a2aTaskNotFound, Message: e.Msg}
		case http.StatusBadRequest:
			return &rpcError{Code: rpcInvalidParams, Message: e.Msg}
		}
		return &rpcError{Code: a2aUnsupported, Message: e.Msg}
	}
	s.log().Error("a2a call failed", "path", r.URL.Path, "error", err)
	return &rpcError{Code: rpcInternal, Message: "internal error"}
}

// a2aAgent is agent name if it answers over A2A: it exists, is not being
// deleted and takes requests about the whole cell.
func (s *Server) a2aAgent(ctx context.Context, name string) (*cellv1.Agent, error) {
	var a cellv1.Agent
	err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &a)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	if err != nil || !a.DeletionTimestamp.IsZero() || !a.Spec.Takes("ask", "") {
		return nil, errorf(http.StatusNotFound, "no agent %q answers over A2A", name)
	}
	return &a, nil
}

// agentCard is the A2A card of an agent. It is public, as A2A clients read
// it to learn how to log in, so it says nothing of the agent's
// instructions, apps or tools.
func (s *Server) agentCard(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	if s.A2A == nil {
		return errorf(http.StatusNotFound, "this cell serves no agent cards")
	}
	a, err := s.a2aAgent(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":        a.Name,
		"description": "An agent of this cell. Send it a request about the cell in plain text: it answers, or asks back when it needs to.",
		"supportedInterfaces": []any{map[string]any{
			"url": s.A2A.URL + "/v0/agents/" + a.Name + "/a2a", "protocolBinding": "JSONRPC", "protocolVersion": "1.0",
		}},
		"version":            strconv.FormatInt(a.Generation, 10),
		"capabilities":       map[string]any{"streaming": false, "pushNotifications": false, "extendedAgentCard": false},
		"defaultInputModes":  []string{"text/plain"},
		"defaultOutputModes": []string{"text/plain"},
		"skills": []any{map[string]any{
			"id": "ask", "name": "Ask", "tags": []string{"cell"},
			"description": "Does what you ask about the cell with the tools an admin gave it. Changes it proposes wait for a person's approval.",
		}},
		"securitySchemes": map[string]any{"cell": map[string]any{
			"openIdConnectSecurityScheme": map[string]any{"openIdConnectUrl": s.A2A.OpenIDConfig},
		}},
		"securityRequirements": []any{map[string]any{"schemes": map[string]any{"cell": map[string]any{"list": []string{"openid", "profile"}}}}},
	})
	return nil
}

// callAgent serves the A2A JSON-RPC methods of an agent. SendMessage and
// CancelTask change the cell and are recorded as such; the reads are not.
func (s *Server) callAgent(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	answer := func(w http.ResponseWriter, result any, e *rpcError) {
		out := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if e != nil {
			out["error"] = e
		} else {
			out["result"] = result
		}
		writeJSON(w, http.StatusOK, out)
	}
	// Callers send fields this cell does not know (metadata, extensions):
	// they are left alone, not refused.
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		answer(w, nil, rpcErr(rpcParse, "request body: %v", err))
		return nil
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		answer(w, nil, rpcErr(rpcInvalidRequest, "a JSON-RPC 2.0 request needs jsonrpc 2.0 and a method"))
		return nil
	}
	if v := r.Header.Get("A2A-Version"); v != "" && v != "1.0" {
		answer(w, nil, rpcErr(a2aVersion, "this agent speaks A2A 1.0, not %s", v))
		return nil
	}
	name := r.PathValue("name")
	var call func(r *http.Request) (any, error)
	switch req.Method {
	case "SendMessage":
		// Only a message needs an agent that answers asks; a caller still
		// reads and cancels what it sent once the agent is gone or narrowed.
		a, err := s.a2aAgent(r.Context(), name)
		if err != nil {
			return err
		}
		call = func(r *http.Request) (any, error) { return s.a2aSend(r.Context(), c, a, req.Params) }
	case "CancelTask":
		call = func(r *http.Request) (any, error) { return s.a2aCancel(r.Context(), c, name, req.Params) }
	case "GetTask":
		call = func(r *http.Request) (any, error) { return s.a2aGet(r.Context(), name, req.Params) }
	case "ListTasks":
		call = func(r *http.Request) (any, error) { return s.a2aList(r.Context(), name, req.Params) }
	case "SendStreamingMessage", "SubscribeToTask":
		answer(w, nil, rpcErr(a2aUnsupported, "this agent does not stream: send the message and read the task"))
		return nil
	case "CreateTaskPushNotificationConfig", "GetTaskPushNotificationConfig", "ListTaskPushNotificationConfigs", "DeleteTaskPushNotificationConfig":
		answer(w, nil, rpcErr(a2aNoPush, "this agent sends no push notifications"))
		return nil
	case "GetExtendedAgentCard":
		// The card says it has none: an unsupported operation, not -32007.
		answer(w, nil, rpcErr(a2aUnsupported, "this agent has no extended card"))
		return nil
	default:
		answer(w, nil, rpcErr(rpcNoMethod, "no method %q", req.Method))
		return nil
	}
	run := func(w http.ResponseWriter, r *http.Request, _ *Caller) error {
		res, err := call(r)
		var e *rpcError
		if err != nil {
			e = s.rpcOf(r, err)
			actionFailed(r.Context())
			actionDetail(r.Context(), req.Method+": "+e.Message)
		} else {
			t, ok := res.(a2aTask)
			if m, isMap := res.(map[string]any); isMap {
				t, ok = m["task"].(a2aTask)
			}
			if ok {
				affects(r.Context(), "task/"+t.ContextID)
				actionDetail(r.Context(), req.Method+": "+t.ID)
			}
		}
		answer(w, res, e)
		return nil
	}
	if (req.Method == "SendMessage" || req.Method == "CancelTask") && s.Actions != nil {
		s.act(route{http.MethodPost, "/v0/agents/{name}/a2a", RoleAdmin, run}, w, r, c)
		return nil
	}
	return run(w, r, c)
}

type a2aPart struct {
	Text string `json:"text"`
}

type a2aMessage struct {
	MessageID string    `json:"messageId"`
	ContextID string    `json:"contextId,omitempty"`
	TaskID    string    `json:"taskId,omitempty"`
	Role      string    `json:"role"`
	Parts     []a2aPart `json:"parts"`
}

type a2aStatus struct {
	State     string      `json:"state"`
	Message   *a2aMessage `json:"message,omitempty"`
	Timestamp time.Time   `json:"timestamp"`
}

type a2aArtifact struct {
	ArtifactID string    `json:"artifactId"`
	Name       string    `json:"name"`
	Parts      []a2aPart `json:"parts"`
}

type a2aTask struct {
	ID        string        `json:"id"`
	ContextID string        `json:"contextId"`
	Status    a2aStatus     `json:"status"`
	Artifacts []a2aArtifact `json:"artifacts,omitempty"`
}

// runOf splits an A2A task id, <task>-<n>.
func runOf(id string) (task string, n int32, ok bool) {
	i := strings.LastIndexByte(id, '-')
	if i <= 0 {
		return "", 0, false
	}
	v, err := strconv.ParseInt(id[i+1:], 10, 32)
	return id[:i], int32(v), err == nil && v >= 1
}

// runView is run n of task t as an A2A task; false for a run t does not
// keep.
func runView(t *cellv1.Task, n int32) (a2aTask, bool) {
	phase, stopped, result := t.Status.Phase, t.Status.Stopped != nil, t.Status.Result
	// The run's state changed last at its latest event: created, replied
	// to, claimed, ended.
	at := t.CreationTimestamp.Time
	for _, ts := range []*time.Time{timePtr(t.Status.StartedAt), timePtr(t.Status.FinishedAt)} {
		if ts != nil && ts.After(at) {
			at = *ts
		}
	}
	if r := t.Status.Reply; r != nil && r.At.After(at) {
		at = r.At.Time
	}
	if n != t.Status.Run() {
		i := slices.IndexFunc(t.Status.Runs, func(r cellv1.TaskRun) bool { return r.Number == n })
		if i < 0 {
			return a2aTask{}, false
		}
		run := t.Status.Runs[i]
		phase, stopped, result = run.Phase, run.Stopped, run.Result
		if run.FinishedAt != nil {
			at = run.FinishedAt.Time
		}
	}
	id := fmt.Sprintf("%s-%d", t.Name, n)
	v := a2aTask{ID: id, ContextID: t.Name, Status: a2aStatus{Timestamp: at}}
	switch phase {
	case "", cellv1.RunPending:
		v.Status.State, result = "TASK_STATE_SUBMITTED", ""
	case cellv1.RunRunning:
		v.Status.State, result = "TASK_STATE_WORKING", ""
	case cellv1.RunWaitingForInput:
		v.Status.State = "TASK_STATE_INPUT_REQUIRED"
	case cellv1.RunSucceeded:
		v.Status.State = "TASK_STATE_COMPLETED"
		v.Artifacts = []a2aArtifact{{ArtifactID: id + "-answer", Name: "answer", Parts: []a2aPart{{result}}}}
	case cellv1.RunFailed:
		v.Status.State = "TASK_STATE_FAILED"
		if stopped {
			v.Status.State = "TASK_STATE_CANCELED"
		}
	}
	if result != "" {
		v.Status.Message = &a2aMessage{MessageID: id + "-status", ContextID: t.Name, TaskID: id, Role: "ROLE_AGENT", Parts: []a2aPart{{result}}}
	}
	return v, true
}

// a2aRun is the task and run an A2A task id names, if a caller addressed
// the task to agent; other tasks look as if they did not exist.
func (s *Server) a2aRun(ctx context.Context, agent, id string) (*cellv1.Task, int32, error) {
	if name, n, ok := runOf(id); ok {
		var t cellv1.Task
		err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &t)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, 0, err
		}
		if _, kept := runView(&t, n); err == nil && t.Spec.Agent == agent && t.Spec.Parent == "" && kept {
			return &t, n, nil
		}
	}
	return nil, 0, rpcErr(a2aTaskNotFound, "no task %q", id)
}

func a2aParams(raw json.RawMessage, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return rpcErr(rpcInvalidParams, "params: %v", err)
	}
	return nil
}

// a2aSend takes a message: a new request opens an ask task for agent a, a
// message in a context is a reply to that task (E-99), and one for a run
// that asked back answers it. Unless the caller asks for an answer at once,
// it waits until the run answers, asks back or ends.
func (s *Server) a2aSend(ctx context.Context, c *Caller, a *cellv1.Agent, raw json.RawMessage) (any, error) {
	var p struct {
		Message struct {
			MessageID string                       `json:"messageId"`
			ContextID string                       `json:"contextId"`
			TaskID    string                       `json:"taskId"`
			Parts     []map[string]json.RawMessage `json:"parts"`
		} `json:"message"`
		Configuration struct {
			ReturnImmediately bool            `json:"returnImmediately"`
			Push              json.RawMessage `json:"taskPushNotificationConfig"`
		} `json:"configuration"`
	}
	if err := a2aParams(raw, &p); err != nil {
		return nil, err
	}
	m := p.Message
	// Its task's changes wait for a person, as for an assistant (E-205).
	ext := *c
	ext.Via = ViaA2A
	c = &ext
	if m.MessageID == "" || len(m.Parts) == 0 {
		return nil, rpcErr(rpcInvalidParams, "a message needs a messageId and parts")
	}
	if len(p.Configuration.Push) > 0 && string(p.Configuration.Push) != "null" {
		return nil, rpcErr(a2aNoPush, "this agent sends no push notifications")
	}
	var texts []string
	for _, part := range m.Parts {
		var text string
		if raw, ok := part["text"]; !ok || json.Unmarshal(raw, &text) != nil {
			return nil, rpcErr(a2aContentType, "this agent takes text parts only")
		}
		texts = append(texts, text)
	}
	input := strings.Join(texts, "\n")
	if a.Spec.Paused {
		return nil, rpcErr(a2aUnsupported, "agent %s is paused", a.Name)
	}
	addressed := func(t *cellv1.Task) error {
		if t.Spec.Agent != a.Name || t.Spec.Parent != "" {
			return rpcErr(a2aTaskNotFound, "no task %q", t.Name)
		}
		return nil
	}
	var t *cellv1.Task
	var err error
	switch {
	case m.TaskID != "":
		name, n, ok := runOf(m.TaskID)
		if !ok {
			return nil, rpcErr(a2aTaskNotFound, "no task %q", m.TaskID)
		}
		if m.ContextID != "" && m.ContextID != name {
			return nil, rpcErr(rpcInvalidParams, "task %s is not in context %s", m.TaskID, m.ContextID)
		}
		t, err = s.reply(ctx, c, name, input, nil, func(t *cellv1.Task) error {
			if err := addressed(t); err != nil {
				return err
			}
			if _, kept := runView(t, n); !kept {
				return rpcErr(a2aTaskNotFound, "no task %q", m.TaskID)
			}
			if n != t.Status.Run() || t.Status.Phase != cellv1.RunWaitingForInput {
				return rpcErr(a2aUnsupported, "task %s does not wait for input: send a follow-up in its context %s", m.TaskID, name)
			}
			return nil
		})
	case m.ContextID != "":
		t, err = s.reply(ctx, c, m.ContextID, input, nil, addressed)
	default:
		t, err = s.newTask(ctx, c, createTaskRequest{Kind: "ask", Input: input}, a.Name)
	}
	if err != nil {
		return nil, err
	}
	n := t.Status.Run()
	if !p.Configuration.ReturnImmediately {
		if t, err = s.awaitRun(ctx, t, n); err != nil {
			return nil, err
		}
	}
	v, _ := runView(t, n)
	return map[string]any{"task": v}, nil
}

// awaitRun waits until run n of t answered, asked back or ended and
// returns the task as it then is. A caller who leaves gets nothing, but the
// run goes on.
func (s *Server) awaitRun(ctx context.Context, t *cellv1.Task, n int32) (*cellv1.Task, error) {
	tick := time.NewTicker(a2aPoll)
	defer tick.Stop()
	for t.Status.Run() == n && t.Status.Phase != cellv1.RunSucceeded && t.Status.Phase != cellv1.RunFailed && t.Status.Phase != cellv1.RunWaitingForInput {
		select {
		case <-ctx.Done():
			return t, nil
		case <-tick.C:
		}
		next, err := s.task(ctx, t.Name)
		if err != nil {
			if ctx.Err() != nil {
				return t, nil
			}
			return nil, err
		}
		t = next
	}
	return t, nil
}

func (s *Server) a2aGet(ctx context.Context, agent string, raw json.RawMessage) (any, error) {
	var p struct {
		ID string `json:"id"`
	}
	if err := a2aParams(raw, &p); err != nil {
		return nil, err
	}
	t, n, err := s.a2aRun(ctx, agent, p.ID)
	if err != nil {
		return nil, err
	}
	v, _ := runView(t, n)
	return v, nil
}

// a2aCancel stops the run that waits or works (E-101); an ended run is not
// cancelable.
func (s *Server) a2aCancel(ctx context.Context, c *Caller, agent string, raw json.RawMessage) (any, error) {
	var p struct {
		ID string `json:"id"`
	}
	if err := a2aParams(raw, &p); err != nil {
		return nil, err
	}
	t, n, err := s.a2aRun(ctx, agent, p.ID)
	if err != nil {
		return nil, err
	}
	t, err = s.stop(ctx, c, t.Name, func(t *cellv1.Task) error {
		if n != t.Status.Run() {
			return rpcErr(a2aNotCancelable, "task %s has ended", p.ID)
		}
		return nil
	})
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusConflict {
		return nil, rpcErr(a2aNotCancelable, "%s", e.Msg)
	}
	if err != nil {
		return nil, err
	}
	v, _ := runView(t, n)
	return v, nil
}

// a2aList lists the runs of the tasks callers addressed to agent, the
// latest change first. A page token is the place after the last run of the
// page: runs that change or come between pages do not shift the next page.
func (s *Server) a2aList(ctx context.Context, agent string, raw json.RawMessage) (any, error) {
	var p struct {
		ContextID        string     `json:"contextId"`
		Status           string     `json:"status"`
		PageSize         int        `json:"pageSize"`
		PageToken        string     `json:"pageToken"`
		After            *time.Time `json:"statusTimestampAfter"`
		IncludeArtifacts bool       `json:"includeArtifacts"`
	}
	if err := a2aParams(raw, &p); err != nil {
		return nil, err
	}
	if p.PageSize == 0 {
		p.PageSize = 50
	}
	if p.PageSize < 1 || p.PageSize > 100 {
		return nil, rpcErr(rpcInvalidParams, "pageSize must be from 1 to 100")
	}
	var after *a2aTask
	if p.PageToken != "" {
		at, id, ok := strings.Cut(p.PageToken, "/")
		ns, err := strconv.ParseInt(at, 10, 64)
		if !ok || err != nil {
			return nil, rpcErr(rpcInvalidParams, "no page %q", p.PageToken)
		}
		after = &a2aTask{ID: id, Status: a2aStatus{Timestamp: time.Unix(0, ns)}}
	}
	var list cellv1.TaskList
	if err := s.Kube.List(ctx, &list); err != nil {
		return nil, err
	}
	all := []a2aTask{}
	for i := range list.Items {
		t := &list.Items[i]
		if t.Spec.Agent != agent || t.Spec.Parent != "" || p.ContextID != "" && t.Name != p.ContextID {
			continue
		}
		for n := t.Status.Run(); n >= 1; n-- {
			v, kept := runView(t, n)
			if !kept {
				break
			}
			if p.Status != "" && v.Status.State != p.Status || p.After != nil && v.Status.Timestamp.Before(*p.After) {
				continue
			}
			if !p.IncludeArtifacts {
				v.Artifacts = nil
			}
			all = append(all, v)
		}
	}
	// The latest change first; runs that changed at the same time by id.
	before := func(a, b a2aTask) bool {
		if !a.Status.Timestamp.Equal(b.Status.Timestamp) {
			return a.Status.Timestamp.After(b.Status.Timestamp)
		}
		return a.ID < b.ID
	}
	sort.Slice(all, func(i, j int) bool { return before(all[i], all[j]) })
	start := 0
	if after != nil {
		start = sort.Search(len(all), func(i int) bool { return before(*after, all[i]) })
	}
	page, next := all[start:min(start+p.PageSize, len(all))], ""
	if start+len(page) < len(all) {
		last := page[len(page)-1]
		next = strconv.FormatInt(last.Status.Timestamp.UnixNano(), 10) + "/" + last.ID
	}
	return map[string]any{"tasks": page, "nextPageToken": next, "pageSize": p.PageSize, "totalSize": len(all)}, nil
}
