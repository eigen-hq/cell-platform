package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// TaskHeader names the task an agent's call belongs to. Agents work only
// in tasks: the API records each of their calls as a step of the task
// before it serves the call, so every agent step is in the change log.
const TaskHeader = "X-Cell-Task"

// StepHeader answers an agent's call with the number of the step the API
// recorded it as (from 1), also when it refuses the call: the agent's
// answer names the steps that show what it found (E-100).
const StepHeader = "X-Cell-Step"

// CallHeader names an agent's change call by its place in the task's
// transcript (E-184): the API records it with the step and refuses the
// same name again, so an agent that restarts does not change twice.
const CallHeader = "X-Cell-Call"

// AttemptHeader carries the claim an agent process runs a task under
// (E-184): once a restarted process takes the run up again, the calls of
// the one before are refused.
const AttemptHeader = "X-Cell-Attempt"

// superseded refuses a call of an agent process whose run its restarted
// successor took up again (E-184).
func superseded(r *http.Request, t *cellv1.Task) error {
	if t.Status.From != nil && r.Header.Get(AttemptHeader) != strconv.Itoa(int(t.Status.Attempts)) {
		return errorf(http.StatusConflict, "task %s was taken up again by a newer run of its agent", t.Name)
	}
	return nil
}

// maxResumes is how often an agent takes a run up again after it
// restarted, before the run fails (E-184).
const maxResumes = 3

const maxSteps = cellv1.MaxSteps

// taskFree are the calls an agent makes outside a task: finding, claiming
// and finishing tasks, hearing of new ones, recording their transcripts
// and what the model says as it comes, and whether there is a model to
// work with.
var taskFree = map[string]bool{
	"GET /v0/whoami": true, "GET /v0/tasks": true, "GET /v0/tasks/{name}": true, "GET /v0/events": true,
	"POST /v0/tasks/{name}/claim": true, "POST /v0/tasks/{name}/finish": true,
	"GET /v0/tasks/{name}/items": true, "POST /v0/tasks/{name}/items": true, "GET /v0/tasks/{name}/attachments/{id}": true,
	"GET /v0/tasks/{name}/stream": true, "POST /v0/tasks/{name}/progress": true,
}

// freeOfTask tells whether an agent's call is outside a task. Its runtime
// reads the model provider without one; as a tool in a task, getModels is
// a step like any other (E-202).
func freeOfTask(r *http.Request, call string) bool {
	return taskFree[call] || call == "GET /v0/models" && r.Header.Get(TaskHeader) == ""
}

type taskKey struct{}

// taskRef is the task an agent's request works in, and the request's step.
type taskRef struct {
	Name, Kind, App string
	Step            int
	Requester       cellv1.Requester
	// Parent and Ancestors are the task that asked for this one and the
	// agents above it (E-165).
	Parent    string
	Ancestors []string
	Effort    string
	// For is the role the task ran under (E-234); Private says it read
	// what only its requester reads (E-236).
	For     string
	Private bool
	// At is when the step was recorded, to the second as it is stored.
	At time.Time
	// Key names the step's call in the run (E-184); Ran says how the call
	// of that key already ran, for an app tool that may only read.
	Key, Ran string
	// UID keys the task's steps and transcript.
	UID string
}

// callAnnotation names, on a child task, the key of the call that asked for
// it, so that call, run again after a restart, finds it (E-184).
var callAnnotation = cellv1.GroupVersion.Group + "/call"

// assistantAnnotation tells whether a person's assistant (E-141) or an
// outside agent (A2A) opened or answered a task: neither may approve, and
// what it read may steer its text, so its agent's changes wait for a
// person (E-205).
var assistantAnnotation = cellv1.AnnotationAssistant

// viaAssistant tells whether a person's assistant or an outside agent
// opened or answered task name or a task above it. A task above that is gone, or that predates the
// mark, counts as one.
func (s *Server) viaAssistant(ctx context.Context, name string) (bool, error) {
	for name != "" {
		var t cellv1.Task
		if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &t); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}
		if t.Annotations[assistantAnnotation] != "false" {
			return true, nil
		}
		name = t.Spec.Parent
	}
	return false, nil
}

// taskOf is the task the request's agent works in (zero for people).
func taskOf(ctx context.Context) taskRef {
	ref, _ := ctx.Value(taskKey{}).(taskRef)
	return ref
}

// inTask records an agent's call as a step of the task it names and
// returns the request's context with the task. A call that cannot be
// recorded is refused.
func (s *Server) inTask(r *http.Request, c *Caller) (context.Context, error) {
	name := r.Header.Get(TaskHeader)
	if name == "" {
		return nil, errorf(http.StatusBadRequest, "an agent works in a task: name it in header %s", TaskHeader)
	}
	call := r.Method + " " + r.URL.RequestURI()
	if len(call) > 1024 {
		call = call[:1024]
	}
	// A read repeats freely; an agent calls only read-only tools of an
	// outside MCP server.
	key := r.Header.Get(CallHeader)
	if r.Method == http.MethodGet || r.Pattern == "POST /v0/mcp-servers/{name}/tools/{tool}" {
		key = ""
	}
	if len(key) > 64 {
		return nil, errorf(http.StatusBadRequest, "header %s has at most 64 characters", CallHeader)
	}
	ts, err := s.transcripts()
	if err != nil {
		return nil, err
	}
	// A claim that takes the run up again holds the same lock: a call of
	// the run's older process is recorded before that claim or refused
	// after it (E-184).
	appending.Lock()
	defer appending.Unlock()
	t, err := s.task(r.Context(), name)
	if err != nil {
		return nil, err
	}
	ref := taskRef{Name: t.Name, Kind: t.Spec.Kind, App: t.Spec.App, Requester: t.Spec.Requester, Parent: t.Spec.Parent, Ancestors: t.Spec.Ancestors, Effort: t.Spec.Effort, For: ranUnder(t), Private: t.IsPrivate()}
	if t.Status.Phase != cellv1.RunRunning || t.Status.Assignee != c.Username {
		return nil, errorf(http.StatusConflict, "task %s is not running for you (phase %s, assignee %q)", name, t.Status.Phase, t.Status.Assignee)
	}
	if err := superseded(r, t); err != nil {
		return nil, err
	}
	if ref.UID, err = transcriptOf(t); err != nil {
		return nil, err
	}
	ref.At = s.now().Truncate(time.Second)
	// Only the app knows whether its tool reads: callAppTool decides.
	appTool := r.Pattern == "POST /v0/apps/{name}/tools/{tool}"
	n, prior, err := ts.AddStep(r.Context(), ref.UID, store.Step{Run: t.Status.Run(), At: ref.At, Call: call, Key: key}, maxSteps, appTool)
	if errors.Is(err, store.ErrRunFull) {
		return nil, errorf(http.StatusConflict, "task %s has %d steps in this run, the most a run can have: finish it", name, maxSteps)
	}
	if err != nil && !errors.Is(err, store.ErrStepRan) {
		return nil, err
	}
	if prior != nil {
		ran := fmt.Sprintf("HTTP %d", prior.Code)
		if c := prior.Code; c == 0 || c >= 500 {
			ran = "its answer is unknown: it may or may not have run"
		}
		var all cellv1.TaskList
		if err := s.Kube.List(r.Context(), &all); err != nil {
			return nil, err
		}
		for _, x := range all.Items {
			if x.Spec.Parent == t.Name && x.Annotations[callAnnotation] == key {
				ran += fmt.Sprintf("; it asked agent %s for task %s: read it with getAgentTask", x.Spec.Agent, x.Name)
			}
		}
		if s.Actions != nil {
			found, err := s.Actions.Actions(r.Context(), store.ActionFilter{Task: t.Name, Target: "call/" + key, Limit: 1})
			if err != nil {
				return nil, err
			}
			for _, a := range found {
				for _, tg := range a.Targets {
					if ra, id, ok := fromTarget("remote-task", tg); ok {
						ran += fmt.Sprintf("; it started remote task %s of agent %s: read it with getRemoteTask", id, ra)
					}
				}
			}
		}
		ran = fmt.Sprintf("this call already ran as step %d (%s) before the agent restarted: check what it did before you call it again", prior.N, ran)
		if !appTool {
			return nil, errorf(http.StatusConflict, "%s", ran)
		}
		ref.Ran = ran
	}
	ref.Step, ref.Key = n, key
	s.grown.send(t.Name)
	s.turns.step(ref.UID, n, call)
	return context.WithValue(r.Context(), taskKey{}, ref), nil
}

