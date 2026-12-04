package api

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
)

// A task's stream (E-248) shows its run, its steps and what the model says
// in its turn as it comes, to whoever reads the transcript; only the
// task's agent says it, and it goes nowhere else.
func TestTaskStream(t *testing.T) {
	packer := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "packer", UID: "packer-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"package"}, Apps: []string{"*"}, Tools: []string{"*"}}}
	h := newHarness(t, packer)
	path := "/v0/tasks/" + agentWork
	for _, token := range []string{"viewer", "agent-packer"} {
		if code, _ := h.do("GET", path+"/stream", token, nil); code != 403 {
			t.Errorf("stream as %s: %d", token, code)
		}
	}
	if code, _ := h.do("POST", path+"/progress", "agent-packer", map[string]any{"message": "m1", "text": "mine"}); code != 409 {
		t.Errorf("progress of another agent: %d", code)
	}
	read := func(who string, events <-chan map[string]any, want ...string) {
		t.Helper()
		var got []string
		for range want {
			e := next(t, events)
			s, _ := e["type"].(string)
			for _, k := range []string{"threadId", "stepName", "delta"} {
				if v, ok := e[k].(string); ok {
					s += " " + v
				}
			}
			got = append(got, s)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", who, got, want)
		}
	}
	say := func(body map[string]any) {
		t.Helper()
		if code, _ := h.do("POST", path+"/progress", "agent", body); code != 204 {
			t.Fatalf("progress: %d", code)
		}
	}

	admin := h.streamOf("admin", path+"/stream", "RunEvent")
	read("admin", admin, "RUN_STARTED "+agentWork)
	say(map[string]any{"message": "m1", "reasoning": "hm", "text": "Lo"})
	say(map[string]any{"message": "m1", "text": "ok"})
	read("admin", admin, "REASONING_MESSAGE_START", "REASONING_MESSAGE_CONTENT hm", "TEXT_MESSAGE_START", "TEXT_MESSAGE_CONTENT Lo", "TEXT_MESSAGE_CONTENT ok")
	// The task's agent reads it too, and mid-turn gets the turn so far.
	agent := h.streamOf("agent", path+"/stream", "RunEvent")
	read("agent", agent, "RUN_STARTED "+agentWork, "REASONING_MESSAGE_START", "REASONING_MESSAGE_CONTENT hm", "TEXT_MESSAGE_START", "TEXT_MESSAGE_CONTENT Look")

	if code, _ := h.do("GET", "/v0/apps", "agent", nil); code != 200 {
		t.Fatalf("step: %d", code)
	}
	read("admin", admin, "STEP_STARTED GET /v0/apps", "STEP_FINISHED GET /v0/apps")
	// A turn the model starts again shows from its start.
	say(map[string]any{"message": "m2", "text": "Again"})
	read("admin", admin, "REASONING_MESSAGE_END", "TEXT_MESSAGE_END", "TEXT_MESSAGE_START", "TEXT_MESSAGE_CONTENT Again")
	// The turn ends as it goes into the transcript, which holds only it.
	turn := map[string]any{"from": 0, "items": []any{map[string]any{"type": "message", "role": "assistant", "parts": []any{map[string]any{"mediaType": "text/plain", "text": "Again"}}}}}
	if code, _ := h.do("POST", path+"/items", "agent", turn); code != 204 {
		t.Fatalf("transcript: %d", code)
	}
	read("admin", admin, "TEXT_MESSAGE_END")
	read("agent", agent, "STEP_STARTED GET /v0/apps", "STEP_FINISHED GET /v0/apps", "REASONING_MESSAGE_END", "TEXT_MESSAGE_END", "TEXT_MESSAGE_START", "TEXT_MESSAGE_CONTENT Again", "TEXT_MESSAGE_END")
	if _, items := h.do("GET", path+"/items", "admin", nil); len(items.([]any)) != 1 {
		t.Errorf("transcript: %v", items)
	}

	// The run waits for input: it ends with what the agent asks.
	var tk cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: agentWork}, &tk); err != nil {
		t.Fatal(err)
	}
	tk.Status.Phase, tk.Status.Result = cellv1.RunWaitingForInput, "Which backup?"
	if err := h.kube.Status().Update(context.Background(), &tk); err != nil {
		t.Fatal(err)
	}
	e := next(t, admin)
	if out, _ := e["outcome"].(map[string]any); e["type"] != "RUN_FINISHED" || e["runId"] != agentWork+"-1" || out == nil ||
		out["interrupts"].([]any)[0].(map[string]any)["message"] != "Which backup?" {
		t.Errorf("waiting: %v", e)
	}
	if code, _ := h.do("POST", path+"/progress", "agent", map[string]any{"message": "m3", "text": "late"}); code != 409 {
		t.Errorf("progress of a task that waits: %d", code)
	}
}
