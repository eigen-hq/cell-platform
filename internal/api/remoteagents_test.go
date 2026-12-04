package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

func TestRemoteAgents(t *testing.T) {
	other := &cellv1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-1"},
		Spec: cellv1.AgentSpec{Kinds: []string{"ask"}, Apps: []string{"*"}, Tools: []string{"*"}}}
	otherWork := &cellv1.Task{ObjectMeta: metav1.ObjectMeta{Name: "other-work"},
		Spec:   cellv1.TaskSpec{Kind: "ask", Requester: cellv1.Requester{Kind: "Human", Name: "admin-user", ID: "uid-admin-user"}},
		Status: cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: "cell-agent-other.other-1"}}
	// failUpdate makes a write of the remote agent lose to another.
	failUpdate := false
	h := newHarnessWith(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		if _, ok := obj.(*cellv1.RemoteAgent); ok && failUpdate {
			return apierrors.NewConflict(cellv1.GroupVersion.WithResource("remoteagents").GroupResource(), obj.GetName(), errors.New("changed"))
		}
		return c.Update(ctx, obj, opts...)
	}}, other, otherWork)
	// The action records tell which task started a remote run.
	h.server.Actions = &store.Memory{}

	// The remote agent: a run that answers at once, one that keeps working,
	// one it does not know; /moved redirects.
	type seen struct{ auth, version, method, text string }
	var calls []seen
	remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "/a2a", http.StatusFound)
			return
		}
		var req struct {
			Method string `json:"method"`
			Params struct {
				ID      string `json:"id"`
				Message struct {
					Parts []a2aPart `json:"parts"`
				} `json:"message"`
			} `json:"params"`
		}
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &req)
		text := ""
		if len(req.Params.Message.Parts) > 0 {
			text = req.Params.Message.Parts[0].Text
		}
		calls = append(calls, seen{r.Header.Get("Authorization"), r.Header.Get("A2A-Version"), req.Method, text})
		task := func(id, state string) string {
			return fmt.Sprintf(`{"id":%q,"contextId":"c-1","status":{"state":%q},"artifacts":[{"parts":[{"text":"pong"}]}]}`, id, state)
		}
		result := ""
		switch {
		case req.Method == "SendMessage" && text == "big":
			result = fmt.Sprintf(`{"task":{"id":"big","status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[{"parts":[{"text":%q}]}]}}`, strings.Repeat("x", 40000))
		case req.Method == "SendMessage" && text == "lost":
			result = `{"task":` + task("lost", "TASK_STATE_SUBMITTED") + `}`
		case req.Method == "SendMessage" && text == "slow":
			result = `{"task":` + task("slow", "TASK_STATE_WORKING") + `}`
		case req.Method == "SendMessage":
			result = `{"task":` + task("r-1", "TASK_STATE_SUBMITTED") + `}`
		case req.Params.ID == "r-1":
			result = task("r-1", "TASK_STATE_COMPLETED")
		case req.Params.ID == "slow":
			result = task("slow", "TASK_STATE_WORKING")
		default:
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"no such task"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":`+result+`}`)
	}))
	t.Cleanup(remote.Close)
	client0, poll, wait := remoteClient, a2aPoll, remoteWait
	remoteClient = &http.Client{Transport: remote.Client().Transport, CheckRedirect: client0.CheckRedirect}
	a2aPoll = 10 * time.Millisecond
	t.Cleanup(func() { remoteClient, a2aPoll, remoteWait = client0, poll, wait })
	endpoint := remote.URL + "/a2a"

	put := func(body map[string]any) (int, any) {
		t.Helper()
		return h.do("PUT", "/v0/remote-agents/peer", "admin", body)
	}
	for _, bad := range []string{"http://peer.example/a2a", "https://peer.example/a2a?key=x"} {
		if code, _ := put(map[string]any{"url": bad, "agents": []string{"ops"}}); code != 400 {
			t.Fatalf("%s: %d, want 400", bad, code)
		}
	}
	if code, body := put(map[string]any{"url": endpoint, "agents": []string{"ops"}, "token": "t1"}); code != 200 || field(body, "credential") != true {
		t.Fatalf("register: %d %v", code, body)
	}
	// Only listed agents see it, and nobody sees its token.
	code, body := h.do("GET", "/v0/remote-agents", "agent", nil)
	if raw, _ := json.Marshal(body); code != 200 || field(nth(body, 0), "name") != "peer" || strings.Contains(string(raw), "t1") {
		t.Fatalf("list for ops: %d %s", code, raw)
	}
	h.agentTask = "other-work"
	if code, body := h.do("GET", "/v0/remote-agents", "agent-other", nil); code != 200 || len(body.([]any)) != 0 {
		t.Fatalf("list for other: %d %v", code, body)
	}
	if code, _ := h.do("POST", "/v0/remote-agents/peer/messages", "agent-other", map[string]any{"text": "ping"}); code != 404 {
		t.Fatalf("send by an agent not listed: %d, want 404", code)
	}
	if code, _ := h.do("GET", "/v0/remote-agents/peer/tasks/r-1", "agent-other", nil); code != 404 {
		t.Fatalf("read by an agent not listed: %d, want 404", code)
	}
	if len(calls) != 0 {
		t.Fatalf("an agent not listed reached the remote: %v", calls)
	}
	h.agentTask = agentWork

	// A send waits for the answer, with the token and the version.
	code, body = h.do("POST", "/v0/remote-agents/peer/messages", "agent", map[string]any{"text": "ping"})
	if code != 200 || field(body, "id") != "r-1" || field(body, "state") != "TASK_STATE_COMPLETED" || field(body, "text") != "pong" {
		t.Fatalf("send: %d %v", code, body)
	}
	if len(calls) != 2 || calls[0] != (seen{"Bearer t1", "1.0", "SendMessage", "ping"}) || calls[1].method != "GetTask" {
		t.Fatalf("the remote saw %v", calls)
	}
	// A long answer ends with its id and state, the part an agent's tool
	// result keeps.
	req, _ := http.NewRequest("POST", h.srv.URL+"/v0/remote-agents/peer/messages", strings.NewReader(`{"text":"big"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer agent")
	req.Header.Set(TaskHeader, agentWork)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if tail := string(raw[max(0, len(raw)-100):]); resp.StatusCode != 200 || !strings.Contains(tail, `"id":"big","state":"TASK_STATE_COMPLETED"`) {
		t.Fatalf("long answer: %d, ends %q", resp.StatusCode, tail)
	}
	calls = nil
	// A run still working when the wait ends comes back with its id. The
	// wait also covers the call itself, so it leaves room for a busy machine.
	remoteWait = 500 * time.Millisecond
	code, body = h.do("POST", "/v0/remote-agents/peer/messages", "agent", map[string]any{"text": "slow"})
	if code != 200 || field(body, "id") != "slow" || field(body, "state") != "TASK_STATE_WORKING" {
		t.Fatalf("slow send: %d %v", code, body)
	}
	// The same send again, after the agent restarts, names the run to read
	// instead of starting the work twice (E-184).
	h.call = "5"
	for i, want := range []int{200, 409} {
		code, body := h.do("POST", "/v0/remote-agents/peer/messages", "agent", map[string]any{"text": "slow"})
		if code != want || want == 409 && !strings.Contains(fmt.Sprint(field(body, "error")), "it started remote task slow of agent peer: read it with getRemoteTask") {
			t.Fatalf("keyed send %d: %d %v, want %d", i, code, body, want)
		}
	}
	h.call = ""
	if code, _ := h.do("GET", "/v0/remote-agents/peer/tasks/gone", "agent", nil); code != 404 {
		t.Fatalf("unknown remote task: %d, want 404", code)
	}
	// Another task, for another person, reaches no run this one started.
	if code, _ := put(map[string]any{"url": endpoint, "agents": []string{"ops", "other"}}); code != 200 {
		t.Fatalf("list other: %d", code)
	}
	calls = nil
	h.agentTask = "other-work"
	for _, try := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/v0/remote-agents/peer/tasks/r-1", nil},
		{"POST", "/v0/remote-agents/peer/messages", map[string]any{"text": "more", "taskId": "r-1"}},
		{"POST", "/v0/remote-agents/peer/messages", map[string]any{"text": "more", "contextId": "c-1"}},
	} {
		if code, _ := h.do(try.method, try.path, "agent-other", try.body); code != 404 {
			t.Fatalf("%s %s %v from another task: %d, want 404", try.method, try.path, try.body, code)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("another task reached the remote: %v", calls)
	}
	h.agentTask = agentWork
	if code, body := h.do("POST", "/v0/remote-agents/peer/messages", "agent", map[string]any{"text": "more", "contextId": "c-1"}); code != 200 || field(body, "id") != "r-1" {
		t.Fatalf("go on in its own context: %d %v", code, body)
	}
	// A run the task cannot record fails the send, naming the run.
	h.server.Actions = noTargets{h.server.Actions.(*store.Memory)}
	if code, body := h.do("POST", "/v0/remote-agents/peer/messages", "agent", map[string]any{"text": "ping"}); code != 503 || !strings.Contains(fmt.Sprint(field(body, "error")), "remote task r-1 (context c-1) was accepted") {
		t.Fatalf("unrecorded run: %d %v", code, body)
	}
	h.server.Actions = h.server.Actions.(noTargets).Memory
	// A run accepted but not readable names itself, to be read later.
	remoteWait = 5 * time.Second
	if code, body := h.do("POST", "/v0/remote-agents/peer/messages", "agent", map[string]any{"text": "lost"}); code != 404 || !strings.Contains(fmt.Sprint(field(body, "error")), "remote task lost (context c-1)") {
		t.Fatalf("lost run: %d %v", code, body)
	}

	// A write that loses to another leaves the token as it was.
	var secret corev1.Secret
	key := client.ObjectKey{Namespace: "cell-system", Name: remoteAgentsSecret}
	failUpdate = true
	for _, u := range []string{endpoint, remote.URL + "/other"} {
		if code, _ := put(map[string]any{"url": u, "agents": []string{"ops"}, "token": "t9"}); code != 409 {
			t.Fatalf("lost write to %s: %d, want 409", u, code)
		}
	}
	failUpdate = false
	if err := h.kube.Get(context.Background(), key, &secret); err != nil {
		t.Fatal(err)
	}
	if got := string(secret.Data["peer"]); got != `{"url":"`+endpoint+`","token":"t1"}` {
		t.Fatalf("token after a lost write: %s", got)
	}

	// A new URL drops the token; it never goes to another URL.
	calls = nil
	if code, body := put(map[string]any{"url": remote.URL + "/other", "agents": []string{"ops"}}); code != 200 || field(body, "credential") != false {
		t.Fatalf("new URL: %d %v", code, body)
	}
	// The run of the old URL is not the run of that id at the new one.
	if code, _ := h.do("GET", "/v0/remote-agents/peer/tasks/r-1", "agent", nil); code != 404 || len(calls) != 0 {
		t.Fatalf("old run after a new URL: %d, the remote saw %v", code, calls)
	}
	if code, _ := h.do("POST", "/v0/remote-agents/peer/messages", "agent", map[string]any{"text": "ping"}); code != 200 || calls[0].auth != "" {
		t.Fatalf("after a new URL: %d, the remote saw %v", code, calls)
	}
	// A token saved for another URL is refused, not dropped silently.
	if err := h.kube.Get(context.Background(), key, &secret); err != nil {
		t.Fatal(err)
	}
	secret.Data = map[string][]byte{"peer": []byte(`{"url":"` + endpoint + `","token":"t1"}`)}
	if err := h.kube.Update(context.Background(), &secret); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do("GET", "/v0/remote-agents/peer/tasks/r-1", "agent", nil); code != 409 {
		t.Fatalf("token for another URL: %d, want 409", code)
	}

	// Removed and made again, it starts without the token.
	if code, _ := put(map[string]any{"url": endpoint, "agents": []string{"ops"}, "token": "t2"}); code != 200 {
		t.Fatalf("token again: %d", code)
	}
	if code, _ := h.do("DELETE", "/v0/remote-agents/peer", "admin", nil); code != 204 {
		t.Fatalf("remove: %d", code)
	}
	if code, body := put(map[string]any{"url": endpoint, "agents": []string{"ops"}}); code != 200 || field(body, "credential") != false {
		t.Fatalf("made again: %d %v", code, body)
	}

	// A redirect is not followed.
	if code, _ := put(map[string]any{"url": remote.URL + "/moved", "agents": []string{"*"}}); code != 200 {
		t.Fatalf("moved: %d", code)
	}
	if code, _ := h.do("POST", "/v0/remote-agents/peer/messages", "agent", map[string]any{"text": "ping"}); code != 502 {
		t.Fatalf("redirect: %d, want 502", code)
	}
}

// noTargets cannot add targets to an open action.
type noTargets struct{ *store.Memory }

func (noTargets) AddTargets(context.Context, int64, []string) error {
	return errors.New("database down")
}
