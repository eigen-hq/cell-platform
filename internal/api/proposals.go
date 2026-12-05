package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// settingProposal is a setting of the cell an agent proposes instead of
// setting it (E-202).
type settingProposal struct {
	op string
	// credentials are the fields only a person enters, x-credential in the
	// contract.
	credentials []string
	// check checks a request without its credentials, as far as it goes
	// without the cell, and returns its values and the credentials a person
	// enters for them. Without it, the handler proposes what it must.
	check func(body []byte) (values any, credentials []string, err error)
	// request, if set, makes the request of the approval from its values;
	// by default the values are its body.
	request func(s *Server, r *http.Request, values []byte) (*http.Request, error)
	// done says what the approval did, for the agent, from the setting's
	// answer. An error keeps the proposal.
	done func(ctx context.Context, s *Server, answer []byte) (string, error)
}

// proposable maps "METHOD /path" of each setting an agent proposes to it.
var proposable = map[string]settingProposal{
	"PUT /v0/backup-target": {op: "setBackupTarget", credentials: []string{"accessKey", "secretKey", "password", "privateKey"}, check: proposeBackup,
		done: backupDone},
	"PUT /v0/mail": {op: "setMail", credentials: []string{"password"}, check: proposeMail,
		done: func(context.Context, *Server, []byte) (string, error) { return "the mail server is set", nil }},
	"PUT /v0/models": {op: "setModels", credentials: []string{"apiKey"}, check: proposeModels,
		done: func(context.Context, *Server, []byte) (string, error) {
			return "the model provider is saved; the model gateway takes it up shortly; a new one comes last in the order and serves only while the ones before fail, until an admin moves it", nil
		}},
	// A model the cell runs (E-282): setLocalModel keeps it, checked.
	"PUT /v0/models/cell/{name}": {op: "setCellModel", request: cellModelApproval, done: cellModelDone},
	// An app a person asked for by name (E-319): the deploy is theirs once
	// they approve it, and they install what it prepared with one look.
	"POST /v0/deploys": {op: "createDeploy", check: proposeDeploy, done: deployDone},
	// A call of an outside tool not marked read-only (E-203).
	"POST /v0/mcp-servers/{name}/tools/{tool}": {op: "callMCPTool", request: mcpApproval, done: mcpDone},
}

// sentKey holds, for an approval, what a handler calls right before its
// request goes out of the cell: it ends the proposal, as the request may
// do its part even if it fails, so it never goes twice.
type sentKey struct{}

// backupRequestKey carries the UID of the backup target request that
// setBackupTarget created to the approval that ran it: the operator names
// the request its check answers by it, and the API may not read requests.
type backupRequestKey struct{}

// backupWait bounds how long an approval waits for the check of the
// backup target it asked for: past the check Job's own deadline (120s from
// its start, its pod's start included) and the operator's 5s look. The
// switch after it may wait for running backups; the check fails no more.
var backupWait = 150 * time.Second

// backupDone waits for the check the approval asked for, so a failed one
// keeps the proposal for the person to enter the credentials again.
// ponytail: holds the request while the check runs.
func backupDone(ctx context.Context, s *Server, _ []byte) (string, error) {
	uid, _ := ctx.Value(backupRequestKey{}).(*types.UID)
	if uid == nil || *uid == "" {
		return "", errors.New("the backup target request has no UID")
	}
	var t cell.BackupTarget
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, backupWait, true, func(ctx context.Context) (bool, error) {
		var cm corev1.ConfigMap
		if err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: cell.BackupTargetStatus}, &cm); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if cm.Data[cell.BackupTargetStatusRequestKey] != string(*uid) {
			return false, nil
		}
		t = cell.BackupTarget{}
		if err := json.Unmarshal([]byte(cm.Data[cell.BackupTargetStatusKey]), &t); err != nil {
			return false, fmt.Errorf("backup target status: %w", err)
		}
		return t.Check != nil && (t.Check.State != cell.CheckRunning || strings.HasPrefix(t.Check.Message, cell.CheckSwitching)), nil
	})
	switch {
	case wait.Interrupted(err):
		return "", errorf(http.StatusGatewayTimeout, "the check of the backup target did not end within %s: see Backups, and approve again if it failed", backupWait)
	case err != nil:
		return "", err
	case t.Check.State == cell.CheckFailed:
		return "", errorf(http.StatusBadRequest, "the check of the backup target failed: %s", t.Check.Message)
	}
	if t.Check.State == cell.CheckRunning {
		return "the backup target's check passed; " + strings.TrimPrefix(t.Check.Message, cell.CheckSwitching), nil
	}
	return "the backup target is set: its check passed", nil
}

