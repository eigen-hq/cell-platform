package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// Remote agents (E-146): agents outside the cell that the cell's agents ask
// over A2A. An admin registers one with the agents that may ask it.

// remoteAgentsSecret holds each remote agent's credential under its name,
// as JSON {url, token}: the token goes only to the URL it was saved for.
const remoteAgentsSecret = "cell-remote-agents"

// remoteWait is how long sendRemoteMessage waits for the remote run to
// answer: below the minute an agent waits for the API.
var remoteWait = 45 * time.Second

// remoteMu keeps changes to remote agents and their tokens in order.
// ponytail: one lock in the process, enough for the single API replica;
// a lease if the API ever runs more.
var remoteMu sync.Mutex

// remoteClient calls only the URL an admin registered: it follows no
// redirect.
var remoteClient = &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

var (
	remoteName  = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`)
	remoteAgent = regexp.MustCompile(`^(\*|[a-z]([a-z0-9-]{0,28}[a-z0-9])?)$`)
	remoteToken = regexp.MustCompile(`^[\x21-\x7e]+$`)
)

type remoteCred struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	// ID binds an MCP server's endpoint to its resource (E-163).
	ID string `json:"id,omitempty"`
}

type remoteAgentView struct {
	Name        string   `json:"name"`
	URL         string   `json:"url"`
	Description string   `json:"description"`
	Agents      []string `json:"agents"`
	// Credential tells whether a token goes with each call.
	Credential bool `json:"credential"`
}

func remoteView(ra *cellv1.RemoteAgent, creds map[string]remoteCred) remoteAgentView {
	c, ok := creds[ra.Name]
	return remoteAgentView{Name: ra.Name, URL: ra.Spec.URL, Description: ra.Spec.Description, Agents: orEmpty(ra.Spec.Agents),
		Credential: ok && c.URL == ra.Spec.URL}
}

// creds reads the credentials in a Secret of the API, such as
// remoteAgentsSecret; a cell without any has no Secret.
func (s *Server) creds(ctx context.Context, secretName string) (map[string]remoteCred, error) {
	var secret corev1.Secret
	err := s.Kube.Get(ctx, client.ObjectKey{Namespace: cell.SystemNamespace, Name: secretName}, &secret)
	if apierrors.IsNotFound(err) {
		return map[string]remoteCred{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]remoteCred{}
	for name, v := range secret.Data {
		var c remoteCred
		if err := json.Unmarshal(v, &c); err != nil {
			return nil, fmt.Errorf("secret %s, key %s: %w", secretName, name, err)
		}
		out[name] = c
	}
	return out, nil
}

// setCred saves the credential of name in a Secret of the API, or removes
// it for nil. Each call changes only its own key.
func (s *Server) setCred(ctx context.Context, secretName, name string, c *remoteCred) error {
	var v []byte
	if c != nil {
		var err error
		if v, err = json.Marshal(c); err != nil {
			return err
		}
	}
	return s.setSecretKey(ctx, secretName, name, v)
}

// setSecretKey sets one key of a Secret of the API, or removes it for nil.
func (s *Server) setSecretKey(ctx context.Context, secretName, key string, v []byte) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cell.SystemNamespace, Name: secretName}}
	patch, err := json.Marshal(map[string]any{"data": map[string]any{key: v}})
	if err != nil {
		return err
	}
	err = s.Kube.Patch(ctx, secret, client.RawPatch(types.MergePatchType, patch))
	if apierrors.IsNotFound(err) {
		if v == nil {
			return nil
		}
		secret.Type, secret.Data = corev1.SecretTypeOpaque, map[string][]byte{key: v}
		err = s.Kube.Create(ctx, secret)
		if apierrors.IsAlreadyExists(err) {
			err = s.Kube.Patch(ctx, secret, client.RawPatch(types.MergePatchType, patch))
		}
	}
	return err
}

// listRemoteAgents lists the remote agents; an agent sees only those it
// may ask.
func (s *Server) listRemoteAgents(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var list cellv1.RemoteAgentList
	if err := s.Kube.List(r.Context(), &list); err != nil {
		return err
	}
	creds, err := s.creds(r.Context(), remoteAgentsSecret)
	if err != nil {
		return err
	}
	out := []remoteAgentView{}
	for i := range list.Items {
		if ra := &list.Items[i]; allowed(r.Context(), ra.Spec.Allows) {
			out = append(out, remoteView(ra, creds))
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// setRemoteAgent registers a remote agent or changes it. The token stays
// only while the URL does: a new URL needs it again.
func (s *Server) setRemoteAgent(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var req outsideSpec
	if err := readJSON(r, &req); err != nil {
		return err
	}
	name := r.PathValue("name")
	if err := req.check(name, "the agent's A2A endpoint", false); err != nil {
		return err
	}
	ctx := r.Context()
	remoteMu.Lock()
	defer remoteMu.Unlock()
	var ra cellv1.RemoteAgent
	err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &ra)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	oldURL := ra.Spec.URL
	// The remote agent first, its token after: a failed write leaves the
	// token as it was, and a token not yet moved to a new URL is refused
	// rather than sent there.
	ra.Spec = cellv1.RemoteAgentSpec{URL: req.URL, Description: req.Description, Agents: req.Agents}
	if exists {
		err = s.Kube.Update(ctx, &ra)
	} else {
		ra.Name = name
		err = s.Kube.Create(ctx, &ra)
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		return errorf(http.StatusConflict, "remote agent %s changed meanwhile; try again", name)
	}
	if err != nil {
		return err
	}
	creds, err := s.saveCred(ctx, remoteAgentsSecret, name, req, exists, oldURL)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, remoteView(&ra, creds))
	return nil
}

// outsideSpec is what an admin sets of something outside the cell that
// the cell's agents call: a remote agent or an MCP server.
type outsideSpec struct {
	URL         string   `json:"url"`
	Description string   `json:"description"`
	Agents      []string `json:"agents"`
	// Token: omitted keeps it for the same URL, "" removes it.
	Token *string `json:"token"`
}

// safeURL tells whether raw is an https URL of at most 512 characters
// without login or fragment, and without a query unless query.
func safeURL(raw string, query bool) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == "" && (query || u.RawQuery == "" && !u.ForceQuery) &&
		len(raw) <= 512 && !strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r >= 0x7f })
}

// check checks q for name. A URL with a query is only for an endpoint kept
// in a Secret, as a query may carry a key.
func (q outsideSpec) check(name, endpoint string, query bool) error {
	if !remoteName.MatchString(name) {
		return errorf(http.StatusBadRequest, "name: a lowercase name of at most 40 characters")
	}
	if !safeURL(q.URL, query) {
		return errorf(http.StatusBadRequest, "url: %s, an https URL without login%s or fragment", endpoint, map[bool]string{false: ", query"}[query])
	}
	if len(q.Description) > 1024 {
		return errorf(http.StatusBadRequest, "description: at most 1024 characters")
	}
	if i := slices.IndexFunc(q.Agents, func(a string) bool { return !remoteAgent.MatchString(a) }); i >= 0 {
		return errorf(http.StatusBadRequest, "agents: names of the cell's agents or *, not %q", q.Agents[i])
	}
	if q.Token != nil && *q.Token != "" && (len(*q.Token) > 4096 || !remoteToken.MatchString(*q.Token)) {
		return errorf(http.StatusBadRequest, "token: 1 to 4096 printable characters without spaces")
	}
	return nil
}

// saveCred applies the token of q after the resource it belongs to was
// written: a token is saved for the URL, an omitted one stays only for the
// same URL, "" removes it. It gives the credentials as they are now.
func (s *Server) saveCred(ctx context.Context, secretName, name string, q outsideSpec, existed bool, oldURL string) (map[string]remoteCred, error) {
	creds, err := s.creds(ctx, secretName)
	if err != nil {
		return nil, err
	}
	switch old, had := creds[name]; {
	case q.Token != nil && *q.Token != "":
		err = s.setCred(ctx, secretName, name, &remoteCred{URL: q.URL, Token: *q.Token})
	case q.Token == nil && existed && had && oldURL == q.URL && old.URL == q.URL:
		return creds, nil
	case had:
		err = s.setCred(ctx, secretName, name, nil)
	default:
		return creds, nil
	}
	if err != nil {
		return nil, err
	}
	return s.creds(ctx, secretName)
}

// removeRemoteAgent removes a remote agent, its credential first: one made
// again with the name starts without it.
func (s *Server) removeRemoteAgent(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	name := r.PathValue("name")
	remoteMu.Lock()
	defer remoteMu.Unlock()
	if err := s.setCred(r.Context(), remoteAgentsSecret, name, nil); err != nil {
		return err
	}
	err := s.Kube.Delete(r.Context(), &cellv1.RemoteAgent{ObjectMeta: metav1.ObjectMeta{Name: name}})
	if apierrors.IsNotFound(err) {
		return errorf(http.StatusNotFound, "no remote agent %q", name)
	}
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// remote is the remote agent of the path if the caller may ask it, with
// its credential.
func (s *Server) remote(ctx context.Context, name string) (*cellv1.RemoteAgent, remoteCred, error) {
	var ra cellv1.RemoteAgent
	err := s.Kube.Get(ctx, client.ObjectKey{Name: name}, &ra)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, remoteCred{}, err
	}
	// An agent not listed learns nothing of it, as in the list.
	if err != nil || !ra.DeletionTimestamp.IsZero() || !allowed(ctx, ra.Spec.Allows) {
		return nil, remoteCred{}, errorf(http.StatusNotFound, "no remote agent %q", name)
	}
	c, err := s.credFor(ctx, name, ra.Spec.URL)
	if err != nil {
		return nil, remoteCred{}, err
	}
	return &ra, c, nil
}

// credFor is the credential of name if it was saved for the URL it is
// registered with now.
func (s *Server) credFor(ctx context.Context, name, url string) (remoteCred, error) {
	creds, err := s.creds(ctx, remoteAgentsSecret)
	if err != nil {
		return remoteCred{}, err
	}
	c, ok := creds[name]
	if ok && c.URL != url {
		return remoteCred{}, errorf(http.StatusConflict, "the token of remote agent %s was saved for another URL; an admin sets it again", name)
	}
	return c, nil
}

// remoteRun is a run of a remote agent as the cell's agents read it.
type remoteRun struct {
	// Text comes first: an agent's tool result keeps the end of a long
	// body, so the ids and the state outlast the cut.
	Text      string `json:"text"`
	ID        string `json:"id,omitempty"`
	ContextID string `json:"contextId,omitempty"`
	State     string `json:"state"`
	// Question names what a child task asks (E-170): an answer names it
	// back, so it cannot land on a later question.
	Question string `json:"question,omitempty"`
}

// settled tells whether a run's state will not change without the caller:
// it ended, or it asks back.
func (r remoteRun) settled() bool { return a2aSettled(r.State) }

func (r remoteRun) failed() bool {
	return r.State == "TASK_STATE_FAILED" || r.State == "TASK_STATE_REJECTED"
}

type remoteTask struct {
	ID        string `json:"id"`
	ContextID string `json:"contextId"`
	Status    struct {
		State   string `json:"state"`
		Message *struct {
			Parts []a2aPart `json:"parts"`
		} `json:"message"`
	} `json:"status"`
	Artifacts []struct {
		Parts []a2aPart `json:"parts"`
	} `json:"artifacts"`
}

func (t remoteTask) run() remoteRun {
	var parts []a2aPart
	if t.Status.Message != nil {
		parts = t.Status.Message.Parts
	}
	for _, a := range t.Artifacts {
		parts = append(parts, a.Parts...)
	}
	return remoteRun{ID: t.ID, ContextID: t.ContextID, State: t.Status.State, Text: texts(parts)}
}

// texts joins the text parts; other parts are left out.
func texts(parts []a2aPart) string {
	var out []string
	for _, p := range parts {
		if p.Text != "" {
			out = append(out, p.Text)
		}
	}
	return strings.Join(out, "\n\n")
}

// remoteCall makes one JSON-RPC call. The remote's words reach the agent
// only from a JSON-RPC error, cut short.
func (s *Server) remoteCall(ctx context.Context, ra *cellv1.RemoteAgent, c remoteCred, method string, params any) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ra.Spec.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("A2A-Version", "1.0")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := remoteClient.Do(req)
	if err != nil {
		return nil, errorf(http.StatusBadGateway, "remote agent %s did not answer: %v", ra.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errorf(http.StatusBadGateway, "remote agent %s answered HTTP %d", ra.Name, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if err != nil {
		return nil, errorf(http.StatusBadGateway, "remote agent %s: %v", ra.Name, err)
	}
	if len(raw) > 1<<20 {
		return nil, errorf(http.StatusBadGateway, "remote agent %s answered more than 1 MiB", ra.Name)
	}
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Error == nil && len(out.Result) == 0 {
		return nil, errorf(http.StatusBadGateway, "remote agent %s gave no JSON-RPC answer", ra.Name)
	}
	if e := out.Error; e != nil {
		msg := strings.ToValidUTF8(e.Message, "")
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if e.Code == a2aTaskNotFound {
			return nil, errorf(http.StatusNotFound, "remote agent %s: %s", ra.Name, msg)
		}
		return nil, errorf(http.StatusBadGateway, "remote agent %s refused (%d): %s", ra.Name, e.Code, msg)
	}
	return out.Result, nil
}

func (s *Server) remoteGet(ctx context.Context, ra *cellv1.RemoteAgent, c remoteCred, id string) (remoteRun, error) {
	res, err := s.remoteCall(ctx, ra, c, "GetTask", map[string]any{"id": id})
	if err != nil {
		return remoteRun{}, err
	}
	var t remoteTask
	if err := json.Unmarshal(res, &t); err != nil || t.ID == "" {
		return remoteRun{}, errorf(http.StatusBadGateway, "remote agent %s answered no task", ra.Name)
	}
	return t.run(), nil
}

// sendRemoteMessage asks a remote agent and waits a while for the answer.
// A run that is still working comes back with its id, to read later with
// getRemoteTask; contextId and taskId go on with a conversation.
func (s *Server) sendRemoteMessage(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	var body struct {
		Text      string `json:"text"`
		ContextID string `json:"contextId"`
		TaskID    string `json:"taskId"`
	}
	if err := readJSON(r, &body); err != nil {
		return err
	}
	if strings.TrimSpace(body.Text) == "" || len(body.Text) > 64<<10 || len(body.ContextID) > 256 || len(body.TaskID) > 256 {
		return errorf(http.StatusBadRequest, "text: 1 byte to 64 KiB; contextId and taskId: at most 256 characters")
	}
	ra, c, err := s.remote(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	if err := s.ownRun(r.Context(), ra, "remote-task", body.TaskID); err != nil {
		return err
	}
	if err := s.ownRun(r.Context(), ra, "remote-context", body.ContextID); err != nil {
		return err
	}
	if err := s.stillOpen(r.Context()); err != nil { // after the lookups (E-236)
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), remoteWait)
	defer cancel()
	msg := map[string]any{"messageId": rand.Text(), "role": "ROLE_USER", "parts": []a2aPart{{body.Text}}}
	if body.ContextID != "" {
		msg["contextId"] = body.ContextID
	}
	if body.TaskID != "" {
		msg["taskId"] = body.TaskID
	}
	res, err := s.remoteCall(ctx, ra, c, "SendMessage", map[string]any{"message": msg, "configuration": map[string]any{"returnImmediately": true}})
	if err != nil {
		return err
	}
	var sent struct {
		Task    *remoteTask `json:"task"`
		Message *struct {
			ContextID string    `json:"contextId"`
			Parts     []a2aPart `json:"parts"`
		} `json:"message"`
	}
	var run remoteRun
	switch err := json.Unmarshal(res, &sent); {
	case err == nil && sent.Task != nil && sent.Task.ID != "":
		run = sent.Task.run()
	case err == nil && sent.Message != nil:
		// A direct answer is final: there is no task to read later.
		run = remoteRun{ContextID: sent.Message.ContextID, State: "TASK_STATE_COMPLETED", Text: texts(sent.Message.Parts)}
	default:
		return errorf(http.StatusBadGateway, "remote agent %s answered neither a task nor a message", ra.Name)
	}
	var mine []string
	if run.ID != "" {
		actionDetail(r.Context(), "remote task "+run.ID)
		mine = append(mine, runTarget("remote-task", ra, run.ID))
	}
	if run.ContextID != "" {
		mine = append(mine, runTarget("remote-context", ra, run.ContextID))
	}
	// A replay of this call after the agent restarts finds the run by its
	// key (E-184).
	if k := taskOf(r.Context()).Key; k != "" && len(mine) > 0 {
		mine = append(mine, "call/"+k)
	}
	if len(mine) > 0 {
		if err := s.affectsNow(r.Context(), mine...); err != nil {
			return errorf(http.StatusServiceUnavailable, "remote task %s (context %s) was accepted, but this task could not record it, so it cannot read it later: %v", run.ID, run.ContextID, err)
		}
	}
	for !run.settled() {
		select {
		case <-ctx.Done():
		case <-time.After(a2aPoll):
			next, err := s.remoteGet(ctx, ra, c, run.ID)
			if err == nil {
				run = next
				continue
			}
			if ctx.Err() == nil {
				// The remote works on: say which run to read later.
				e := errorf(http.StatusBadGateway, "%v", err)
				errors.As(err, &e)
				return errorf(e.Status, "remote task %s (context %s) was accepted, but reading it failed: %s", run.ID, run.ContextID, e.Msg)
			}
		}
		break
	}
	if run.failed() {
		actionFailed(r.Context())
	}
	writeJSON(w, http.StatusOK, run)
	return nil
}

// runTarget names a run or a context of a remote agent in the action
// record of the send that started it. The mark of the registration and
// its URL keeps an id apart from the same id at a remote made again or
// moved to another URL.
func runTarget(kind string, ra *cellv1.RemoteAgent, id string) string {
	mark := sha256.Sum256([]byte(string(ra.UID) + " " + ra.Spec.URL))
	return kind + "/" + ra.Name + ":" + id + "@" + hex.EncodeToString(mark[:6])
}

// fromTarget reads a runTarget of the kind back as the remote agent and the id.
func fromTarget(kind, target string) (ra, id string, ok bool) {
	rest, ok := strings.CutPrefix(target, kind+"/")
	ra, rest, cut := strings.Cut(rest, ":")
	i := strings.LastIndex(rest, "@")
	if !ok || !cut || i < 0 {
		return "", "", false
	}
	return ra, rest[:i], true
}

// ownRun refuses an agent a run or a context of a remote agent that its
// task did not start: the remote knows the cell only by one token, so
// without this a task could read what another person's task asked. The
// action records of the task's sends hold what it started. A person
// works in no task and reads them all.
func (s *Server) ownRun(ctx context.Context, ra *cellv1.RemoteAgent, kind, id string) error {
	if id == "" || agentOf(ctx) == nil {
		return nil
	}
	if s.Actions == nil {
		return errorf(http.StatusServiceUnavailable, "no action record to tell which task started %s %s", kind, id)
	}
	found, err := s.Actions.Actions(ctx, store.ActionFilter{Task: taskOf(ctx).Name, Target: runTarget(kind, ra, id), Limit: 1})
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return errorf(http.StatusNotFound, "no %s %s of %s started in this task", kind, id, ra.Name)
	}
	return nil
}

// getRemoteTask reads a run of a remote agent.
func (s *Server) getRemoteTask(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	ra, c, err := s.remote(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	if err := s.ownRun(r.Context(), ra, "remote-task", r.PathValue("id")); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), remoteWait)
	defer cancel()
	run, err := s.remoteGet(ctx, ra, c, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, run)
	return nil
}
