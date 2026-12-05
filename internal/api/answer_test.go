package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	fakerest "k8s.io/client-go/rest/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellv1 "github.com/eigen-hq/eigen-platform/api/v1alpha1"
	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// An agent ends a task with its answer in parts (E-100). Each of its calls
// in the task is answered with the step it was recorded as, refused ones
// too, so the answer can name the steps that show a finding. The API
// checks the answer against the task, keeps it and renders it as the
// result; check mode only checks.
func TestFinishAnswer(t *testing.T) {
	foreign := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "foreign"}, Spec: cellv1.ChangeRequestSpec{App: "notes", Task: "notes-diagnose-2"}}
	old := pendingTask("notes-diagnose-3")
	old.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount, Answer: &cellv1.TaskAnswer{Summary: "old"}}
	decided := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "decided"}, Spec: cellv1.ChangeRequestSpec{App: "notes", Task: "notes-diagnose-1",
		Approval: cellv1.Approval{Decision: "Rejected", By: "alice"}}}
	h := newHarness(t, installed("notes", "oidc"), installed("plain", "none"), pendingTask("notes-diagnose-1"), pendingTask("notes-diagnose-2"), foreign, old, decided)
	h.agentTask = "notes-diagnose-1"
	if code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/claim", "agent", nil); code != 200 {
		t.Fatalf("claim: %d %v", code, body)
	}
	for i, path := range []string{"/v0/apps/notes", "/v0/apps/plain"} {
		req, _ := http.NewRequest("GET", h.srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer agent")
		req.Header.Set(TaskHeader, "notes-diagnose-1")
		req.Header.Set(AttemptHeader, "0")
		resp, err := h.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get(StepHeader); got != []string{"1", "2"}[i] {
			t.Errorf("GET %s (%d): step %q, want %d", path, resp.StatusCode, got, i+1)
		}
	}
	code, body := h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"version": "1.0"}, "reason": "1.1 does not exist"})
	if code != 202 {
		t.Fatalf("proposal: %d %v", code, body)
	}
	change := field(body, "name").(string)

	finish := func(body map[string]any) (int, any) {
		return h.do("POST", "/v0/tasks/notes-diagnose-1/finish", "agent", body)
	}
	for _, c := range []struct{ answer, want string }{
		{`{"summary":" "}`, "needs a summary"},
		{`{"summary":"` + strings.Repeat("ä", 2001) + `"}`, "2001 characters"},
		{`{"summary":"x","extra":1}`, "unknown field"},
		{`{"summary":"x","findings":[{"claim":"c","status":"maybe"}]}`, "status must be"},
		{`{"summary":"x","findings":[{"claim":"c","status":"confirmed","steps":[0]}]}`, "names step 0"},
		{`{"summary":"x","findings":[{"claim":"c","status":"confirmed","steps":[4]}]}`, "names step 4; the task has steps 1 to 3"},
		{`{"summary":"x","options":[{"title":"a","recommended":true},{"title":"b","recommended":true}]}`, "at most one option is recommended"},
		{`{"summary":"x","options":[{"title":"a","change":"CH"},{"title":"b","change":"CH"}]}`, "names change " + change + " again"},
		{`{"summary":"x","options":[{"title":"a","change":"CH"},{"title":"b","change":"decided"}]}`, "change decided was decided already"},
		{`{"summary":"x","findings":[{"claim":"c","status":"confirmed","steps":[1],"quote":"version 9.9"}]}`, "finding 1 quotes what none of its steps' results holds"},
		{`{"summary":"x","options":[{"title":"a","change":"nothing"}]}`, "this task did not propose"},
		{`{"summary":"x","options":[{"title":"a","change":"foreign"}]}`, "this task did not propose"},
		{`{"summary":"x","healthy":[{"what":"the database","steps":[4]}]}`, "healthy item 1 names step 4; the task has steps 1 to 3"},
		{`{"summary":"x","healthy":[{"what":" "}]}`, "healthy item 1 needs text"},
		{`{"summary":"x","unchecked":["a"," "]}`, "unchecked item 2 needs text"},
		{`{"summary":"x","affected":["` + strings.Repeat("a", 201) + `"]}`, "affected item 1 has 201 characters, at most 200"},
		{`{"summary":"x","affected":["a","b","c","d","e","f","g","h","i"]}`, "at most 8 affected"},
	} {
		code, body := finish(map[string]any{"answer": json.RawMessage(strings.ReplaceAll(c.answer, "CH", change)), "check": true})
		if msg, _ := field(body, "error").(string); code != 400 || !strings.Contains(msg, c.want) {
			t.Errorf("answer %.60s: %d %v, want 400 with %q", c.answer, code, body, c.want)
		}
	}
	quote := `"runningVersion": "1.0"` // spaces differ from the result's
	answer := map[string]any{"summary": "Version 1.1 does not exist.", "understood": "Why notes is down.",
		"findings": []any{map[string]any{"claim": "The image tag 1.1 is missing.", "status": "confirmed", "steps": []int{1, 3}, "quote": quote}},
		"options":  []any{map[string]any{"title": "Go back to 1.0", "why": "It ran.", "change": change, "recommended": true}, map[string]any{"title": "Wait for 1.1"}}}
	for _, body := range []map[string]any{{"answer": answer, "failed": true}, {"answer": answer, "waiting": true}, {"answer": answer, "result": "x"}, {"check": true}} {
		if code, _ := finish(body); code != 400 {
			t.Errorf("finish %v: %d, want 400", body, code)
		}
	}
	if code, body := finish(map[string]any{"answer": answer, "check": true}); code != 200 || field(body, "phase") != "Running" || field(body, "answer") != nil {
		t.Errorf("check: %d %v", code, body)
	}
	// Where the investigation stopped: what it touches, what was fine, what was not looked at.
	scoped := map[string]any{"summary": "x", "affected": []string{"notes"}, "healthy": []any{map[string]any{"what": "the database", "steps": []int{2}}}, "unchecked": []string{"the mail server"}}
	if code, body := finish(map[string]any{"answer": scoped, "check": true}); code != 200 {
		t.Errorf("check with scope: %d %v", code, body)
	}
	if n := len(h.steps("notes-diagnose-1")); n != 3 {
		t.Errorf("the task has %d steps after the check, want 3", n)
	}
	code, body = finish(map[string]any{"answer": answer})
	want := "Version 1.1 does not exist.\n\nUnderstood: Why notes is down.\n\nFound:\n- [confirmed] The image tag 1.1 is missing. (steps 1, 3) " + fmt.Sprintf("%q", quote) + "\n\n" +
		"Options:\n1. Go back to 1.0 (recommended): It ran. Change: " + change + " Risk: medium.\n2. Wait for 1.1"
	if code != 200 || field(body, "phase") != "Succeeded" || field(body, "result") != want || field(body, "answer", "options").([]any)[0].(map[string]any)["change"] != change {
		t.Errorf("finish with the answer: %d %v\nresult %q", code, body, field(body, "result"))
	}

	// A later answer as text drops the earlier one in parts.
	h.agentTask = old.Name
	if code, body := h.do("POST", "/v0/tasks/notes-diagnose-3/finish", "agent", map[string]any{"result": "new"}); code != 200 || field(body, "answer") != nil {
		t.Errorf("finish as text: %d %v", code, body)
	}
	var got cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: old.Name}, &got); err != nil || got.Status.Answer != nil {
		t.Errorf("stored answer %v, %v", got.Status.Answer, err)
	}
}

