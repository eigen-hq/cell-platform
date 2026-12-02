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

	cellv1 "github.com/eigen-hq/cell-platform/api/v1alpha1"
	"github.com/eigen-hq/cell-platform/internal/cell"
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
	// enters for them.
	check func(body []byte) (values any, credentials []string, err error)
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
			return "the model provider is saved; the model gateway takes it up shortly, so a model call right away may still go to the one before", nil
		}},
}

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
	q.Provider, q.BaseURL, q.Model = p.Provider, p.BaseURL, p.Model
	if q.BaseURL == "" && q.Provider == cell.ProviderAnthropic {
		q.BaseURL = anthropicURL
	}
	return q, []string{"apiKey"}, nil
}

type proposalView struct {
	Operation   string          `json:"operation"`
	Values      json.RawMessage `json:"values"`
	Credentials []string        `json:"credentials"`
	Step        int32           `json:"step"`
	At          time.Time       `json:"at"`
}

func viewProposal(p *cellv1.TaskProposal) *proposalView {
	if p == nil {
		return nil
	}
	v := &proposalView{Operation: p.Operation, Values: json.RawMessage(p.Values), Credentials: p.Credentials, Step: p.Step, At: p.At.Time}
	if v.Credentials == nil {
		v.Credentials = []string{}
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
	if len(raw) > 16384 {
		return errorf(http.StatusBadRequest, "the proposal has %d bytes, at most 16384", len(raw))
	}
	ref := taskOf(r.Context())
	p := &cellv1.TaskProposal{Operation: sp.op, Values: string(raw), Credentials: need, Step: int32(ref.Step), At: metav1.NewTime(s.now())}
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		t, err := s.task(r.Context(), ref.Name)
		if err != nil {
			return err
		}
		// One setting at a time: a person decides on it as a whole. The
		// agent may revise its proposal of the same setting.
		if q := t.Status.Proposal; q != nil && q.Operation != sp.op {
			return errorf(http.StatusConflict, "task %s holds your proposal %s of step %d: answer, and propose %s after the person decided on it", ref.Name, q.Operation, q.Step, sp.op)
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
	p := t.Status.Proposal
	if p == nil {
		return errorf(http.StatusConflict, "task %s has no proposal", t.Name)
	}
	if p.Step != req.Step {
		return errorf(http.StatusConflict, "the proposal of task %s is that of step %d now: look at it again", t.Name, p.Step)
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
	body, err := json.Marshal(values)
	if err != nil {
		return err
	}
	// The operator tells the task no news while the approval runs.
	if err := s.markApproving(ctx, t.Name, p.Step, s.now().Add(backupWait+time.Minute)); err != nil {
		return err
	}
	defer func() {
		if err := s.markApproving(context.WithoutCancel(ctx), t.Name, p.Step, time.Time{}); err != nil {
			s.log().Error("approval mark stays until it expires", "task", t.Name, "err", err)
		}
	}()
	ctx = context.WithValue(ctx, backupRequestKey{}, new(types.UID))
	sr := r.Clone(ctx)
	sr.Method, sr.Body, sr.ContentLength = set.method, io.NopCloser(bytes.NewReader(body)), int64(len(body))
	answer := httptest.NewRecorder()
	if err := set.handle(answer, sr, c); err != nil {
		return err
	}
	// The setting applies: its check and the agent hear of it even if the
	// person left.
	ctx = context.WithoutCancel(ctx)
	done, err := sp.done(ctx, s, answer.Body.Bytes())
	if err != nil {
		return err
	}
	actionDetail(ctx, fmt.Sprintf("applied %s of step %d with credentials %v", p.Operation, p.Step, names))
	text := "Approved your proposal of step " + strconv.Itoa(int(p.Step)) + ": " + done + "."
	// The reply clears the proposal.
	stopped := t.Status.Stopped != nil
	t, err = s.replyClaimed(ctx, c, t.Name, text, func(t *cellv1.Task) error {
		// A stop while the setting applied holds: the agent does not go on.
		if !stopped && t.Status.Stopped != nil {
			return errorf(http.StatusConflict, "%s is applied, but task %s was stopped meanwhile: reply to it to tell the agent", p.Operation, t.Name)
		}
		// The platform may have told the agent of a change meanwhile, once
		// the approval's mark expired; a newer proposal stays.
		q := t.Status.Proposal
		if q == nil || q.Step != p.Step || q.Operation != p.Operation || t.Status.Phase == "" || t.Status.Phase == cellv1.RunPending || t.Status.Phase == cellv1.RunRunning {
			return errorf(http.StatusConflict, "%s is applied, but task %s moved on meanwhile: reply to it to tell the agent", p.Operation, t.Name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, viewTask(t))
	return nil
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