// strictJSON decodes body into v as readJSON does.
func strictJSON(body []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errorf(http.StatusBadRequest, "request body: %v", err)
	}
	return nil
}

func proposeBackup(body []byte) (any, []string, error) {
	var q cell.TargetRequest
	if err := strictJSON(body, &q); err != nil {
		return nil, nil, err
	}
	// Check runs with stand-ins for the credentials the person enters.
	var need []string
	switch q.Type {
	case "", cell.TargetS3:
		need = []string{"accessKey", "secretKey"}
		q.AccessKey, q.SecretKey = "standin", "standin"
	case cell.TargetSFTP:
		need = []string{"password", "privateKey"}
		q.Password = "standin"
	default:
		need = []string{"password"}
		q.Password = "standin"
	}
	if err := q.Check(); err != nil {
		return nil, nil, errorf(http.StatusBadRequest, "%v", err)
	}
	q.AccessKey, q.SecretKey, q.Password = "", "", ""
	return q, need, nil
}

func proposeMail(body []byte) (any, []string, error) {
	var q mailRequest
	if err := strictJSON(body, &q); err != nil {
		return nil, nil, err
	}
	if err := q.check(); err != nil {
		return nil, nil, err
	}
	need := []string{}
	if q.Username != "" {
		need = []string{"password"}
	}
	return q, need, nil
}

// proposeDeploy checks a deploy an agent proposes: a published image, a
// repository or an app of the catalog, nothing a person pastes.
func proposeDeploy(body []byte) (any, []string, error) {
	var q deployRequest
	if err := strictJSON(body, &q); err != nil {
		return nil, nil, err
	}
	switch q.Kind {
	case "image", "git":
		if strings.TrimSpace(q.URL) == "" {
			return nil, nil, errorf(http.StatusBadRequest, "url: the image reference or the repository's https link")
		}
	case "catalog":
		if q.Catalog == "" {
			return nil, nil, errorf(http.StatusBadRequest, "catalog: the entry's name")
		}
	default:
		return nil, nil, errorf(http.StatusBadRequest, "kind: image, git or catalog")
	}
	return q, []string{}, nil
}

// deployDone tells the agent which deploy its approved proposal made.
func deployDone(_ context.Context, _ *Server, answer []byte) (string, error) {
	var v struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(answer, &v); err != nil || v.Name == "" {
		return "", fmt.Errorf("the deploy's answer names no deploy: %s", answer)
	}
	return "deploy " + v.Name + " reads it and prepares the app; the person installs it from its page, /deploys/" + v.Name, nil
}

func proposeModels(body []byte) (any, []string, error) {
	var q modelsRequest
	if err := strictJSON(body, &q); err != nil {
		return nil, nil, err
	}
	p, err := q.provider()
	if err != nil {
		return nil, nil, err
	}
	// The person approves what applies, defaults too.
	q.Name, q.Provider, q.BaseURL, q.Model = p.Name, p.Provider, p.BaseURL, p.Model
	if q.BaseURL == "" && q.Provider == cell.ProviderAnthropic {
		q.BaseURL = anthropicURL
	}
	// The cell's own model takes no key.
	if q.Provider == cell.ProviderCell {
		return q, nil, nil
	}
	return q, []string{"apiKey"}, nil
}

type proposalView struct {
	Operation   string          `json:"operation"`
	Values      json.RawMessage `json:"values"`
	Credentials []string        `json:"credentials"`
	Step        int32           `json:"step"`
	At          time.Time       `json:"at"`
	Sent        *time.Time      `json:"sent,omitempty"`
	Outcome     string          `json:"outcome,omitempty"`
}

func viewProposal(p *cellv1.TaskProposal) *proposalView {
	if p == nil {
		return nil
	}
	v := &proposalView{Operation: p.Operation, Values: json.RawMessage(p.Values), Credentials: p.Credentials, Step: p.Step, At: p.At.Time}
	if v.Credentials == nil {
		v.Credentials = []string{}
	}
	if p.Sent != nil {
		v.Sent, v.Outcome = &p.Sent.Time, p.Outcome
	}
	return v
}

// propose keeps an agent's call to a setting as a proposal in its task
// (E-202). A credential is never part of it: the agent never has one, and
// a person enters it as they approve.
func (s *Server) propose(sp settingProposal) func(http.ResponseWriter, *http.Request, *Caller) error {
	return func(w http.ResponseWriter, r *http.Request, _ *Caller) error {
		return s.proposeSetting(sp, w, r)
	}
}

