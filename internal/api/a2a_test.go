package api

import (
	"context"
	"fmt"
	"slices"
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

// An A2A caller asks an agent about the cell (E-145): the card says where
// and how to log in, a message opens a task only that agent takes, a
// reply in the context is the next run, and every method sees only the
// tasks callers addressed to the agent of the path.
func TestA2A(t *testing.T) {
	other := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-1"}, Spec: cellv1.AgentSpec{Kinds: []string{"ask"}, Apps: []string{"*"}}}
	narrow := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "narrow", UID: "narrow-1"}, Spec: cellv1.AgentSpec{Kinds: []string{"diagnose"}, Apps: []string{"*"}}}
	// The fake cluster gives what it creates no UID, which replies need,
	// and no time.
	var h *harness
	uid := interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		obj.SetUID(types.UID(fmt.Sprintf("u-%p", obj)))
		obj.SetCreationTimestamp(metav1.NewTime(h.server.Now()))
		return c.Create(ctx, obj, opts...)
	}}
	h = newHarnessWith(t, uid, other, narrow)
	mem := &store.Memory{}
	h.server.Transcripts, h.server.Actions = mem, mem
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
	for method, want := range map[string]float64{"Nope": rpcNoMethod, "SendStreamingMessage": a2aUnsupported, "GetExtendedAgentCard": a2aUnsupported} {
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