// answered records the status the API answered a step with, so an answer
// shows only readings that succeeded (E-126).
func (s *Server) answered(ctx context.Context, sw *statusWriter) {
	ref := taskOf(ctx)
	// A handler that writes nothing, such as a read of an empty log,
	// answers 200 (net/http).
	code := sw.status
	if code == 0 {
		code = http.StatusOK
	}
	err := s.answerStep(ctx, ref, code, sw.excerpt())
	if err != nil {
		s.log().Error("recording a step's answer failed", "task", ref.Name, "step", ref.Step, "error", err)
	}
}

func (s *Server) answerStep(ctx context.Context, ref taskRef, code int, excerpt string) error {
	ts, err := s.transcripts()
	if err != nil {
		return err
	}
	s.turns.stepDone(ref.UID, ref.Step)
	if err := ts.AnswerStep(ctx, ref.UID, ref.Step, code, excerpt); err != nil {
		return err
	}
	s.grown.send(ref.Name)
	return nil
}

// steps are task's steps in the platform database (E-245), with their
// excerpts if asked.
func (s *Server) steps(ctx context.Context, t *cellv1.Task, excerpts bool) ([]store.Step, error) {
	ts, err := s.transcripts()
	if err != nil {
		return nil, err
	}
	uid, err := transcriptOf(t)
	if err != nil {
		return nil, err
	}
	return ts.Steps(ctx, uid, excerpts)
}

func (s *Server) task(ctx context.Context, name string) (*cellv1.Task, error) {
	var t cellv1.Task
	if err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &t); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errorf(http.StatusNotFound, "no task %q", name)
		}
		return nil, err
	}
	return &t, nil
}

type stepView struct {
	At   time.Time `json:"at"`
	Call string    `json:"call"`
}

type taskView struct {
	Name      string        `json:"name"`
	Kind      string        `json:"kind"`
	App       string        `json:"app"`
	Input     string        `json:"input"`
	Requester requesterView `json:"requester"`
	// Agent is the agent a caller addressed over A2A (E-145).
	Agent string `json:"agent,omitempty"`
	// Parent is the task whose agent asked for this one (E-165).
	Parent     string     `json:"parent,omitempty"`
	Effort     string     `json:"effort,omitempty"`
	Model      string     `json:"model,omitempty"`
	Phase      string     `json:"phase"`
	Assignee   string     `json:"assignee"`
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	Result     string     `json:"result"`
	// Answer is the answer in parts, when the agent gave one (E-100).
	Answer *answerView `json:"answer"`
	Reply  *replyView  `json:"reply"`
	// Queued are people's messages the agent reads before its next model
	// call (E-218), oldest first.
	Queued []replyView `json:"queued"`
	// Proposal is a setting the agent proposed, for a person to approve
	// (E-202).
	Proposal *proposalView `json:"proposal"`
	// Stopped: who stopped the task, while it stays stopped (E-101).
	Stopped *stopView `json:"stopped"`
	// StepCount is how many API calls the agent made in the task, over all
	// its runs; LastStep is the last. Steps lists them all, on a single
	// task (E-245).
	StepCount int        `json:"stepCount"`
	LastStep  *stepView  `json:"lastStep"`
	Steps     []stepView `json:"steps,omitempty"`
	// Attempt is how often the run was taken up again; its agent sends it
	// back in AttemptHeader (E-184).
	Attempt int32 `json:"attempt"`
	// Private: the task read what only its requester reads (E-236).
	Private bool `json:"private,omitempty"`
	// ReplyClosed tells the caller they may not reply to it or decide its
	// proposal (E-236).
	ReplyClosed bool `json:"replyClosed,omitempty"`
	// Changes the agent proposed in the task (only for a single task).
	Changes []string `json:"changes,omitempty"`
	// Attachments are the files the person sent with the task (E-209).
	Attachments []cellv1.TaskAttachment `json:"attachments,omitempty"`
}

type stopView struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

type replyView struct {
	By   string    `json:"by"`
	At   time.Time `json:"at"`
	Text string    `json:"text"`
	// Change: the reply is the platform's news of this change (E-109).
	Change string `json:"change,omitempty"`
	// Attachments are the files the person sent with the reply (E-209).
	Attachments []cellv1.TaskAttachment `json:"attachments,omitempty"`
}