// The answer to the platform's news of a change carries a receipt for it
// (E-109): a verdict the change does not contradict, on a change of the
// task that has ended.
func TestFinishReceipt(t *testing.T) {
	ended := metav1.Now()
	change := func(name, task string, phase cellv1.RunPhase, end *metav1.Time) *cellv1.ChangeRequest {
		return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cellv1.ChangeRequestSpec{App: "notes", Task: task},
			Status: cellv1.ChangeRequestStatus{Phase: phase, FinishedAt: end}}
	}
	told := pendingTask("notes-diagnose-1")
	told.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount,
		Reply: &cellv1.TaskReply{By: "cell-operator", Text: "Your change notes-fix ended: RolledBack.", Change: "notes-fix"}}
	asked := pendingTask("notes-diagnose-3")
	asked.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount, Reply: &cellv1.TaskReply{By: "alice", Text: "And now?"}}
	h := newHarness(t, installed("notes", "oidc"), told, asked, pendingTask("notes-diagnose-2"),
		change("notes-fix", told.Name, cellv1.RunRolledBack, &ended), change("notes-open", asked.Name, cellv1.RunRunning, nil),
		change("foreign", "notes-diagnose-2", cellv1.RunSucceeded, &ended))
	finish := func(task, answer string, check bool) (int, any) {
		h.agentTask = task
		return h.do("POST", "/v0/tasks/"+task+"/finish", "agent", map[string]any{"answer": json.RawMessage(answer), "check": check})
	}
	for _, c := range []struct{ task, answer, want string }{
		{told.Name, `{"summary":"x"}`, "news of change notes-fix needs a receipt for it"},
		{told.Name, `{"summary":"x","receipt":{"change":"foreign","outcome":"unclear"}}`, "needs a receipt for it"},
		{told.Name, `{"summary":"x","receipt":{"change":"notes-fix","outcome":"maybe"}}`, "outcome must be"},
		{told.Name, `{"summary":"x","receipt":{"change":"notes-fix","outcome":"worked"}}`, "ended RolledBack, so it did not work"},
		{asked.Name, `{"summary":"x","receipt":{"change":"foreign","outcome":"worked"}}`, "this task did not propose"},
		{asked.Name, `{"summary":"x","receipt":{"change":"notes-open","outcome":"unclear"}}`, "has not ended yet"},
	} {
		if code, body := finish(c.task, c.answer, true); code != 400 || !strings.Contains(fmt.Sprint(field(body, "error")), c.want) {
			t.Errorf("%s %.70s: %d %v, want 400 with %q", c.task, c.answer, code, body, c.want)
		}
	}
	if code, body := finish(asked.Name, `{"summary":"Answered."}`, true); code != 200 {
		t.Errorf("a person's reply needs no receipt: %d %v", code, body)
	}
	// A plain result would end the task as if the change were seen to.
	h.agentTask = told.Name
	if code, body := h.do("POST", "/v0/tasks/"+told.Name+"/finish", "agent", map[string]any{"result": "Done."}); code != 400 ||
		!strings.Contains(fmt.Sprint(field(body, "error")), "needs an answer with a receipt") {
		t.Errorf("plain finish of news: %d %v", code, body)
	}
	code, body := finish(told.Name, `{"summary":"The update rolled back.","receipt":{"change":"notes-fix","outcome":"didNotWork"}}`, false)
	if code != 200 || field(body, "result") != "The update rolled back.\n\nReceipt for change notes-fix: didNotWork" ||
		field(body, "reply", "change") != "notes-fix" || field(body, "answer", "receipt", "outcome") != "didNotWork" {
		t.Errorf("finish with the receipt: %d %v", code, body)
	}
	// The task keeps which news the receipt answered, past later answers.
	var got cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: told.Name}, &got); err != nil ||
		got.Status.Received["notes-fix"] != cell.NewsID(told.Status.Reply.Text) {
		t.Errorf("receipt not recorded: %v %v", got.Status.Received, err)
	}
}