func (s *Server) proposeSetting(sp settingProposal, w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return errorf(http.StatusBadRequest, "request body: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return errorf(http.StatusBadRequest, "request body: %v", err)
	}
	for _, f := range sp.credentials {
		if _, ok := fields[f]; ok {
			// Never the value: it goes to the action record and back to the model.
			return errorf(http.StatusBadRequest, "%s: a credential only a person enters; propose without it, the person enters it as they approve", f)
		}
	}
	values, need, err := sp.check(body)
	if err != nil {
		return err
	}
	// The values hold no credential, not even an empty one.
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	clear(fields)
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for _, f := range sp.credentials {
		delete(fields, f)
	}
	if raw, err = json.Marshal(fields); err != nil {
		return err
	}
	return s.keepProposal(w, r, sp.op, raw, need)
}

// keepProposal keeps the values of op as the proposal of the caller's task.
func (s *Server) keepProposal(w http.ResponseWriter, r *http.Request, op string, raw []byte, need []string) error {
	if len(raw) > 16384 {
		return errorf(http.StatusBadRequest, "the proposal has %d bytes, at most 16384", len(raw))
	}
	ref := taskOf(r.Context())
	p := &cellv1.TaskProposal{Operation: op, Values: string(raw), Credentials: need, Step: int32(ref.Step), At: metav1.NewTime(s.now())}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		t, err := s.task(r.Context(), ref.Name)
		if err != nil {
			return err
		}
		// One setting at a time: a person decides on it as a whole. The
		// agent may revise its proposal of the same setting, but a call is
		// no revision of another: each waits for its decision.
		// A call of a private task does not go out (E-236): read now, as
		// a parallel call may have marked it.
		for path, sp := range proposable {
			if sp.op == op && carriesOut[path] && t.IsPrivate() {
				return errorf(http.StatusForbidden, "task %s read what only %s reads: its %s does not go out", t.Name, t.Spec.Requester.Name, op)
			}
		}
		if q := t.Status.Proposal; q != nil && (q.Operation != op || op == "callMCPTool") {
			return errorf(http.StatusConflict, "task %s holds your proposal %s of step %d: answer, and propose %s after the person decided on it", ref.Name, q.Operation, q.Step, op)
		}
		t.Status.Proposal = p
		return s.Kube.Status().Update(r.Context(), t)
	})
	if err != nil {
		return err
	}
	actionDetail(r.Context(), "proposed; a person approves it in task "+ref.Name)
	writeJSON(w, http.StatusAccepted, viewProposal(p))
	return nil
}