func viewTask(t *cellv1.Task) taskView {
	v := taskView{Name: t.Name, Kind: t.Spec.Kind, App: t.Spec.App, Input: t.Spec.Input,
		Requester: requesterView{Kind: t.Spec.Requester.Kind, Name: t.Spec.Requester.Name}, Agent: t.Spec.Agent, Parent: t.Spec.Parent, Effort: t.Spec.Effort, Model: t.Spec.Model,
		Phase: string(t.Status.Phase), Assignee: t.Status.Assignee, CreatedAt: t.CreationTimestamp.Time,
		StartedAt: timePtr(t.Status.StartedAt), FinishedAt: timePtr(t.Status.FinishedAt), Result: t.Status.Result,
		Answer: viewAnswer(t), Proposal: viewProposal(t.Status.Proposal), Attempt: t.Status.Attempts, Attachments: t.Spec.Attachments, Private: t.IsPrivate()}
	if v.Phase == "" {
		v.Phase = string(cellv1.RunPending)
	}
	if r := t.Status.Reply; r != nil {
		v.Reply = &replyView{By: r.By, At: r.At.Time, Text: r.Text, Change: r.Change, Attachments: r.Attachments}
	}
	v.Queued = []replyView{}
	for _, r := range t.Status.Queued {
		v.Queued = append(v.Queued, replyView{By: r.By, At: r.At.Time, Text: r.Text, Attachments: r.Attachments})
	}
	if st := t.Status.Stopped; st != nil {
		v.Stopped = &stopView{By: st.By, At: st.At.Time}
	}
	return v
}

// taskFor is task as caller sees it: an agent that does not hold it gets
// neither its reply nor its proposal, which may carry the arguments and
// the answer of a tool that agent may not call (E-203), nor its answer,
// which may quote what its requester alone reads (E-227).
func taskFor(ctx context.Context, c *Caller, t *cellv1.Task) taskView {
	v := viewTask(t)
	v.ReplyClosed = onlyRequester(ctx, c, t) != nil
	if agentOf(ctx) != nil && t.Status.Assignee != c.Username {
		v.Reply, v.Proposal, v.Queued, v.Result, v.Answer = nil, nil, []replyView{}, "", nil
	}
	return v
}

// agentSees tells whether the caller may see task: everyone but an agent,
// and an agent the tasks it takes and the ones it holds.
func agentSees(ctx context.Context, c *Caller, t *cellv1.Task) bool {
	a := agentOf(ctx)
	return a == nil || t.Status.Assignee == c.Username || mayTakeTask(a, t) == nil
}