// The scope of an answer comes last in its text, after the options and
// the receipt, so a long one never cuts them off the result.
func TestRenderScope(t *testing.T) {
	got := render(&cellv1.TaskAnswer{Summary: "Notes is down.", Options: []cellv1.TaskOption{{Title: "Restart it"}},
		Affected: []string{"notes", "its sign-in"}, Healthy: []cellv1.TaskChecked{{What: "the database", Steps: []int32{2}}, {What: "the machine"}},
		Unchecked: []string{"the mail server"}})
	want := "Notes is down.\n\nOptions:\n1. Restart it\n\nAffected:\n- notes\n- its sign-in\n\nChecked and healthy:\n- the database (step 2)\n- the machine\n\nNot checked:\n- the mail server"
	if got != want {
		t.Errorf("render = %q\nwant %q", got, want)
	}
}

func TestRenderUnmarks(t *testing.T) {
	got := render(&cellv1.TaskAnswer{Summary: "Notes is **down: `OOMKilled`**, **skips `**/c/**`**.", Findings: []cellv1.TaskFinding{{Claim: "It ran `**/x/**`.", Status: "confirmed", Quote: "a **b**"}}, Healthy: []cellv1.TaskChecked{{What: "`**/x/**`"}}})
	want := "Notes is down: OOMKilled, skips **/c/**.\n\nFound:\n- [confirmed] It ran **/x/**. \"a **b**\"\n\nChecked and healthy:\n- **/x/**"
	if got != want {
		t.Errorf("render = %q\nwant %q", got, want)
	}
}

