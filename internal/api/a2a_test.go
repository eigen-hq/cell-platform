package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// rpc calls method of agent's A2A endpoint and returns the JSON-RPC answer.
func (h *harness) rpc(agent, token, method string, params any) any {
	h.t.Helper()
	code, body := h.do("POST", "/v0/agents/"+agent+"/a2a", token, map[string]any{"jsonrpc": "2.0", "id": 7, "method": method, "params": params})
	if code != 200 || field(body, "id") != float64(7) {
		h.t.Fatalf("%s: %d %v", method, code, body)
	}
	return body
}

func rpcCode(body any) any { return field(body, "error", "code") }

func message(text string, ids ...string) map[string]any {
	m := map[string]any{"messageId": "m-" + text, "role": "ROLE_USER", "parts": []any{map[string]any{"text": text}}}
	if len(ids) > 0 {
		m["contextId"] = ids[0]
	}
	if len(ids) > 1 {
		m["taskId"] = ids[1]
	}
	return m
}

// a2aHarness is a harness whose fake cluster gives what it creates a UID,
// which replies need, and a time, and that keeps transcripts and actions.
func a2aHarness(t *testing.T, objs ...client.Object) *harness {
	t.Helper()
	var h *harness
	uid := interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		obj.SetUID(types.UID(fmt.Sprintf("u-%p", obj)))
		obj.SetCreationTimestamp(metav1.NewTime(h.server.Now()))
		return c.Create(ctx, obj, opts...)
	}}
	h = newHarnessWith(t, uid, objs...)
	mem := &store.Memory{}
	h.server.Transcripts, h.server.Actions = mem, mem
	return h
}

// rpcStream calls a streaming method of agent's A2A endpoint as admin and
// returns the results of its events; the channel closes with the stream.
func (h *harness) rpcStream(agent, method string, params any) <-chan any {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	h.t.Cleanup(cancel)
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": method, "params": params})
	req, _ := http.NewRequestWithContext(ctx, "POST", h.srv.URL+"/v0/agents/"+agent+"/a2a", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer admin")
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		data, _ := io.ReadAll(resp.Body)
		h.t.Fatalf("%s: %d %s", method, resp.StatusCode, data)
	}
	h.validate(req, raw, resp, nil)
	out := make(chan any, 100)
	go func() {
		defer close(out)
		defer func() { _ = resp.Body.Close() }()
		lines := bufio.NewScanner(resp.Body)
		for lines.Scan() {
			if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
				var e any
				if err := json.Unmarshal([]byte(data), &e); err != nil || field(e, "id") != float64(7) || field(e, "result") == nil {
					h.t.Errorf("%s event: %s", method, data)
					return
				}
				out <- field(e, "result")
			}
		}
	}()
	return out
}

// recv is the next event of a stream, nil once it ended.
func recv(t *testing.T, events <-chan any) any {
	t.Helper()
	select {
	case e := <-events:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	return nil
}

// phase moves the current run of task name to phase, with result.
func (h *harness) phase(name string, phase cellv1.RunPhase, result string) {
	h.t.Helper()
	var tk cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: name}, &tk); err != nil {
		h.t.Fatal(err)
	}
	tk.Status.Phase, tk.Status.Result = phase, result
	if phase == cellv1.RunSucceeded || phase == cellv1.RunFailed {
		at := metav1.NewTime(h.server.Now())
		tk.Status.FinishedAt = &at
	}
	if err := h.kube.Status().Update(context.Background(), &tk); err != nil {
		h.t.Fatal(err)
	}
}