// mayTakeTask refuses a task the agent does not take, and one a caller
// addressed to another agent (E-145).
func mayTakeTask(a *cellv1.Agent, t *cellv1.Task) error {
	if t.Spec.Agent != "" && t.Spec.Agent != a.Name {
		return errorf(http.StatusForbidden, "task %s is for agent %s", t.Name, t.Spec.Agent)
	}
	return mayTake(a, t.Spec.Kind, t.Spec.App)
}

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var list cellv1.TaskList
	if err := s.Kube.List(r.Context(), &list); err != nil {
		return err
	}
	q := r.URL.Query()
	out := []taskView{}
	for i := range list.Items {
		v := taskFor(r.Context(), c, &list.Items[i])
		if (q.Get("app") == "" || v.App == q.Get("app")) && (q.Get("phase") == "" || v.Phase == q.Get("phase")) && agentSees(r.Context(), c, &list.Items[i]) {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	ts, err := s.transcripts()
	if err != nil {
		return err
	}
	uids := map[string]string{}
	for _, t := range list.Items {
		uids[t.Name] = string(t.UID)
	}
	keys := make([]string, len(out))
	for i, v := range out {
		keys[i] = uids[v.Name]
	}
	counts, err := ts.StepCounts(r.Context(), keys)
	if err != nil {
		return err
	}
	for i := range out {
		if n, ok := counts[keys[i]]; ok {
			out[i].StepCount, out[i].LastStep = n.N, &stepView{At: n.Last.At, Call: n.Last.Call}
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request, c *Caller) error {
	t, err := s.task(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	if !agentSees(r.Context(), c, t) {
		return mayTakeTask(agentOf(r.Context()), t)
	}
	v := taskFor(r.Context(), c, t)
	steps, err := s.steps(r.Context(), t, false)
	if err != nil {
		return err
	}
	v.Steps, v.StepCount = []stepView{}, len(steps)
	for _, st := range steps {
		v.Steps = append(v.Steps, stepView{At: st.At, Call: st.Call})
	}
	if len(v.Steps) > 0 {
		v.LastStep = &v.Steps[len(v.Steps)-1]
	}
	var changes cellv1.ChangeRequestList
	if err := s.Kube.List(r.Context(), &changes); err != nil {
		return err
	}
	v.Changes = []string{}
	for _, cr := range changes.Items {
		if cr.Spec.Task == t.Name {
			v.Changes = append(v.Changes, cr.Name)
		}
	}
	sort.Strings(v.Changes)
	// A waiting task's agent reads the notes its run will read, to size
	// its first call before it claims the task (E-280).
	var notes []store.Note
	// Only for a task the agent may claim, as the claim gives them.
	if a := agentOf(r.Context()); a != nil && (t.Status.Phase == "" || t.Status.Phase == cellv1.RunPending) &&
		mayTakeTask(a, t) == nil && (t.Status.Assignee == "" || t.Status.Assignee == c.Username) {
		role, why, err := s.runsFor(r.Context(), t)
		if err != nil {
			return err
		}
		if why == "" {
			if notes, err = s.notesOf(r.Context(), t, role); err != nil {
				return err
			}
		}
	}
	writeJSON(w, http.StatusOK, struct {
		taskView
		Notes []store.Note `json:"notes,omitempty"`
	}{v, notes})
	return nil
}

type createTaskRequest struct {
	Kind  string `json:"kind"`
	App   string `json:"app"`
	Input string `json:"input"`
	// Effort: low, medium or high (E-167); empty is high.
	Effort string `json:"effort"`
	// Model is the model the task asks for; empty for its agent's (E-280).
	Model string `json:"model"`
	// Attachments are the IDs of files the person uploaded (E-209).
	Attachments []string `json:"attachments"`
	// parent is the task an agent asks another agent from (E-165); it is
	// never read from a request.
	parent *taskRef
}

// maxAsk bounds a person's request: a request, not a document.
const maxAsk = 4000

// createTask asks an agent for work: diagnose an installed app, package
// a Compose file as a new app, or do what a person asks, about one app or
// the cell.
func (s *Server) createTask(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var req createTaskRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	t, err := s.newTask(r.Context(), c, req, "")
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, viewTask(t))
	return nil
}

// newTask makes the task c asks for; agent, if set, is the only agent that
// may take it.
func (s *Server) newTask(ctx context.Context, c *Caller, req createTaskRequest, agent string) (*cellv1.Task, error) {
	switch req.Kind {
	case "diagnose":
		if _, err := s.app(ctx, req.App); err != nil {
			return nil, err
		}
	case "package":
		if req.Input == "" {
			return nil, errorf(http.StatusBadRequest, "a package task needs the Compose file as input")
		}
		if _, err := s.app(ctx, req.App); err == nil {
			return nil, errorf(http.StatusConflict, "app %q is already installed", req.App)
		}
	case "ask":
		if strings.TrimSpace(req.Input) == "" {
			return nil, errorf(http.StatusBadRequest, "an ask task needs the request as input")
		}
		if n := utf8.RuneCountInString(req.Input); n > maxAsk {
			return nil, errorf(http.StatusBadRequest, "the request has %d characters, at most %d", n, maxAsk)
		}
		// A child's app is its parent's, checked then: a package task's is
		// not installed yet.
		if req.App != "" && req.parent == nil {
			if _, err := s.app(ctx, req.App); err != nil {
				return nil, err
			}
		}
	default:
		return nil, errorf(http.StatusBadRequest, "kind must be diagnose, package or ask")
	}
	if req.Effort != "" && !slices.Contains([]string{"low", "medium", "high"}, req.Effort) {
		return nil, errorf(http.StatusBadRequest, "effort must be low, medium or high")
	}
	if req.Model != "" {
		if err := s.checkTaskModel(ctx, req.Model); err != nil {
			return nil, err
		}
	}
	files, err := s.files(ctx, c, "", req.Attachments)
	if err != nil {
		return nil, err
	}
	prefix := req.App + "-" + req.Kind + "-"
	if req.App == "" {
		prefix = req.Kind + "-"
	}
	t := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix},
		Spec: cellv1.TaskSpec{Kind: req.Kind, App: req.App, Input: req.Input, Requester: cellv1.Requester{Kind: "Human", Name: c.Username, ID: c.ID}, Agent: agent, Effort: req.Effort, Model: req.Model, Attachments: files}}
	if p := req.parent; p != nil {
		t.Spec.Requester, t.Spec.Parent = p.Requester, p.Name
		t.Spec.Ancestors = append(slices.Clone(p.Ancestors), agentOf(ctx).Name)
		if p.Key != "" {
			t.Annotations = map[string]string{callAnnotation: p.Key}
		}
		if p.For != "" {
			metav1.SetMetaDataAnnotation(&t.ObjectMeta, forAnnotation, p.For)
		}
		if p.Private {
			metav1.SetMetaDataAnnotation(&t.ObjectMeta, cellv1.PrivateAnnotation, "true")
		}
	}
	metav1.SetMetaDataAnnotation(&t.ObjectMeta, assistantAnnotation, strconv.FormatBool(c.Via != ""))
	if err := s.Kube.Create(ctx, t); err != nil {
		if apierrors.IsInvalid(err) {
			return nil, errorf(http.StatusBadRequest, "%v", err)
		}
		return nil, err
	}
	if len(files) > 0 {
		// Its agent's read binds them too.
		if _, err := s.Attachments.BindAttachments(ctx, string(t.UID), c.Username, req.Attachments); err != nil {
			s.log().Error("binding files to their task", "task", t.Name, "err", err)
		}
	}
	if t.Spec.App != "" {
		affects(ctx, "app/"+t.Spec.App)
	}
	affects(ctx, "task/"+t.Name)
	actionDetail(ctx, t.Spec.Kind)
	return t, nil
}

// claimTask gives a pending task to the calling agent, or the task it
// ran when it restarted back to it (E-184).
func (s *Server) claimTask(w http.ResponseWriter, r *http.Request, c *Caller) error {
	if c.Role != RoleAgent {
		return errorf(http.StatusForbidden, "tasks are for agents; you are %s", c.Role)
	}
	t, err := s.task(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	// A run is taken up again only by name of the attempt the agent saw: a
	// claim of a task another process just claimed is refused (E-184).
	resume := r.URL.Query().Has("resume")
	switch {
	case resume && (t.Status.Phase != cellv1.RunRunning || t.Status.Assignee != c.Username):
		return errorf(http.StatusConflict, "task %s is not running for you (phase %s)", t.Name, t.Status.Phase)
	case resume && r.URL.Query().Get("resume") != strconv.Itoa(int(t.Status.Attempts)):
		return errorf(http.StatusConflict, "task %s was taken up again by another process of its agent", t.Name)
	case resume && t.Status.From == nil:
		return errorf(http.StatusConflict, "task %s has no transcript to go on from", t.Name)
	case resume && t.Status.Attempts >= maxResumes:
		return errorf(http.StatusConflict, "task %s was taken up again %d times already", t.Name, t.Status.Attempts)
	case !resume && t.Status.Phase != "" && t.Status.Phase != cellv1.RunPending:
		return errorf(http.StatusConflict, "task %s is %s", t.Name, t.Status.Phase)
	}
	// A reply goes to the agent that holds the conversation (E-99), a task
	// a caller addressed to its agent (E-145).
	if t.Status.Assignee != "" && t.Status.Assignee != c.Username {
		return errorf(http.StatusConflict, "task %s waits for %s", t.Name, t.Status.Assignee)
	}
	if t.Spec.Agent != "" && t.Spec.Agent != agentOf(r.Context()).Name {
		return errorf(http.StatusConflict, "task %s is for agent %s", t.Name, t.Spec.Agent)
	}
	now := metav1.NewTime(s.now())
	if err := mayTake(agentOf(r.Context()), t.Spec.Kind, t.Spec.App); err != nil {
		if t.Status.Assignee != c.Username {
			return err
		}
		if resume {
			return errorf(http.StatusConflict, "task %s: %v", t.Name, err)
		}
		// A reply waits for this agent, which no longer takes such tasks
		// since: the task fails, so the reply waits for nobody and the agent
		// goes on with its other work.
		t.Status.Phase, t.Status.FinishedAt = cellv1.RunFailed, &now
		t.Status.Result = "The reply was not taken: " + err.Error() + ". Ask again in a new task."
		t.Status.Answer = nil
		if err := s.Kube.Status().Update(r.Context(), t); err != nil && !apierrors.IsConflict(err) {
			return err
		}
		return errorf(http.StatusConflict, "task %s: %v", t.Name, err)
	}
	role, why, err := s.runsFor(r.Context(), t)
	if err != nil {
		return err
	}
	if why != "" {
		t.Status.Phase, t.Status.FinishedAt = cellv1.RunFailed, &now
		t.Status.Result = "Task " + t.Name + " works for " + t.Spec.Requester.Name + ", " + why + ": nothing runs for them."
		t.Status.Answer = nil
		if err := s.Kube.Status().Update(r.Context(), t); err != nil && !apierrors.IsConflict(err) {
			return err
		}
		return errorf(http.StatusConflict, "task %s works for %s, %s", t.Name, t.Spec.Requester.Name, why)
	}
	if role != "" {
		t.Status.For = role
	}
	// Read before the claim: without its notes, the task stays pending.
	notes, err := s.notesOf(r.Context(), t, role)
	if err != nil {
		return err
	}
	if resume {
		t.Status.Attempts++
	} else {
		t.Status.Phase, t.Status.Assignee, t.Status.StartedAt = cellv1.RunRunning, c.Username, &now
		// The run starts where the transcript ends. It goes on after a
		// restart only with a database.
		// Attempts go on counting: a follow-up keeps fencing a process of
		// an earlier run, and the limit holds for the task's life.
		t.Status.From = nil
		if s.Transcripts != nil {
			key, err := transcriptOf(t)
			if err != nil {
				return err
			}
			items, err := s.Transcripts.Items(r.Context(), key)
			if err != nil {
				return err
			}
			from := int32(len(items))
			t.Status.From = &from
		}
	}
	if resume {
		appending.Lock()
		defer appending.Unlock()
	}
	// The resource version makes two agents claiming at once safe: one wins.
	if err := s.Kube.Status().Update(r.Context(), t); err != nil {
		if apierrors.IsConflict(err) && resume {
			// A step of the run's last call may land just now: the agent
			// tries again.
			return errorf(http.StatusServiceUnavailable, "task %s changed while it was taken up again: claim it again", t.Name)
		}
		if apierrors.IsConflict(err) {
			return errorf(http.StatusConflict, "task %s was just claimed", t.Name)
		}
		return err
	}
	writeJSON(w, http.StatusOK, claimView{viewTask(t), notes, t.Status.From})
	return nil
}

// runsFor is the role a person's task runs under, "" for another's: a
// person's task runs only while their account is active and keeps the
// role it first ran under (E-234). why tells one that runs for nobody.
func (s *Server) runsFor(ctx context.Context, t *cellv1.Task) (role, why string, err error) {
	if t.Spec.Requester.Kind != "Human" {
		return "", "", nil
	}
	u, err := s.requesterOf(ctx, t.Spec.Requester)
	switch {
	case err != nil:
		return "", "", err
	case u == nil:
		return "", "who has no active account", nil
	case rank[RoleOf(u.Groups)] < rank[ranUnder(t)]:
		return "", "who lost the role (" + ranUnder(t) + ") it ran under", nil
	}
	return cmp.Or(ranUnder(t), RoleOf(u.Groups)), "", nil
}

// notesOf are the notes a run of t under role reads (E-105): a person's
// task reads them only when it runs as an admin's, a viewer's none (E-234).
func (s *Server) notesOf(ctx context.Context, t *cellv1.Task, role string) ([]store.Note, error) {
	if t.Spec.Requester.Kind == "Human" && role != RoleAdmin {
		return []store.Note{}, nil
	}
	return s.notesFor(ctx, t.Spec.App)
}

// claimView is the claimed task with the notes it reads (E-105) and where
// its run starts in the transcript (E-184).
type claimView struct {
	taskView
	Notes []store.Note `json:"notes"`
	From  *int32       `json:"from,omitempty"`
}

type finishTaskRequest struct {
	Result string `json:"result"`
	Failed bool   `json:"failed"`
	// Waiting: the result is a question to the person, whose reply the
	// agent needs to go on.
	Waiting bool `json:"waiting"`
	// Answer is the answer in parts (E-100), in place of Result.
	Answer *cellv1.TaskAnswer `json:"answer"`
	// Check only checks Answer against the task and leaves the task as it
	// is: the agent's answer tool, so the model can correct it.
	Check bool `json:"check"`
}

// maxResult is the most of a result the task keeps, in bytes.
const maxResult = 16384

// finishTask records the agent's answer and ends the task.
func (s *Server) finishTask(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var req finishTaskRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.Failed && req.Waiting {
		return errorf(http.StatusBadRequest, "a task fails or waits, not both")
	}
	if req.Answer != nil && (req.Failed || req.Waiting || req.Result != "") {
		return errorf(http.StatusBadRequest, "an answer ends a task that succeeded, in place of a result")
	}
	if req.Check && req.Answer == nil {
		return errorf(http.StatusBadRequest, "check needs an answer")
	}
	req.Result = cut(req.Result, maxResult)
	var t *cellv1.Task
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		if t, err = s.task(r.Context(), r.PathValue("name")); err != nil {
			return err
		}
		if t.Status.Phase != cellv1.RunRunning || t.Status.Assignee != c.Username {
			return errorf(http.StatusConflict, "task %s is not running for you (phase %s, assignee %q)", t.Name, t.Status.Phase, t.Status.Assignee)
		}
		if err := superseded(r, t); err != nil {
			return err
		}
		// The news of a change is answered with a receipt (E-109); a plain
		// result would end the task as if the change were seen to.
		if news := t.Status.Reply; req.Answer == nil && !req.Failed && !req.Waiting && news != nil && news.Change != "" {
			return errorf(http.StatusBadRequest, "the news of change %s needs an answer with a receipt for it", news.Change)
		}
		result := req.Result
		if req.Answer != nil {
			if err := s.checkAnswer(r.Context(), t, req.Answer); err != nil {
				return err
			}
			if req.Check {
				return nil
			}
			result = cut(render(req.Answer), maxResult)
			// checkAnswer let only a receipt for it answer the news.
			if news := t.Status.Reply; news != nil && news.Change != "" {
				if t.Status.Received == nil {
					t.Status.Received = map[string]string{}
				}
				t.Status.Received[news.Change] = cell.NewsID(news.Text)
			}
		}
		now := metav1.NewTime(s.now())
		t.Status.Phase, t.Status.Result, t.Status.Answer, t.Status.FinishedAt = cellv1.RunSucceeded, result, req.Answer, &now
		if req.Failed {
			t.Status.Phase = cellv1.RunFailed
		}
		if req.Waiting {
			t.Status.Phase = cellv1.RunWaitingForInput
		}
		// Messages sent while it worked start the next run (E-218), when
		// the task may go on; otherwise they go with the run.
		if len(t.Status.Queued) > 0 {
			why, err := cell.CannotGoOn(r.Context(), s.Kube, t)
			if err != nil {
				return err
			}
			if why != "" {
				t.Status.Queued = nil
			} else {
				t.Status.GoOn(nil)
				t.Status.Proposal = nil
			}
		}
		err = s.Kube.Status().Update(r.Context(), t)
		if apierrors.IsInvalid(err) {
			return errorf(http.StatusBadRequest, "%v", err)
		}
		return err
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, viewTask(t))
	return nil
}

// cut keeps at most n bytes of s, ending on a whole character.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// checkAnswer refuses an answer the task cannot keep or the console could
// not show: too long, steps the task does not have, more than one
// recommended option, a change of another task (E-100), news of a change
// left without a receipt, or a receipt the change contradicts (E-109).
func (s *Server) checkAnswer(ctx context.Context, t *cellv1.Task, a *cellv1.TaskAnswer) error {
	long := func(what, v string, most int) error {
		if n := utf8.RuneCountInString(v); n > most {
			return errorf(http.StatusBadRequest, "%s has %d characters, at most %d", what, n, most)
		}
		return nil
	}
	bad := func(format string, args ...any) error { return errorf(http.StatusBadRequest, format, args...) }
	all, err := s.steps(ctx, t, true)
	if err != nil {
		return err
	}
	steps := func(what string, ns []int32) error {
		if len(ns) > 20 {
			return bad("%s names more than 20 steps", what)
		}
		for _, n := range ns {
			if n < 1 || int(n) > len(all) {
				return bad("%s names step %d; the task has steps 1 to %d", what, n, len(all))
			}
		}
		return nil
	}
	item := func(what, v string) error {
		if strings.TrimSpace(v) == "" {
			return bad("%s needs text", what)
		}
		return long(what, v, 200)
	}
	if strings.TrimSpace(a.Summary) == "" {
		return bad("the answer needs a summary")
	}
	if err := long("the summary", a.Summary, 2000); err != nil {
		return err
	}
	if err := long("understood", a.Understood, 1000); err != nil {
		return err
	}
	if len(a.Findings) > 12 || len(a.Options) > 4 {
		return bad("an answer has at most 12 findings and 4 options")
	}
	for i, f := range a.Findings {
		if strings.TrimSpace(f.Claim) == "" {
			return bad("finding %d needs a claim", i+1)
		}
		if err := long(fmt.Sprintf("finding %d", i+1), f.Claim, 1000); err != nil {
			return err
		}
		switch f.Status {
		case "confirmed", "suspected", "ruledOut":
		default:
			return bad("finding %d: status must be confirmed, suspected or ruledOut", i+1)
		}
		if err := steps(fmt.Sprintf("finding %d", i+1), f.Steps); err != nil {
			return err
		}
		if err := long(fmt.Sprintf("finding %d's quote", i+1), f.Quote, 300); err != nil {
			return err
		}
		if f.Quote != "" && !slices.ContainsFunc(f.Steps, func(n int32) bool { return quoted(all[n-1].Excerpt, f.Quote) }) {
			return bad("finding %d quotes what none of its steps' results holds: quote word for word from the start or end of a result, or drop the quote", i+1)
		}
	}
	if len(a.Affected) > 8 || len(a.Healthy) > 8 || len(a.Unchecked) > 8 {
		return bad("an answer lists at most 8 affected, 8 healthy and 8 unchecked items")
	}
	for i, v := range a.Affected {
		if err := item(fmt.Sprintf("affected item %d", i+1), v); err != nil {
			return err
		}
	}
	for i, h := range a.Healthy {
		what := fmt.Sprintf("healthy item %d", i+1)
		if err := item(what, h.What); err != nil {
			return err
		}
		if err := steps(what, h.Steps); err != nil {
			return err
		}
	}
	for i, v := range a.Unchecked {
		if err := item(fmt.Sprintf("unchecked item %d", i+1), v); err != nil {
			return err
		}
	}
	recommended := 0
	var changes []*cellv1.ChangeRequest
	for i, o := range a.Options {
		if strings.TrimSpace(o.Title) == "" {
			return bad("option %d needs a title", i+1)
		}
		if err := long(fmt.Sprintf("option %d's title", i+1), o.Title, 200); err != nil {
			return err
		}
		if err := long(fmt.Sprintf("option %d's why", i+1), o.Why, 1000); err != nil {
			return err
		}
		if err := long(fmt.Sprintf("option %d's effort", i+1), o.Effort, 200); err != nil {
			return err
		}
		if err := long(fmt.Sprintf("option %d's done", i+1), o.Done, 300); err != nil {
			return err
		}
		if o.Recommended {
			recommended++
		}
		// The risk is the change's (E-247): the model's word is not taken.
		a.Options[i].Risk = ""
		if o.Change == "" {
			continue
		}
		cr, err := s.taskChange(ctx, t, o.Change)
		if err != nil {
			return err
		}
		if cr == nil {
			return bad("option %d names change %q, which this task did not propose", i+1, o.Change)
		}
		if slices.ContainsFunc(changes, func(c *cellv1.ChangeRequest) bool { return c.Name == cr.Name }) {
			return bad("option %d names change %s again: one option per change", i+1, cr.Name)
		}
		a.Options[i].Risk = cr.Spec.Risk
		changes = append(changes, cr)
	}
	if recommended > 1 {
		return bad("at most one option is recommended")
	}
	// Options that name changes exclude each other (E-247): a person
	// approves one and the API rejects the others. So each still waits for
	// a decision; one that applied itself (E-95) is done, not an option.
	for _, cr := range changes {
		if len(changes) > 1 && (cr.Spec.Approval.Decision != "" || cr.Status.FinishedAt != nil) {
			return bad("change %s was decided already: only changes that wait for a person can be options against each other, name it in the summary instead", cr.Name)
		}
	}
	if err := s.checkBlocks(ctx, t, a.Blocks, all); err != nil {
		return err
	}
	return s.checkReceipt(ctx, t, a.Receipt)
}

// checkReceipt refuses a receipt for a change of another task or one that
// has not ended, "worked" for a change that never applied, and an answer
// to the news of a change without a receipt for it (E-109).
func (s *Server) checkReceipt(ctx context.Context, t *cellv1.Task, rc *cellv1.TaskReceipt) error {
	bad := func(format string, args ...any) error { return errorf(http.StatusBadRequest, format, args...) }
	if news := t.Status.Reply; news != nil && news.Change != "" && (rc == nil || rc.Change != news.Change) {
		return bad("the answer to the news of change %s needs a receipt for it", news.Change)
	}
	if rc == nil {
		return nil
	}
	switch rc.Outcome {
	case "worked", "didNotWork", "unclear":
	default:
		return bad("the receipt's outcome must be worked, didNotWork or unclear")
	}
	cr, err := s.taskChange(ctx, t, rc.Change)
	if err != nil {
		return err
	}
	if cr == nil {
		return bad("the receipt names change %q, which this task did not propose", rc.Change)
	}
	if cr.Status.FinishedAt == nil {
		return bad("change %s has not ended yet: a receipt follows its news", rc.Change)
	}
	if rc.Outcome == "worked" && cr.Status.Phase != cellv1.RunSucceeded {
		return bad("change %s ended %s, so it did not work as proposed", rc.Change, cr.Status.Phase)
	}
	return nil
}

// quoted tells whether excerpt holds quote, whitespace aside (a model
// spaces JSON as it likes), as the model read it or as it stands in the
// JSON of the result.
func quoted(excerpt, quote string) bool {
	flat := func(s string) string { return strings.Join(strings.Fields(s), "") }
	e, q := flat(excerpt), flat(quote)
	if q == "" {
		return false
	}
	j := strconv.Quote(q)
	return strings.Contains(e, q) || strings.Contains(e, j[1:len(j)-1])
}

// taskChange is change name if task t proposed it, or nil. A change that
// does not exist and one of another task look the same: an agent learns no
// names of changes outside its task.
func (s *Server) taskChange(ctx context.Context, t *cellv1.Task, name string) (*cellv1.ChangeRequest, error) {
	var cr cellv1.ChangeRequest
	err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &cr)
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsInvalid(err) {
		return nil, err
	}
	if err != nil || cr.Spec.Task != t.Name {
		return nil, nil
	}
	return &cr, nil
}