func TestCut(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{{"abc", 3, "abc"}, {"abcd", 3, "abc"}, {"aä", 2, "a"}, {"aäb", 3, "aä"}} {
		if got := cut(c.in, c.n); got != c.want {
			t.Errorf("cut(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

// Each change's news wakes its task (E-109): after three changes of a task
// failed or rolled back, its agent proposes no more in it.
func TestFailedChangesEndProposals(t *testing.T) {
	ended := func(name string, phase cellv1.RunPhase) *cellv1.ChangeRequest {
		return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cellv1.ChangeRequestSpec{App: "notes", Task: "notes-diagnose-1"},
			Status: cellv1.ChangeRequestStatus{Phase: phase}}
	}
	task := pendingTask("notes-diagnose-1")
	task.Status = cellv1.TaskStatus{Phase: cellv1.RunRunning, Assignee: opsAccount}
	h := newHarness(t, installed("notes", "oidc"), task, ended("a", cellv1.RunRolledBack), ended("b", cellv1.RunFailed), ended("c", cellv1.RunSucceeded))
	h.agentTask = task.Name
	propose := func() (int, any) {
		return h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"version": "1.2"}, "reason": "try"})
	}
	if code, body := propose(); code != 202 {
		t.Fatalf("two failed changes: %d %v", code, body)
	}
	if err := h.kube.Create(context.Background(), ended("d", cellv1.RunRolledBack)); err != nil {
		t.Fatal(err)
	}
	if code, body := propose(); code != 409 || !strings.Contains(fmt.Sprint(field(body, "error")), "3 changes of task notes-diagnose-1 failed or rolled back") {
		t.Errorf("three failed changes: %d %v", code, body)
	}
}