// An A2A caller asks an agent about the cell (E-145): the card says where
// and how to log in, a message opens a task only that agent takes, a
// reply in the context is the next run, and every method sees only the
// tasks callers addressed to the agent of the path.
func TestA2A(t *testing.T) {
	other := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-1"}, Spec: cellv1.AgentSpec{Kinds: []string{"ask"}, Apps: []string{"*"}}}
	narrow := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "narrow", UID: "narrow-1"}, Spec: cellv1.AgentSpec{Kinds: []string{"diagnose"}, Apps: []string{"*"}}}
	h := a2aHarness(t, other, narrow)
	mem := h.server.Actions.(*store.Memory)
	// Every look at the clock is a minute later.
	var minutes atomic.Int64
	h.server.Now = func() time.Time { return time.Date(2026, 11, 19, 12, int(minutes.Add(1)), 0, 0, time.UTC) }
	card := "/v0/agents/ops/a2a/.well-known/agent-card.json"
	if code, _ := h.do("GET", card, "", nil); code != 404 {
		t.Errorf("card without A2A: %d", code)
	}
	h.server.A2A = &A2A{URL: "https://api.cell.localhost", OpenIDConfig: "https://auth.cell.localhost/application/o/cell-api/.well-known/openid-configuration"}
	code, body := h.do("GET", card, "", nil)
	if code != 200 || field(nth(field(body, "supportedInterfaces"), 0), "url") != "https://api.cell.localhost/v0/agents/ops/a2a" ||
		field(body, "securitySchemes", "cell", "openIdConnectSecurityScheme", "openIdConnectUrl") != h.server.A2A.OpenIDConfig {
		t.Errorf("card: %d %v", code, body)
	}
	if code, _ := h.do("GET", "/v0/agents/narrow/a2a/.well-known/agent-card.json", "", nil); code != 404 {
		t.Errorf("card of an agent that takes no asks: %d", code)
	}
	if code, _ := h.do("POST", "/v0/agents/ops/a2a", "viewer", map[string]any{"jsonrpc": "2.0", "id": 7, "method": "GetTask"}); code != 403 {
		t.Errorf("viewer calls an agent: %d", code)
	}
	for method, want := range map[string]float64{"Nope": rpcNoMethod, "GetExtendedAgentCard": a2aUnsupported} {
		if got := rpcCode(h.rpc("ops", "admin", method, map[string]any{})); got != want {
			t.Errorf("%s: %v, want %v", method, got, want)
		}
	}
	file := map[string]any{"messageId": "f", "role": "ROLE_USER", "parts": []any{map[string]any{"url": "https://x/y.pdf"}}}
	if got := rpcCode(h.rpc("ops", "admin", "SendMessage", map[string]any{"message": file})); got != float64(a2aContentType) {
		t.Errorf("file part: %v", got)
	}

	// A new message: an ask task for ops alone, run 1.
	body = h.rpc("ops", "admin", "SendMessage", map[string]any{"message": message("which machine is fullest?"), "configuration": map[string]any{"returnImmediately": true}})
	task := field(body, "result", "task")
	ctx := fmt.Sprint(field(task, "contextId"))
	run1 := ctx + "-1"
	if field(task, "id") != run1 || field(task, "status", "state") != "TASK_STATE_SUBMITTED" {
		t.Fatalf("send: %v", body)
	}
	if code, body := h.do("GET", "/v0/tasks/"+ctx, "admin", nil); code != 200 || field(body, "agent") != "ops" || field(body, "requester", "name") != "admin-user" {
		t.Errorf("task: %d %v", code, body)
	}
	// An outside agent's words: its task's changes wait for a person.
	var sent cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: ctx}, &sent); err != nil || sent.Annotations[assistantAnnotation] != "true" {
		t.Errorf("task not marked: %v %v", err, sent.Annotations)
	}
	if code, _ := h.do("POST", "/v0/tasks/"+ctx+"/claim", "agent-other", nil); code != 409 {
		t.Errorf("another agent claims: %d", code)
	}
	if got := rpcCode(h.rpc("other", "admin", "GetTask", map[string]any{"id": run1})); got != float64(a2aTaskNotFound) {
		t.Errorf("another agent's task: %v", got)
	}

	// ops asks back; the caller answers in the same run, then ops answers.
	// ops works a turn: claims the task, keeps its transcript, finishes.
	turn := 0
	work := func(finish map[string]any) {
		t.Helper()
		h.agentTask = ""
		if code, _ := h.do("POST", "/v0/tasks/"+ctx+"/claim", "agent", nil); code != 200 {
			t.Fatalf("claim: %d", code)
		}
		h.agentTask, h.attempt = ctx, "0"
		item := map[string]any{"type": "message", "role": "assistant", "parts": []any{map[string]any{"mediaType": "text/plain", "text": finish["result"]}}}
		if code, _ := h.do("POST", "/v0/tasks/"+ctx+"/items", "agent", map[string]any{"from": turn, "items": []any{item}}); code != 204 {
			t.Fatalf("transcript: %d", code)
		}
		turn++
		if code, body := h.do("POST", "/v0/tasks/"+ctx+"/finish", "agent", finish); code != 200 {
			t.Fatalf("finish: %d %v", code, body)
		}
	}
	work(map[string]any{"result": "Disk or memory?", "waiting": true})
	if body := h.rpc("ops", "admin", "GetTask", map[string]any{"id": run1}); field(body, "result", "status", "state") != "TASK_STATE_INPUT_REQUIRED" ||
		field(nth(field(body, "result", "status", "message", "parts"), 0), "text") != "Disk or memory?" {
		t.Errorf("asked back: %v", body)
	}
	// The caller waits for the answer to its answer.
	a2aPoll = 5 * time.Millisecond
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			var tk cellv1.Task
			if err := h.kube.Get(context.Background(), client.ObjectKey{Name: ctx}, &tk); err != nil || tk.Status.Phase != cellv1.RunPending {
				continue
			}
			at := metav1.NewTime(h.server.Now())
			tk.Status.Phase, tk.Status.Result, tk.Status.FinishedAt = cellv1.RunSucceeded, "node-2, 91%.", &at
			if h.kube.Status().Update(context.Background(), &tk) == nil {
				return
			}
		}
		t.Error("the reply never came")
	}()
	body = h.rpc("ops", "admin", "SendMessage", map[string]any{"message": message("disk", ctx, run1)})
	<-answered
	if field(body, "result", "task", "id") != run1 || field(body, "result", "task", "status", "state") != "TASK_STATE_COMPLETED" {
		t.Errorf("answer the question: %v", body)
	}
	if got := rpcCode(h.rpc("ops", "admin", "SendMessage", map[string]any{"message": message("again", ctx, run1)})); got != float64(a2aUnsupported) {
		t.Errorf("reply to an answered run: %v", got)
	}

	// A follow-up in the context is run 2; run 1 keeps its answer.
	body = h.rpc("ops", "admin", "SendMessage", map[string]any{"message": message("and node-1?", ctx), "configuration": map[string]any{"returnImmediately": true}})
	if field(body, "result", "task", "id") != ctx+"-2" {
		t.Fatalf("follow-up: %v", body)
	}
	if body := h.rpc("ops", "admin", "GetTask", map[string]any{"id": run1}); field(body, "result", "status", "state") != "TASK_STATE_COMPLETED" ||
		field(nth(field(nth(field(body, "result", "artifacts"), 0), "parts"), 0), "text") != "node-2, 91%." {
		t.Errorf("run 1 after the follow-up: %v", body)
	}
	// The follow-up changed last; a caller who polls from that moment on
	// sees it, and the next page stays put when a run comes between.
	body = h.rpc("ops", "admin", "ListTasks", map[string]any{"contextId": ctx})
	tasks := field(body, "result", "tasks")
	if field(body, "result", "totalSize") != float64(2) || field(nth(tasks, 0), "id") != ctx+"-2" || field(nth(tasks, 1), "id") != run1 {
		t.Errorf("list: %v", body)
	}
	since := field(nth(tasks, 0), "status", "timestamp")
	if body := h.rpc("ops", "admin", "ListTasks", map[string]any{"statusTimestampAfter": since}); field(body, "result", "totalSize") != float64(1) {
		t.Errorf("list since the follow-up: %v", body)
	}
	body = h.rpc("ops", "admin", "ListTasks", map[string]any{"pageSize": 1})
	next := field(body, "result", "nextPageToken")
	if field(nth(field(body, "result", "tasks"), 0), "id") != ctx+"-2" || next == "" {
		t.Fatalf("page 1: %v", body)
	}
	third := fmt.Sprint(field(h.rpc("ops", "admin", "SendMessage", map[string]any{"message": message("anything else?"), "configuration": map[string]any{"returnImmediately": true}}), "result", "task", "id"))
	if body := h.rpc("ops", "admin", "ListTasks", map[string]any{"pageSize": 1, "pageToken": next}); field(nth(field(body, "result", "tasks"), 0), "id") != run1 {
		t.Errorf("page 2: %v", body)
	}
	if got := rpcCode(h.rpc("ops", "admin", "CancelTask", map[string]any{"id": run1})); got != float64(a2aNotCancelable) {
		t.Errorf("cancel an answered run: %v", got)
	}
	if body := h.rpc("ops", "admin", "CancelTask", map[string]any{"id": ctx + "-2"}); field(body, "result", "status", "state") != "TASK_STATE_CANCELED" {
		t.Errorf("cancel: %v", body)
	}
	if got := rpcCode(h.rpc("ops", "admin", "GetTask", map[string]any{"id": ctx + "-3"})); got != float64(a2aTaskNotFound) {
		t.Errorf("a run that never was: %v", got)
	}

	// The calls that change something are recorded, the reads are not.
	all, _ := mem.Actions(context.Background(), store.ActionFilter{Limit: 20})
	if len(all) != 8 || all[0].Action != "callAgent" || all[0].Detail != "CancelTask: "+ctx+"-2" ||
		!slices.Contains(all[0].Targets, "agent/ops") || !slices.Contains(all[0].Targets, "task/"+ctx) || all[1].Outcome != store.Failed {
		t.Errorf("recorded %+v", all)
	}

	// Once ops is gone, nobody sends it a message, but callers still read
	// and cancel what they sent.
	if err := h.kube.Delete(context.Background(), &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "ops"}}); err != nil {
		t.Fatal(err)
	}
	if code, body := h.do("POST", "/v0/agents/ops/a2a", "admin", map[string]any{"jsonrpc": "2.0", "id": 7, "method": "SendMessage", "params": map[string]any{"message": message("still there?")}}); code != 404 {
		t.Errorf("message to a deleted agent: %d %v", code, body)
	}
	if body := h.rpc("ops", "admin", "GetTask", map[string]any{"id": run1}); field(body, "result", "status", "state") != "TASK_STATE_COMPLETED" {
		t.Errorf("read after deletion: %v", body)
	}
	if body := h.rpc("ops", "admin", "ListTasks", map[string]any{}); field(body, "result", "totalSize") != float64(3) {
		t.Errorf("list after deletion: %v", body)
	}
	if body := h.rpc("ops", "admin", "CancelTask", map[string]any{"id": third}); field(body, "result", "status", "state") != "TASK_STATE_CANCELED" {
		t.Errorf("cancel after deletion: %v", body)
	}
}