// render is an answer as plain text, the task's result.
func render(a *cellv1.TaskAnswer) string {
	var b strings.Builder
	b.WriteString(unmark(strings.TrimSpace(a.Summary)))
	if a.Understood != "" {
		b.WriteString("\n\nUnderstood: " + unmark(a.Understood))
	}
	if len(a.Findings) > 0 {
		b.WriteString("\n\nFound:")
	}
	for _, f := range a.Findings {
		fmt.Fprintf(&b, "\n- [%s] %s%s", f.Status, unmark(f.Claim), stepsText(f.Steps))
		if f.Quote != "" {
			fmt.Fprintf(&b, " %q", f.Quote)
		}
	}
	renderBlocks(&b, a.Blocks)
	if len(a.Options) > 0 {
		b.WriteString("\n\nOptions:")
	}
	for i, o := range a.Options {
		fmt.Fprintf(&b, "\n%d. %s", i+1, unmark(o.Title))
		if o.Recommended {
			b.WriteString(" (recommended)")
		}
		if o.Why != "" {
			b.WriteString(": " + unmark(o.Why))
		}
		if o.Change != "" {
			b.WriteString(" Change: " + o.Change)
		}
		if o.Risk != "" {
			b.WriteString(" Risk: " + o.Risk + ".")
		}
		if o.Effort != "" {
			b.WriteString(" Effort: " + unmark(o.Effort))
		}
		if o.Done != "" {
			b.WriteString(" Done when: " + unmark(o.Done))
		}
	}
	if rc := a.Receipt; rc != nil {
		fmt.Fprintf(&b, "\n\nReceipt for change %s: %s", rc.Change, rc.Outcome)
	}
	// The scope comes last: a long one must not cut the options off the result.
	healthy := make([]string, len(a.Healthy))
	for i, h := range a.Healthy {
		healthy[i] = h.What + stepsText(h.Steps)
	}
	for _, l := range []struct {
		title string
		items []string
	}{{"Affected", a.Affected}, {"Checked and healthy", healthy}, {"Not checked", a.Unchecked}} {
		if len(l.items) > 0 {
			items := make([]string, len(l.items))
			for i, it := range l.items {
				items[i] = unmark(it)
			}
			b.WriteString("\n\n" + l.title + ":\n- " + strings.Join(items, "\n- "))
		}
	}
	return b.String()
}