// An answer shows the console's own components (E-126): each block shows
// the reading of one of the task's steps, which the console reads again
// with the viewer's rights. The API checks that the step read something
// the component shows, about the task's app, and tells the console which
// reading it is and when the agent made it.
func TestFinishBlocks(t *testing.T) {
	other := &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Spec: cellv1.ChangeRequestSpec{App: "plain"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "notes-1", Namespace: "app-notes"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}}
	h := newHarness(t, installed("notes", "oidc"), installed("plain", "none"), pendingTask("notes-diagnose-1"), other, pod)
	_, h.server.Metrics = newFakeStore(t, map[string]string{"_cpu_usage_seconds_total": `[]`, "_memory_working_set_bytes": `[]`})
	h.agentTask = "notes-diagnose-1"
	if code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/claim", "agent", nil); code != 200 {
		t.Fatalf("claim: %d %v", code, body)
	}
	for i, c := range []struct {
		path string
		code int
	}{
		{"/v0/apps/notes", 200}, {"/v0/apps/notes/usage?range=1h", 200}, {"/v0/apps/plain/logs", 403},
		{"/v0/apps/notes/logs?container=app&previous=true", 200}, {"/v0/changes/other", 403}, {"/v0/apps/notes/logs?pod=gone", 404},
	} {
		if code, body := h.do("GET", c.path, "agent", nil); code != c.code {
			t.Fatalf("step %d, %s: %d %v", i+1, c.path, code, body)
		}
	}
	code, body := h.do("PATCH", "/v0/apps/notes", "agent", map[string]any{"patch": map[string]any{"version": "1.0"}, "reason": "1.1 does not exist"})
	if code != 202 {
		t.Fatalf("proposal: %d %v", code, body)
	}
	change := field(body, "name").(string)
	h.do("GET", "/v0/changes/"+change, "agent", nil) // step 8

	finish := func(answer string, check bool) (int, any) {
		return h.do("POST", "/v0/tasks/notes-diagnose-1/finish", "agent", map[string]any{"answer": json.RawMessage(answer), "check": check})
	}
	blocks := func(b string) string { return `{"summary":"x","blocks":[` + b + `]}` }
	seven := strings.Repeat(`{"id":"a","component":"AppState","step":1},`, 6) + `{"id":"a","component":"AppState","step":1}`
	for _, c := range []struct{ blocks, want string }{
		{`{"id":"a","component":"UsageChart","step":1}`, "block a: UsageChart shows appUsage or nodeUsage, step 1 is getApp"},
		{`{"id":"a","component":"Chart","step":2}`, "block a: component must be one of"},
		{`{"id":"a","component":"AppState"}`, "block a names step 0; the task has steps 1 to 8"},
		{`{"id":"a","component":"UsageChart","step":9}`, "block a names step 9; the task has steps 1 to 8"},
		{`{"id":"a","component":"AppState","step":7}`, "block a: step 7 reads nothing"},
		{`{"id":"a","component":"LogExcerpt","step":6}`, "block a: step 6 did not succeed (status 404)"},
		{`{"id":"a","component":"LogExcerpt","step":3}`, "block a: step 3 did not succeed (status 403)"},
		// A refused step says nothing about the change it was refused.
		{`{"id":"a","component":"Change","step":5}`, "block a: step 5 did not succeed (status 403): show a reading that did"},
		{`{"id":"a-b","component":"AppState","step":1}`, "block 1: an id is a letter or _ and up to 31 letters, digits or _"},
		{`{"id":"a","component":"AppState","step":1},{"id":"a","component":"AppState","step":1}`, "id a twice"},
		{`{"id":"a","component":"UsageChart","step":2,"figure":"disk"}`, "block a: figure must be memory or cpu"},
		{`{"id":"a","component":"AppState","step":1,"figure":"cpu"}`, "block a: AppState takes no figure"},
		{`{"id":"a","component":"Containers","step":1,"find":"x"}`, "block a: Containers takes no find"},
		{`{"id":"a","component":"AppState","step":1,"title":"` + strings.Repeat("t", 121) + `"}`, "block a: the title has 121 characters, at most 120"},
		{`{"id":"a","component":"AppState","step":1,"read":{}}`, "unknown field"},
		{seven, "at most 6 blocks"},
	} {
		if code, body := finish(blocks(c.blocks), true); code != 400 || !strings.Contains(fmt.Sprint(field(body, "error")), c.want) || strings.Contains(fmt.Sprint(field(body, "error")), "plain") {
			t.Errorf("%.70s: %d %v, want 400 with %q", c.blocks, code, body, c.want)
		}
	}
	code, body = finish(blocks(`{"id":"state","component":"AppState","step":1},`+
		`{"id":"memory","component":"UsageChart","step":2,"figure":"memory","title":"Memory over the last hour"},`+
		`{"id":"crash","component":"LogExcerpt","step":4,"find":"OOM"},{"id":"fix","component":"Change","step":8}`), false)
	if code != 200 || !strings.HasSuffix(fmt.Sprint(field(body, "result")), "\n\nShown:\n- AppState (step 1)\n- Memory over the last hour (step 2)\n- LogExcerpt (step 4)\n- Change (step 8)") {
		t.Fatalf("finish with blocks: %d %v", code, body)
	}
	var task cellv1.Task
	if err := h.kube.Get(context.Background(), client.ObjectKey{Name: "notes-diagnose-1"}, &task); err != nil {
		t.Fatal(err)
	}
	steps := h.stepsOf(task.Name)
	for i, want := range []struct {
		op     string
		params map[string]any
		step   int
	}{
		{"getApp", map[string]any{"name": "notes"}, 1},
		{"appUsage", map[string]any{"name": "notes", "range": "1h"}, 2},
		{"appLogs", map[string]any{"name": "notes", "container": "app", "previous": "true"}, 4},
		{"getChange", map[string]any{"name": change}, 8},
	} {
		read, _ := field(body, "answer", "blocks").([]any)[i].(map[string]any)["read"].(map[string]any)
		if read["operation"] != want.op || fmt.Sprint(read["params"]) != fmt.Sprint(want.params) || read["at"] != steps[want.step-1].At.UTC().Format(time.RFC3339) {
			t.Errorf("block %d reads %v, want %s %v at step %d", i+1, read, want.op, want.params, want.step)
		}
	}
}

