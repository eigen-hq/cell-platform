package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
	"k8s.io/client-go/util/retry"
)

// Transcripts keeps the items of task transcripts (E-98) and their steps
// (E-245) in the platform database; a task is named by its UID, so a new
// task of the same name starts empty.
type Transcripts interface {
	Append(ctx context.Context, task string, from int, items []json.RawMessage) error
	Items(ctx context.Context, task string) ([]store.Item, error)
	AddStep(ctx context.Context, task string, st store.Step, max int, repeat bool) (int, *store.Step, error)
	AnswerStep(ctx context.Context, task string, n, code int, excerpt string) error
	Steps(ctx context.Context, task string, excerpts bool) ([]store.Step, error)
	StepCounts(ctx context.Context, tasks []string) (map[string]store.StepCount, error)
}

// appending orders a transcript post after or before a claim that takes
// its task up again (E-184): a post of the run's older process either lands
// before the claim answers or reads the new attempt and is refused.
// ponytail: one lock for all tasks and one API replica (like asking); a
// Postgres advisory lock per task when the API runs more than one.
var appending sync.Mutex

// The bounds of a run of a task (E-245): at most 200 steps, 2000 items and
// 40 model turns, and a tool result reaches the model with at most 30000
// bytes.
const (
	maxItems    = 2000
	maxItemSize = 256 << 10
)