// Streaming (E-238): a streamed message answers with its task, then each
// new state of the run and its answer, and ends once the run answered or
// asks back. A caller subscribes to a run that has not ended.
func TestA2AStream(t *testing.T) {
	h := a2aHarness(t)
	h.server.A2A = &A2A{URL: "https://api.cell.localhost", OpenIDConfig: "https://auth.cell.localhost/.well-known/openid-configuration"}
	if _, card := h.do("GET", "/v0/agents/ops/a2a/.well-known/agent-card.json", "", nil); field(card, "capabilities", "streaming") != true || field(card, "capabilities", "pushNotifications") != true {
		t.Errorf("card: %v", card)
	}
	events := h.rpcStream("ops", "SendStreamingMessage", map[string]any{"message": message("which machine is fullest?")})
	task := field(recv(t, events), "task")
	ctx, id := fmt.Sprint(field(task, "contextId")), fmt.Sprint(field(task, "id"))
	if id != ctx+"-1" || field(task, "status", "state") != "TASK_STATE_SUBMITTED" {
		t.Fatalf("first event: %v", task)
	}
	// A run that ends at once still streams each state, in order.
	h.phase(ctx, cellv1.RunRunning, "")
	h.phase(ctx, cellv1.RunSucceeded, "node-2, 91%.")
	if e := recv(t, events); field(e, "statusUpdate", "taskId") != id || field(e, "statusUpdate", "status", "state") != "TASK_STATE_WORKING" {
		t.Errorf("working: %v", e)
	}
	if e := recv(t, events); field(e, "artifactUpdate", "taskId") != id || field(nth(field(e, "artifactUpdate", "artifact", "parts"), 0), "text") != "node-2, 91%." {
		t.Errorf("answer: %v", e)
	}
	if e := recv(t, events); field(e, "statusUpdate", "status", "state") != "TASK_STATE_COMPLETED" {
		t.Errorf("completed: %v", e)
	}
	if e := recv(t, events); e != nil {
		t.Errorf("the stream goes on: %v", e)
	}
	if got := rpcCode(h.rpc("ops", "admin", "SubscribeToTask", map[string]any{"id": id})); got != float64(a2aUnsupported) {
		t.Errorf("subscribe to an ended run: %v", got)
	}

	// A subscriber hears a run ask back, and the stream stays open until
	// the run, answered elsewhere, ends.
	body := h.rpc("ops", "admin", "SendMessage", map[string]any{"message": message("and node-1?"), "configuration": map[string]any{"returnImmediately": true}})
	ctx2 := fmt.Sprint(field(body, "result", "task", "contextId"))
	events = h.rpcStream("ops", "SubscribeToTask", map[string]any{"id": ctx2 + "-1"})
	if e := recv(t, events); field(e, "task", "id") != ctx2+"-1" {
		t.Fatalf("first event: %v", e)
	}
	h.phase(ctx2, cellv1.RunWaitingForInput, "Disk or memory?")
	if e := recv(t, events); field(e, "statusUpdate", "status", "state") != "TASK_STATE_INPUT_REQUIRED" ||
		field(nth(field(e, "statusUpdate", "status", "message", "parts"), 0), "text") != "Disk or memory?" {
		t.Errorf("asked back: %v", e)
	}
	h.phase(ctx2, cellv1.RunRunning, "")
	if e := recv(t, events); field(e, "statusUpdate", "status", "state") != "TASK_STATE_WORKING" {
		t.Errorf("answered: %v", e)
	}
	h.phase(ctx2, cellv1.RunFailed, "")
	if e := recv(t, events); field(e, "statusUpdate", "status", "state") != "TASK_STATE_FAILED" {
		t.Errorf("failed: %v", e)
	}
	if e := recv(t, events); e != nil {
		t.Errorf("the stream goes on: %v", e)
	}

	// The streamed message is recorded, the subscription is not.
	all, _ := h.server.Actions.(*store.Memory).Actions(context.Background(), store.ActionFilter{Limit: 20})
	if len(all) != 2 || all[1].Detail != "SendStreamingMessage: "+id || !slices.Contains(all[1].Targets, "task/"+ctx) {
		t.Errorf("recorded %+v", all)
	}
}