// A step whose handler wrote nothing, such as a read of an empty log,
// succeeded: net/http answers it with 200.
func TestAnsweredEmpty(t *testing.T) {
	h := newHarness(t, installed("notes", "oidc"), pendingTask("notes-diagnose-1"))
	h.agentTask = "notes-diagnose-1"
	if code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/claim", "agent", nil); code != 200 {
		t.Fatalf("claim: %d %v", code, body)
	}
	h.do("GET", "/v0/apps/notes", "agent", nil)
	ctx := context.WithValue(context.Background(), taskKey{}, taskRef{Name: "notes-diagnose-1", UID: "uid-notes-diagnose-1", Step: 1})
	h.server.answered(ctx, &statusWriter{})
	var task cellv1.Task
	if err := h.kube.Get(ctx, client.ObjectKey{Name: "notes-diagnose-1"}, &task); err != nil {
		t.Fatal(err)
	}
	if got := h.stepsOf(task.Name)[0].Code; got != 200 {
		t.Errorf("code: %d", got)
	}
}

// A step whose log stream broke after its first lines has no answer and
// cannot be shown. An agent's log is read whole before it is sent (secrets
// are withheld first), so the break is a plain error, not an abort.
func TestAnsweredAborted(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "notes-1", Namespace: "app-notes"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}}
	h := newHarness(t, installed("notes", "oidc"), pendingTask("notes-diagnose-1"), pod)
	h.server.Pods = corev1client.New(&fakerest.RESTClient{
		NegotiatedSerializer: scheme.Codecs.WithoutConversion(),
		GroupVersion:         corev1.SchemeGroupVersion,
		Client: fakerest.CreateHTTPClient(func(*http.Request) (*http.Response, error) {
			broke := io.MultiReader(strings.NewReader("first line\n"), iotest.ErrReader(errors.New("stream broke")))
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(broke)}, nil
		}),
	})
	h.agentTask = "notes-diagnose-1"
	if code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/claim", "agent", nil); code != 200 {
		t.Fatalf("claim: %d %v", code, body)
	}
	req, _ := http.NewRequest("GET", h.srv.URL+"/v0/apps/notes/logs", nil)
	req.Header.Set("Authorization", "Bearer agent")
	req.Header.Set(TaskHeader, h.agentTask)
	req.Header.Set(AttemptHeader, "0")
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("the broken log read: %d", resp.StatusCode)
	}
	code, body := h.do("POST", "/v0/tasks/notes-diagnose-1/finish", "agent",
		map[string]any{"answer": map[string]any{"summary": "x", "blocks": []any{map[string]any{"id": "a", "component": "LogExcerpt", "step": 1}}}, "check": true})
	if code != 400 || !strings.Contains(fmt.Sprint(field(body, "error")), "step 1 did not succeed (status 500)") {
		t.Errorf("finish with the broken step: %d %v", code, body)
	}
}