// item is one item of a transcript, named after Open Responses
// (architecture.md, Agent harness): a message, a tool call and its output,
// or the provider's reasoning, passed back unchanged.
type item struct {
	Type      string `json:"type"`
	Role      string `json:"role,omitempty"`
	Parts     []part `json:"parts,omitempty"`
	CallID    string `json:"callId,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Output    string `json:"output,omitempty"`
	Text      string `json:"text,omitempty"`
	Signature string `json:"signature,omitempty"`
}

// part is text, or a file a person sent (E-209): its ID and name.
type part struct {
	MediaType  string `json:"mediaType"`
	Text       string `json:"text"`
	Attachment string `json:"attachment,omitempty"`
	Name       string `json:"name,omitempty"`
}

// clean replaces NUL, which Postgres refuses in jsonb: a tool output that
// holds one (an app's log, say) must not fail the task.
func (it *item) clean() {
	for _, s := range []*string{&it.Type, &it.Role, &it.CallID, &it.Name, &it.Arguments, &it.Output, &it.Text, &it.Signature} {
		*s = strings.ReplaceAll(*s, "\x00", "\uFFFD")
	}
	for i := range it.Parts {
		p := &it.Parts[i]
		for _, s := range []*string{&p.MediaType, &p.Text, &p.Attachment, &p.Name} {
			*s = strings.ReplaceAll(*s, "\x00", "\uFFFD")
		}
	}
}

// check refuses an item that lacks what its kind needs. Fields of other
// kinds are kept but mean nothing.
func (it item) check() error {
	switch it.Type {
	case "message":
		if it.Role != "user" && it.Role != "assistant" {
			return errors.New("a message has role user or assistant")
		}
		if len(it.Parts) == 0 {
			return errors.New("a message has parts")
		}
		for _, p := range it.Parts {
			file := p.Attachment != "" && p.Name != "" && p.Text == "" && (p.MediaType == "text/plain" || slices.Contains(sniffed, p.MediaType))
			if !file && (p.MediaType != "text/plain" || p.Text == "" || p.Attachment != "") {
				return errors.New("a part is text/plain with text, or a file with its attachment, name and media type")
			}
		}
	case "function_call":
		if it.CallID == "" || it.Name == "" {
			return errors.New("a function_call has a callId and a name")
		}
	case "function_call_output":
		if it.CallID == "" {
			return errors.New("a function_call_output has a callId")
		}
	case "reasoning":
		if it.Text == "" && it.Signature == "" {
			return errors.New("a reasoning item has a text or a signature")
		}
	default:
		return errors.New("type must be message, function_call, function_call_output or reasoning")
	}
	return nil
}

type appendItemsRequest struct {
	// From is the position of the first item: an agent sends it again
	// after a lost answer, and the positions stored already stay.
	From  int    `json:"from"`
	Items []item `json:"items"`
	// Usage is what the model calls since the last post used (E-169).
	Usage *tokens `json:"usage"`
}

func (s *Server) transcripts() (Transcripts, error) {
	if s.Transcripts == nil {
		return nil, errorf(http.StatusServiceUnavailable, "the cell has no platform database")
	}
	return s.Transcripts, nil
}

// runStart is the position in task's transcript where its run starts.
func runStart(t *cellv1.Task) int {
	if t.Status.From == nil {
		return 0
	}
	return int(*t.Status.From)
}

// transcriptOf is the key of task's transcript.
func transcriptOf(t *cellv1.Task) (string, error) {
	if t.UID == "" {
		return "", errors.New("task " + t.Name + " has no UID")
	}
	return string(t.UID), nil
}

// appendItems records items of the transcript of the task the caller is
// working on.
func (s *Server) appendItems(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ts, err := s.transcripts()
	if err != nil {
		return err
	}
	var req appendItemsRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if len(req.Items) == 0 || req.From < 0 {
		return errorf(http.StatusBadRequest, "send 1 or more items at positions from 0")
	}
	// A bound far above any model call's keeps sums from overflowing.
	if u := req.Usage; u != nil && (u.Input < 0 || u.Output < 0 || u.Input > 1e9 || u.Output > 1e9 || len(u.Call) > 64) {
		return errorf(http.StatusBadRequest, "usage: 0 to 1e9 tokens, a call name of at most 64 characters")
	}
	raw := make([]json.RawMessage, len(req.Items))
	for i, it := range req.Items {
		it.clean()
		if err := it.check(); err != nil {
			return errorf(http.StatusBadRequest, "item %d: %v", i, err)
		}
		if raw[i], err = json.Marshal(it); err != nil {
			return err
		}
		if len(raw[i]) > maxItemSize {
			return errorf(http.StatusBadRequest, "item %d has %d bytes, at most %d", i, len(raw[i]), maxItemSize)
		}
	}
	appending.Lock()
	defer appending.Unlock()
	t, err := s.task(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	if t.Status.Assignee != c.Username {
		return errorf(http.StatusConflict, "task %s is not running for you (phase %s, assignee %q)", t.Name, t.Status.Phase, t.Status.Assignee)
	}
	if run := runStart(t); req.From+len(req.Items)-run > maxItems {
		return errorf(http.StatusConflict, "task %s: a run holds at most %d items; this one starts at position %d", t.Name, maxItems, run)
	}
	key, err := transcriptOf(t)
	if err != nil {
		return err
	}
	// A call that ended after a person stopped the task was paid for all
	// the same: its usage counts, its turn does not go in.
	if err := s.recordUsage(r.Context(), t, key, req); err != nil {
		return err
	}
	s.warnLater(r.Context())
	if t.Status.Phase != cellv1.RunRunning {
		return errorf(http.StatusConflict, "task %s is not running for you (phase %s, assignee %q)", t.Name, t.Status.Phase, t.Status.Assignee)
	}
	if err := superseded(r, t); err != nil {
		return err
	}
	if t.IsPrivate() {
		// Only positions not stored yet: a post sent again after a lost
		// answer goes through.
		// ponytail: reads the whole transcript of a private task per post,
		// at most 200 items.
		have, err := ts.Items(r.Context(), key)
		if err != nil {
			return err
		}
		if dropped(t, req.Items[min(max(len(have)-req.From, 0), len(req.Items)):]) {
			return errorf(http.StatusConflict, "task %s read what only %s reads since the agent fetched a message another person sent: that message no longer reaches it", t.Name, t.Spec.Requester.Name)
		}
	}
	if err := ts.Append(r.Context(), key, req.From, raw); err != nil {
		if errors.Is(err, store.ErrGap) {
			return errorf(http.StatusConflict, "task %s: %v", t.Name, err)
		}
		return err
	}
	// The agent read the messages queued for it (E-218): each leaves the
	// queue as it goes in.
	if read(t.Status.Queued, req.Items) > 0 {
		name := t.Name
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			t, err := s.task(r.Context(), name)
			if err != nil {
				return err
			}
			t.Status.Queued = t.Status.Queued[read(t.Status.Queued, req.Items):]
			return s.Kube.Status().Update(r.Context(), t)
		}); err != nil {
			return err
		}
	}
	s.grown.send(t.Name)
	s.turns.grew(key)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// read counts the queued messages, oldest first, that items hold: a
// person's message with the same author and text.
func read(q []cellv1.TaskReply, items []item) int {
	n := 0
	for _, it := range items {
		if n < len(q) && it.Type == "message" && it.Role == "user" && it.Name == q[n].By && len(it.Parts) > 0 && it.Parts[0].Text == q[n].Text {
			n++
		}
	}
	return n
}

// dropped tells whether items hold a person's message that is neither
// queued for private task t nor a reply it keeps: one the agent fetched
// before t was marked, which the mark dropped (E-236).
func dropped(t *cellv1.Task, items []item) bool {
	n, q := 0, t.Status.Queued
	for _, it := range items {
		if it.Type != "message" || it.Role != "user" || it.Name == "" {
			continue
		}
		text := ""
		if len(it.Parts) > 0 {
			text = it.Parts[0].Text
		}
		switch r := t.Status.Reply; {
		case n < len(q) && it.Name == q[n].By && text == q[n].Text:
			n++
		case strings.HasPrefix(it.Name, cell.AgentPrefix), r != nil && it.Name == r.By && text == r.Text && !others(t, *r):
		default:
			return true
		}
	}
	return false
}

// recordUsage keeps what the agent's model calls used, once per position
// and call: an agent that sends again after a lost answer is not counted
// twice.
func (s *Server) recordUsage(ctx context.Context, t *cellv1.Task, key string, req appendItemsRequest) error {
	a := agentOf(ctx)
	if req.Usage == nil || s.Usage == nil || a == nil || req.Usage.Input+req.Usage.Output == 0 {
		return nil
	}
	model := req.Usage.Model
	if model == "" {
		v, _, err := s.models(ctx)
		if err != nil {
			return err
		}
		m, err := s.modelFor(ctx, a, t.Name)
		if err != nil {
			return err
		}
		model = cell.ProviderModel(cmp.Or(m, v.Model))
	}
	// A person's task counts toward their departments (E-284).
	requester := ""
	if t.Spec.Requester.Kind == "Human" {
		requester = t.Spec.Requester.Name
	}
	return s.Usage.RecordUsage(ctx, store.Usage{Task: key, Seq: req.From, Call: req.Usage.Call, Agent: a.Name, Model: model,
		Input: req.Usage.Input, Output: req.Usage.Output, Requester: requester})
}

// listItems is a task's transcript, for people who may read the task and
// for the agent it runs for: it holds the outputs of that agent's tools,
// which another agent may not be allowed to call.
func (s *Server) listItems(w http.ResponseWriter, r *http.Request, c *Caller) error {
	ts, err := s.transcripts()
	if err != nil {
		return err
	}
	t, err := s.task(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	if agentOf(r.Context()) != nil && t.Status.Assignee != c.Username {
		return errorf(http.StatusForbidden, "an agent reads only the transcripts of its own tasks")
	}
	key, err := transcriptOf(t)
	if err != nil {
		return err
	}
	items, err := ts.Items(r.Context(), key)
	if err != nil {
		return err
	}
	if items == nil {
		items = []store.Item{}
	}
	writeJSON(w, http.StatusOK, items)
	return nil
}