// Push notifications (E-238): a caller keeps up to five push configs per
// run that has not ended. The cell posts each new state of the run to
// their public https URLs with the caller's token, and drops them once the
// run ended; they go with the task.
func TestA2APush(t *testing.T) {
	h := a2aHarness(t)
	body := h.rpc("ops", "admin", "SendMessage", map[string]any{"message": message("first"), "configuration": map[string]any{"returnImmediately": true}})
	ctx := fmt.Sprint(field(body, "result", "task", "contextId"))
	id := ctx + "-1"
	create := func(config map[string]any) any {
		t.Helper()
		config["taskId"] = id
		return h.rpc("ops", "admin", "CreateTaskPushNotificationConfig", config)
	}
	for _, url := range []string{"http://hooks.example.com/a2a", "https://127.0.0.1/a2a", "https://[::1]:8443/a2a", "https://10.0.0.7/a2a", "https://user@hooks.example.com/a2a"} {
		if got := rpcCode(create(map[string]any{"url": url})); got != float64(rpcInvalidParams) {
			t.Errorf("%s: %v", url, got)
		}
	}
	if got := rpcCode(create(map[string]any{"url": "https://hooks.example.com/a2a", "token": "has space"})); got != float64(rpcInvalidParams) {
		t.Errorf("token with a space: %v", got)
	}
	for i := range 5 {
		c := fmt.Sprint("c", i)
		body := create(map[string]any{"id": c, "url": "https://hooks.example.com/a2a?run=1", "token": "secret-token", "authentication": map[string]any{"scheme": "Bearer", "credentials": "secret-cred"}})
		if r := field(body, "result"); field(r, "id") != c || field(r, "taskId") != id || field(r, "token") != nil || field(r, "url") != "https://hooks.example.com/" ||
			field(r, "authentication", "scheme") != "Bearer" || field(r, "authentication", "credentials") != nil {
			t.Errorf("create: %v", body)
		}
	}
	if got := rpcCode(create(map[string]any{"id": "c5", "url": "https://hooks.example.com/a2a"})); got != float64(rpcInvalidParams) {
		t.Errorf("a sixth config: %v", got)
	}
	// The same id replaces a config.
	create(map[string]any{"id": "c0", "url": "https://other.example.com/a2a"})
	if body := h.rpc("ops", "admin", "GetTaskPushNotificationConfig", map[string]any{"taskId": id, "id": "c0"}); field(body, "result", "url") != "https://other.example.com/" {
		t.Errorf("get: %v", body)
	}
	if got := rpcCode(h.rpc("ops", "admin", "GetTaskPushNotificationConfig", map[string]any{"taskId": id, "id": "c9"})); got != float64(a2aTaskNotFound) {
		t.Errorf("get a config that never was: %v", got)
	}
	if body := h.rpc("ops", "admin", "DeleteTaskPushNotificationConfig", map[string]any{"taskId": id, "id": "c1"}); field(body, "error") != nil {
		t.Errorf("delete: %v", body)
	}
	if body := h.rpc("ops", "admin", "ListTaskPushNotificationConfigs", map[string]any{"taskId": id}); len(field(body, "result", "configs").([]any)) != 4 {
		t.Errorf("list: %v", body)
	}
	// An answer with a config its run has no room for is refused before
	// the answer is taken.
	create(map[string]any{"id": "c1", "url": "https://hooks.example.com/a2a"})
	h.phase(ctx, cellv1.RunWaitingForInput, "Disk or memory?")
	answer := map[string]any{"message": message("disk", ctx, id), "configuration": map[string]any{"returnImmediately": true, "taskPushNotificationConfig": map[string]any{"url": "https://hooks.example.com/a2a"}}}
	if got := rpcCode(h.rpc("ops", "admin", "SendMessage", answer)); got != float64(rpcInvalidParams) {
		t.Errorf("an answer with a sixth config: %v", got)
	}
	if body := h.rpc("ops", "admin", "GetTask", map[string]any{"id": id}); field(body, "result", "status", "state") != "TASK_STATE_INPUT_REQUIRED" {
		t.Errorf("the answer was taken: %v", body)
	}
	// Configs of a run that ended and are not yet dropped leave room for
	// the next run.
	var five []pushConfig
	for i := range maxPush {
		five = append(five, pushConfig{ID: fmt.Sprint(i), TaskID: "t-1"})
	}
	if pushRoom(five, pushConfig{TaskID: "t-2"}) != nil || pushRoom(five, pushConfig{TaskID: "t-1"}) == nil {
		t.Error("room is counted per run")
	}
	if err := h.kube.Delete(context.Background(), &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: ctx}}); err != nil {
		t.Fatal(err)
	}
	if got := rpcCode(h.rpc("ops", "admin", "ListTaskPushNotificationConfigs", map[string]any{"taskId": id})); got != float64(a2aTaskNotFound) {
		t.Errorf("configs of a deleted task: %v", got)
	}

	// A caller's server, over TLS. The cell's own client never reaches it,
	// as it is on a loopback address.
	type delivery struct {
		host   string
		header http.Header
		body   any
	}
	got := make(chan delivery, 10)
	// Each post to slow.example.com is held until the test lets it go.
	hold, done := make(chan struct{}), make(chan struct{})
	hook := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b any
		_ = json.NewDecoder(r.Body).Decode(&b)
		got <- delivery{r.Host, r.Header.Clone(), b}
		if r.Host == "slow.example.com" {
			select {
			case <-hold:
			case <-done:
			}
		}
	}))
	defer hook.Close()
	defer close(done)
	if _, err := pushClient.Post(hook.URL, "application/a2a+json", nil); err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Errorf("push to a loopback address: %v", err)
	}
	// The test's client dials the caller's server whatever the URL names.
	test := hook.Client()
	test.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, hook.Listener.Addr().String())
	}
	saved := pushClient
	pushClient = test
	t.Cleanup(func() { pushClient = saved })

	// A config sent with the message, kept before the API (re)starts: the
	// run's state goes out from the first list.
	push := map[string]any{"url": "https://example.com/a2a", "token": "tok-b", "authentication": map[string]any{"scheme": "Bearer", "credentials": "cred-b"}}
	body = h.rpc("ops", "admin", "SendMessage", map[string]any{"message": message("second"), "configuration": map[string]any{"returnImmediately": true, "taskPushNotificationConfig": push}})
	ctx = fmt.Sprint(field(body, "result", "task", "contextId"))
	watching, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		h.server.WatchPush(watching)
	}()
	t.Cleanup(func() { stop(); <-stopped })
	expect := func(state string) delivery {
		t.Helper()
		select {
		case d := <-got:
			if field(d.body, "task", "id") != ctx+"-1" || field(d.body, "task", "status", "state") != state {
				t.Errorf("delivery %v, want %s", d.body, state)
			}
			return d
		case <-time.After(5 * time.Second):
			t.Fatalf("no delivery of %s", state)
		}
		return delivery{}
	}
	d := expect("TASK_STATE_SUBMITTED")
	if d.header.Get("X-A2A-Notification-Token") != "tok-b" || d.header.Get("Authorization") != "Bearer cred-b" || d.header.Get("Content-Type") != "application/a2a+json" {
		t.Errorf("headers %v", d.header)
	}
	// A run that ends at once still posts each state, in order.
	h.phase(ctx, cellv1.RunRunning, "")
	h.phase(ctx, cellv1.RunSucceeded, "done.")
	expect("TASK_STATE_WORKING")
	if d := expect("TASK_STATE_COMPLETED"); field(nth(field(nth(field(d.body, "task", "artifacts"), 0), "parts"), 0), "text") != "done." {
		t.Errorf("answer: %v", d.body)
	}
	// The run ended: its config is gone, and nothing more goes out.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var tk cellv1.Task
		if err := h.kube.Get(context.Background(), client.ObjectKey{Name: ctx}, &tk); err != nil {
			t.Fatal(err)
		}
		if tk.Annotations[pushAnnotation] == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("configs kept: %s", tk.Annotations[pushAnnotation])
		}
	}
	select {
	case d := <-got:
		t.Errorf("after the end: %v", d.body)
	case <-time.After(100 * time.Millisecond):
	}

	// A config replaced under its id while a post to it is held gets the
	// state of the run as it was replaced, nothing from before.
	at := func(host, state string) {
		t.Helper()
		if d := expect(state); d.host != host {
			t.Errorf("%s went to %s, want %s", state, d.host, host)
		}
	}
	slowly := func(text string) {
		t.Helper()
		slow := map[string]any{"id": "hook", "url": "https://slow.example.com/a2a"}
		body := h.rpc("ops", "admin", "SendMessage", map[string]any{"message": message(text), "configuration": map[string]any{"returnImmediately": true, "taskPushNotificationConfig": slow}})
		ctx = fmt.Sprint(field(body, "result", "task", "contextId"))
		at("slow.example.com", "TASK_STATE_SUBMITTED")
	}
	replace := func() {
		t.Helper()
		h.rpc("ops", "admin", "CreateTaskPushNotificationConfig", map[string]any{"taskId": ctx + "-1", "id": "hook", "url": "https://fast.example.com/a2a"})
	}
	// Replaced after the question was answered: the question never reaches
	// the new URL.
	slowly("third")
	h.phase(ctx, cellv1.RunWaitingForInput, "Disk or memory?")
	h.phase(ctx, cellv1.RunRunning, "")
	replace()
	hold <- struct{}{}
	at("fast.example.com", "TASK_STATE_WORKING")
	h.phase(ctx, cellv1.RunSucceeded, "done.")
	at("fast.example.com", "TASK_STATE_COMPLETED")
	// Replaced while the question waits: the new URL gets it.
	slowly("fourth")
	h.phase(ctx, cellv1.RunWaitingForInput, "Disk or memory?")
	replace()
	hold <- struct{}{}
	at("fast.example.com", "TASK_STATE_INPUT_REQUIRED")
	h.phase(ctx, cellv1.RunRunning, "")
	at("fast.example.com", "TASK_STATE_WORKING")
}