// An approval names the app's revision the person saw, and the change then
// runs only on it; approving one option of an answer rejects the changes
// of the others (E-247).
func TestApprovalOfAnOption(t *testing.T) {
	waiting := func(name string) *cellv1.ChangeRequest {
		return &cellv1.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cellv1.ChangeRequestSpec{App: "notes", Action: "update", Task: "notes-diagnose-1", Risk: "medium",
			Requester: cellv1.Requester{Kind: "Agent", Name: "ops"}},
			Status: cellv1.ChangeRequestStatus{Phase: cellv1.RunWaitingForApproval}}
	}
	task := pendingTask("notes-diagnose-1")
	task.Status = cellv1.TaskStatus{Phase: cellv1.RunSucceeded, Answer: &cellv1.TaskAnswer{Summary: "x",
		Options: []cellv1.TaskOption{{Title: "a", Change: "fix-a"}, {Title: "b", Change: "fix-b"}, {Title: "wait"}}}}
	h := newHarness(t, installed("notes", "oidc"), task, waiting("fix-a"), waiting("fix-b"))
	get := func(name string) cellv1.ChangeRequest {
		var cr cellv1.ChangeRequest
		if err := h.kube.Get(context.Background(), client.ObjectKey{Name: name}, &cr); err != nil {
			t.Fatal(err)
		}
		return cr
	}
	_, body := h.do("GET", "/v0/changes/fix-a", "admin", nil)
	rev, _ := field(body, "revision").(string)
	if rev == "" {
		t.Fatalf("no revision for one who may decide: %v", body)
	}
	if code, _ := h.do("POST", "/v0/changes/fix-a/approve", "admin", nil); code != 400 {
		t.Errorf("approval without a revision: %d", code)
	}
	if code, _ := h.do("POST", "/v0/changes/fix-a/approve", "admin", map[string]any{"revision": rev + "0"}); code != 409 {
		t.Errorf("approval of another revision: %d", code)
	}
	// The decider's edited checks replace the agent's in the same write (E-313).
	edited := []any{map[string]any{"kind": "responseTimeBelow", "max": 800, "for": 600}}
	if code, body := h.do("POST", "/v0/changes/fix-a/approve", "admin", map[string]any{"revision": rev, "checks": edited}); code != 200 {
		t.Fatalf("approve: %d %v", code, body)
	}
	if k := get("fix-a").Spec.Checks; len(k) != 1 || k[0] != (cellv1.Check{Kind: "responseTimeBelow", Max: 800, For: 600}) {
		t.Errorf("edited checks: %+v", k)
	}
	if a := get("fix-a"); a.Annotations[cellv1.AnnotationAppGeneration] == "" || rev != a.Annotations[cellv1.AnnotationAppUID]+"/"+a.Annotations[cellv1.AnnotationAppGeneration] {
		t.Errorf("approved change not pinned to %s: %v", rev, a.Annotations)
	}
	if b := get("fix-b"); b.Spec.Approval.Decision != "Rejected" || b.Spec.Approval.By != cellv1.PolicyExclusive {
		t.Errorf("other option: %+v", b.Spec.Approval)
	}
	if code, _ := h.approve("fix-b", "admin"); code != 409 {
		t.Errorf("approve the other option too: %d", code)
	}
}