// marks are the bold and code marks an answer's prose may carry (E-254).
var marks = regexp.MustCompile("`([^`]+)`|\\*\\*((?:`[^`]*`|.)+?)\\*\\*")

// unmark drops them, so the result stays plain text; code keeps its contents.
func unmark(s string) string {
	return marks.ReplaceAllStringFunc(s, func(m string) string {
		if strings.HasPrefix(m, "`") {
			return m[1 : len(m)-1]
		}
		return unmark(m[2 : len(m)-2])
	})
}

// stepsText names the steps that show a claim, as " (steps 1, 3)".
func stepsText(ns []int32) string {
	if len(ns) == 0 {
		return ""
	}
	steps := make([]string, len(ns))
	for i, n := range ns {
		steps[i] = strconv.Itoa(int(n))
	}
	label := " (steps "
	if len(steps) == 1 {
		label = " (step "
	}
	return label + strings.Join(steps, ", ") + ")"
}

type replyRequest struct {
	Text string `json:"text"`
	// Proposal is the step of the proposal the reply rejects (E-202).
	Proposal *int32 `json:"proposal"`
	// Attachments are the IDs of files the person uploaded (E-209).
	Attachments []string `json:"attachments"`
}

// replyTask hands a person's reply to the agent that holds the task's
// conversation: the answer to its question, or a follow-up to its answer
// (E-99). The task is pending again, for that agent only; it reads the
// conversation back from the transcript and goes on.
func (s *Server) replyTask(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var req replyRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	var check func(*cellv1.Task) error
	if req.Proposal != nil {
		// Another person may have answered it, and the agent proposed anew.
		check = func(t *cellv1.Task) error {
			if p := t.Status.Proposal; p == nil || p.Step != *req.Proposal {
				return errorf(http.StatusConflict, "task %s holds no proposal of step %d now: look at it again", t.Name, *req.Proposal)
			} else if p.Sent != nil {
				return errorf(http.StatusConflict, "the call of step %d went out of the cell and cannot be rejected: reply to tell the agent", p.Step)
			}
			return nil
		}
	}
	t, err := s.reply(r.Context(), c, r.PathValue("name"), req.Text, req.Attachments, check)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, viewTask(t))
	return nil
}