// approveProposal applies the proposal of a task with the credentials the
// person enters, and tells the agent (E-202). It runs the setting's own
// handler as the person, with all its checks; a setting that fails stays
// proposed. A reply instead rejects it.
func (s *Server) approveProposal(w http.ResponseWriter, r *http.Request, c *Caller) error {
	var req struct {
		Step        int32             `json:"step"`
		Credentials map[string]string `json:"credentials"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	release, err := claim(r.PathValue("name"))
	if err != nil {
		return err
	}
	defer release()
	ctx := r.Context()
	t, err := s.task(ctx, r.PathValue("name"))
	if err != nil {
		return err
	}
	if err := onlyRequester(ctx, c, t); err != nil {
		return err
	}
	p := t.Status.Proposal
	if p == nil {
		return errorf(http.StatusConflict, "task %s has no proposal", t.Name)
	}
	if p.Step != req.Step {
		return errorf(http.StatusConflict, "the proposal of task %s is that of step %d now: look at it again", t.Name, p.Step)
	}
	if p.Sent != nil {
		return errorf(http.StatusConflict, "the call of step %d went out of the cell and does not go again: reply to tell the agent", p.Step)
	}
	// The agent must be able to go on, or it would not hear of it.
	switch t.Status.Phase {
	case cellv1.RunSucceeded, cellv1.RunFailed, cellv1.RunWaitingForInput:
	default:
		return errorf(http.StatusConflict, "task %s is %s: approve when the agent has answered or asked", t.Name, viewTask(t).Phase)
	}
	if why, err := cell.CannotGoOn(ctx, s.Kube, t); err != nil || why != "" {
		if err != nil {
			return err
		}
		return errorf(http.StatusConflict, "%s: start a new task", why)
	}
	values := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(p.Values), &values); err != nil {
		return fmt.Errorf("proposal of task %s: %w", t.Name, err)
	}
	names := make([]string, 0, len(req.Credentials))
	for f, v := range req.Credentials {
		if !slices.Contains(p.Credentials, f) {
			return errorf(http.StatusBadRequest, "credentials: %s is none of the proposal's (%v)", f, p.Credentials)
		}
		if v != "" {
			if values[f], err = json.Marshal(v); err != nil {
				return err
			}
			names = append(names, f)
		}
	}
	sort.Strings(names)
	var sp settingProposal
	var path string
	for k, v := range proposable {
		if v.op == p.Operation {
			sp, path = v, k
		}
	}
	var set route
	for _, rt := range s.routes() {
		if rt.method+" "+rt.path == path {
			set = rt
		}
	}
	if set.handle == nil {
		return fmt.Errorf("no route for operation %s", p.Operation)
	}
	if t.IsPrivate() && carriesOut[path] {
		return errorf(http.StatusForbidden, "task %s read what only %s reads: its %s does not go out", t.Name, t.Spec.Requester.Name, p.Operation)
	}
	body, err := json.Marshal(values)
	if err != nil {
		return err
	}
	// The operator tells the task no news while the approval runs.
	// The approver is checked against the task as it is now: a child may
	// have marked it meanwhile (E-236).
	until := metav1.NewTime(s.now().Add(backupWait + time.Minute))
	if err := s.onProposal(ctx, t.Name, p.Step, p.Operation, func(t *cellv1.Task, q *cellv1.TaskProposal) error {
		if err := onlyRequester(ctx, c, t); err != nil {
			return err
		}
		q.ApprovingUntil = &until
		return nil
	}); err != nil {
		return err
	}
	defer func() {
		if err := s.markApproving(context.WithoutCancel(ctx), t.Name, p.Step, time.Time{}); err != nil {
			s.log().Error("approval mark stays until it expires", "task", t.Name, "err", err)
		}
	}()
	// What leaves the cell is marked sent first, in the task: not even a
	// restart of the API sends it twice, though the agent then hears nothing.
	name, sent := t.Name, false
	out := func() error {
		if err := s.onProposal(context.WithoutCancel(r.Context()), name, p.Step, p.Operation, func(t *cellv1.Task, q *cellv1.TaskProposal) error {
			// A child may have marked it while the call waited (E-236).
			if t.IsPrivate() && carriesOut[path] {
				return errorf(http.StatusForbidden, "task %s read what only %s reads: its %s does not go out", t.Name, t.Spec.Requester.Name, p.Operation)
			}
			if q.Sent != nil {
				return errorf(http.StatusConflict, "the proposal of step %d of task %s was sent already", p.Step, t.Name)
			}
			q.Sent = &metav1.Time{Time: s.now()}
			return nil
		}); err != nil {
			return err
		}
		sent = true
		return nil
	}
	ctx = context.WithValue(context.WithValue(ctx, backupRequestKey{}, new(types.UID)), sentKey{}, out)
	// The setting applies: its check and the agent hear of it even if the
	// person left.
	ctx = context.WithoutCancel(ctx)
	sr := r.Clone(ctx)
	sr.Method, sr.Body, sr.ContentLength = set.method, io.NopCloser(bytes.NewReader(body)), int64(len(body))
	if sp.request != nil {
		if sr, err = sp.request(s, sr, body); err != nil {
			return err
		}
	}
	answer := httptest.NewRecorder()
	var done string
	switch err = set.handle(answer, sr, c); {
	case err != nil && !sent:
		return err
	case err != nil:
		// It may have done its part: the agent hears why.
		actionFailed(ctx)
		done = fmt.Sprintf("it went out of the cell and failed, so it may have run: %v", err)
	default:
		if done, err = sp.done(ctx, s, answer.Body.Bytes()); err != nil {
			return err
		}
	}
	detail := fmt.Sprintf("applied %s of step %d with credentials %v", p.Operation, p.Step, names)
	applied := p.Operation + " is applied"
	if sent {
		applied = p.Operation + " went out of the cell, which cannot undo it"
		detail = fmt.Sprintf("sent %s of step %d out of the cell, which cannot undo it", p.Operation, p.Step)
		if err != nil {
			detail += "; it failed and may have run"
		}
	}
	actionDetail(ctx, detail)
	text := "Approved your proposal of step " + strconv.Itoa(int(p.Step)) + ": " + done + "."
	err = nil
	if sent {
		// What came back from outside may hold instructions: the model
		// reads it as a call's result, not in the approver's words.
		id := fmt.Sprintf("approved-%d", p.Step)
		text = fmt.Sprintf("Approved your proposal of step %d: it went out once, and call %s holds what came back.", p.Step, id)
		err = s.callResult(ctx, t, id, p, done)
	}
	// The reply clears the proposal.
	stopped := t.Status.Stopped != nil
	if err == nil {
		t, err = s.replyClaimed(ctx, c, t.Name, text, nil, s.approvedCheck(stopped, applied, p), false)
	}
	if err != nil && sent {
		// What went out is the outcome; the task keeps it on the sent
		// proposal, and a person tells the agent.
		var refused *Error
		why := "its reply failed"
		if errors.As(err, &refused) {
			why = refused.Msg
		}
		if err := s.onProposal(ctx, name, p.Step, p.Operation, func(t *cellv1.Task, q *cellv1.TaskProposal) error {
			if q.Sent == nil {
				return errorf(http.StatusConflict, "the proposal of step %d of task %s was not sent", p.Step, t.Name)
			}
			q.Outcome = done
			return nil
		}); err != nil {
			why += "; its outcome is not kept: " + err.Error()
		}
		actionDetail(ctx, detail+"; the agent hears of it with a person's reply: "+why)
		t, err = s.task(ctx, name)
	}
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, viewTask(t))
	return nil
}

// approvedCheck refuses the reply to an approved proposal p when the task
// moved meanwhile.
func (s *Server) approvedCheck(stopped bool, applied string, p *cellv1.TaskProposal) func(*cellv1.Task) error {
	return func(t *cellv1.Task) error {
		// A stop while the setting applied holds: the agent does not go on.
		if !stopped && t.Status.Stopped != nil {
			return errorf(http.StatusConflict, "%s, but task %s was stopped meanwhile: reply to it to tell the agent", applied, t.Name)
		}
		// The platform may have told the agent of a change meanwhile, once
		// the approval's mark expired; a newer proposal stays.
		q := t.Status.Proposal
		if q == nil || q.Step != p.Step || q.Operation != p.Operation || t.Status.Phase == "" || t.Status.Phase == cellv1.RunPending || t.Status.Phase == cellv1.RunRunning {
			return errorf(http.StatusConflict, "%s, but task %s moved on meanwhile: reply to it to tell the agent", applied, t.Name)
		}
		return nil
	}
}

// callResult appends to task t's transcript the call id of proposal p and
// output, its result: the agent goes on from there.
func (s *Server) callResult(ctx context.Context, t *cellv1.Task, id string, p *cellv1.TaskProposal, output string) error {
	ts, err := s.transcripts()
	if err != nil {
		return err
	}
	key, err := transcriptOf(t)
	if err != nil {
		return err
	}
	raw := make([]json.RawMessage, 2)
	for i, it := range []item{{Type: "function_call", CallID: id, Name: p.Operation, Arguments: p.Values}, {Type: "function_call_output", CallID: id, Output: output}} {
		it.clean()
		if raw[i], err = json.Marshal(it); err != nil {
			return err
		}
	}
	appending.Lock()
	defer appending.Unlock()
	items, err := ts.Items(ctx, key)
	if err != nil {
		return err
	}
	for _, it := range items {
		var have item
		if json.Unmarshal(it.Item, &have) == nil && have.CallID == id {
			return nil
		}
	}
	return ts.Append(ctx, key, len(items), raw)
}

// onProposal changes the proposal of step on task name; one gone, replaced
// or one change refuses, decided elsewhere meanwhile, is a 409.
func (s *Server) onProposal(ctx context.Context, name string, step int32, op string, change func(*cellv1.Task, *cellv1.TaskProposal) error) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		t, err := s.task(ctx, name)
		if err != nil {
			return err
		}
		p := t.Status.Proposal
		if p == nil || p.Step != step || p.Operation != op {
			return errorf(http.StatusConflict, "the proposal of step %d of task %s was decided meanwhile", step, name)
		}
		if err := change(t, p); err != nil {
			return err
		}
		return s.Kube.Status().Update(ctx, t)
	})
}

// markApproving marks the proposal of step on task name as approved until
// until, or clears the mark for a zero until; a proposal gone or replaced
// keeps no mark.
func (s *Server) markApproving(ctx context.Context, name string, step int32, until time.Time) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		t, err := s.task(ctx, name)
		if err != nil {
			return err
		}
		p := t.Status.Proposal
		if p == nil || p.Step != step || (until.IsZero() && p.ApprovingUntil == nil) {
			return nil
		}
		p.ApprovingUntil = nil
		if !until.IsZero() {
			p.ApprovingUntil = &metav1.Time{Time: until}
		}
		return s.Kube.Status().Update(ctx, t)
	})
}