// deciding holds the tasks a person answers right now, so an approval of
// a proposal and a reply never both go through (E-202).
// ponytail: claims of this API process, which runs one replica
// (deploy/base/api.yaml); a claim in the task's status if it runs more.
var deciding sync.Map

// claim holds task name until release, or refuses while another holds it.
func claim(name string) (release func(), err error) {
	if _, busy := deciding.LoadOrStore(name, true); busy {
		return nil, errorf(http.StatusConflict, "task %s is being answered right now: look at it again", name)
	}
	return func() { deciding.Delete(name) }, nil
}

// reply hands c's reply, with the files of ids, to task name; check, if
// set, may refuse the task first. A reply to an answered task ends its run
// (E-145).
func (s *Server) reply(ctx context.Context, c *Caller, name, text string, ids []string, check func(*cellv1.Task) error) (*cellv1.Task, error) {
	release, err := claim(name)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.replyClaimed(ctx, c, name, text, ids, check, true)
}

// replyClaimed is reply for a caller that holds the claim of task name.
// The text is c's own words when words is set: a private task hears them
// only from its requester (E-236); an approval's reply is the platform's.
func (s *Server) replyClaimed(ctx context.Context, c *Caller, name, text string, ids []string, check func(*cellv1.Task) error, words bool) (*cellv1.Task, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errorf(http.StatusBadRequest, "a reply needs text")
	}
	if n := utf8.RuneCountInString(text); n > maxAsk {
		return nil, errorf(http.StatusBadRequest, "the reply has %d characters, at most %d", n, maxAsk)
	}
	ts, err := s.transcripts()
	if err != nil {
		return nil, err
	}
	var t *cellv1.Task
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		if t, err = s.task(ctx, name); err != nil {
			return err
		}
		if check != nil {
			if err := check(t); err != nil {
				return err
			}
		}
		if words {
			if err := onlyRequester(ctx, c, t); err != nil {
				return err
			}
		}
		// A private task's answer carries what it read into the child it
		// answers (E-236).
		if c.Role == RoleAgent && taskOf(ctx).Private {
			t.Status.Private = true
		}
		// A person's message while the agent works waits for its next model
		// call (E-218); a proposal is rejected, and an agent answers, only
		// once the agent has asked.
		queue := false
		switch t.Status.Phase {
		case cellv1.RunSucceeded, cellv1.RunFailed, cellv1.RunWaitingForInput:
		case cellv1.RunRunning, cellv1.RunPending, "":
			if c.Role == RoleAgent || check != nil {
				return errorf(http.StatusConflict, "task %s is %s: reply when the agent has answered or asked", t.Name, viewTask(t).Phase)
			}
			if len(t.Status.Queued) >= cellv1.MaxQueued {
				return errorf(http.StatusConflict, "%d messages wait for the agent of task %s already: send more when it has read them", cellv1.MaxQueued, t.Name)
			}
			queue = true
		default:
			return errorf(http.StatusConflict, "task %s is %s: reply when the agent has answered or asked", t.Name, viewTask(t).Phase)
		}
		if why, err := cell.CannotGoOn(ctx, s.Kube, t); !queue && (err != nil || why != "") {
			if err != nil {
				return err
			}
			return errorf(http.StatusConflict, "%s: start a new task", why)
		}
		key, err := transcriptOf(t)
		if err != nil {
			return err
		}
		items, err := ts.Items(ctx, key)
		if err != nil {
			return err
		}
		if len(items) == 0 && !queue {
			return errorf(http.StatusConflict, "task %s has no transcript to go on from: start a new task", t.Name)
		}
		files, err := s.files(ctx, c, key, ids)
		if err != nil {
			return err
		}
		// A sent call whose answer the agent did not hear of gets it now,
		// ahead of the reply that ends its proposal (E-203).
		if p := t.Status.Proposal; !queue && p != nil && p.Sent != nil && p.Outcome != "" && c.Role != RoleAgent {
			if err := s.callResult(ctx, t, fmt.Sprintf("approved-%d", p.Step), p, p.Outcome); err != nil {
				return err
			}
		}
		if c.Via != "" && t.Annotations[assistantAnnotation] != "true" {
			// On the task as checked: a change in between retries the reply.
			base := t.DeepCopy()
			metav1.SetMetaDataAnnotation(&t.ObjectMeta, assistantAnnotation, "true")
			if err := s.Kube.Patch(ctx, t, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
				return err
			}
		}
		if len(files) > 0 {
			if n, err := s.Attachments.BindAttachments(ctx, key, c.Username, ids); err != nil {
				return err
			} else if n != len(ids) {
				return errorf(http.StatusConflict, "a file of the reply went to another task: send it again")
			}
		}
		via := c.Via
		if !words {
			via = ViaPlatform
		}
		r := cellv1.TaskReply{By: c.Username, ByID: c.ID, Via: via, At: metav1.NewTime(s.now()), Text: text, Attachments: files}
		if queue {
			t.Status.Queued = append(t.Status.Queued, r)
			return s.Kube.Status().Update(ctx, t)
		}
		t.Status.GoOn(&r)
		// A person's reply answers a proposal: it is approved, or it is not
		// (E-202). A parent agent's answer leaves it to a person.
		if c.Role != RoleAgent {
			t.Status.Proposal = nil
		}
		return s.Kube.Status().Update(ctx, t)
	})
	return t, err
}

// stopTask stops a task that waits or runs (E-101). The task fails at
// once: the API refuses every later call of its agent in it, so no tool of
// the agent's next turn runs, and the agent ends its run. A call the API
// already serves finishes, and a model call in flight is not cut off. The
// conversation stays: a reply goes on from it.
func (s *Server) stopTask(w http.ResponseWriter, r *http.Request, c *Caller) error {
	t, err := s.stop(r.Context(), c, r.PathValue("name"), nil)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, viewTask(t))
	return nil
}

// stop stops task name for c, and the tasks it asked for down to the last
// (E-170); check, if set, may refuse the task first.
func (s *Server) stop(ctx context.Context, c *Caller, name string, check func(*cellv1.Task) error) (*cellv1.Task, error) {
	// A dropped connection must not leave the children running: a second
	// stop finds the parent stopped and refuses.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	t, err := s.stopOne(ctx, c, name, check)
	if err != nil {
		return nil, err
	}
	// Under asking, so a child an agent asks for now is made before the
	// list or refused after it: its parent no longer runs.
	asking.Lock()
	defer asking.Unlock()
	var all cellv1.TaskList
	if err := s.Kube.List(ctx, &all); err != nil {
		return nil, fmt.Errorf("task %s stopped, the tasks it asked for not: %w", name, err)
	}
	below := map[string]bool{name: true}
	for grew := true; grew; {
		grew = false
		for _, x := range all.Items {
			if below[x.Spec.Parent] && !below[x.Name] {
				below[x.Name], grew = true, true
			}
		}
	}
	var errs []error
	for _, x := range all.Items {
		if x.Name == name || !below[x.Name] || !stoppable(x.Status.Phase) {
			continue
		}
		if _, err := s.stopOne(ctx, c, x.Name, nil); err != nil {
			var e *Error
			if errors.As(err, &e) && e.Status == http.StatusConflict {
				continue // it ended meanwhile
			}
			errs = append(errs, fmt.Errorf("task %s, which it asked for: %w", x.Name, err))
			continue
		}
		affects(ctx, "task/"+x.Name)
	}
	return t, errors.Join(errs...)
}

func stoppable(p cellv1.RunPhase) bool {
	switch p {
	case "", cellv1.RunPending, cellv1.RunRunning, cellv1.RunWaitingForInput:
		return true
	}
	return false
}

// stopOne stops task name alone.
func (s *Server) stopOne(ctx context.Context, c *Caller, name string, check func(*cellv1.Task) error) (*cellv1.Task, error) {
	var t *cellv1.Task
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		if t, err = s.task(ctx, name); err != nil {
			return err
		}
		if check != nil {
			if err := check(t); err != nil {
				return err
			}
		}
		if !stoppable(t.Status.Phase) {
			return errorf(http.StatusConflict, "task %s is %s: only a task that waits or runs can be stopped", t.Name, t.Status.Phase)
		}
		now := metav1.NewTime(s.now())
		t.Status.Phase, t.Status.FinishedAt, t.Status.Answer = cellv1.RunFailed, &now, nil
		t.Status.Result = "Stopped by " + c.Username + "."
		t.Status.Stopped = &cellv1.TaskStop{By: c.Username, At: now}
		// What people sent while it ran is stopped with it (E-218).
		t.Status.Queued = nil
		return s.Kube.Status().Update(ctx, t)
	})
	return t, err
}
